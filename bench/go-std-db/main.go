// go-std-db は、標準ライブラリと有名なドライバで普通に書いた、ガチャの Go 版。
// 手書きの最適化をしないと、どのくらいになるかの参考にする。
package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

type Item struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
	Rare bool   `json:"rare"`
}
type Banner struct {
	ID     int32     `json:"id"`
	Cost   int32     `json:"cost"`
	Starts time.Time `json:"starts"`
	Ends   time.Time `json:"ends"`
	Prizes []struct {
		ItemID int32 `json:"item_id"`
		Weight int32 `json:"weight"`
	} `json:"prizes"`
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	var master struct {
		Item   []Item
		Banner []Banner
	}
	data, err := os.ReadFile(os.Getenv("MASTER_FILE"))
	check(err)
	check(json.Unmarshal(data, &master))
	items, banners := map[int32]Item{}, map[int32]Banner{}
	for _, v := range master.Item {
		items[v.ID] = v
	}
	for _, v := range master.Banner {
		banners[v.ID] = v
	}
	_, hexKey, _ := strings.Cut(os.Getenv("TOKEN_KEYS"), ":")
	key, err := hex.DecodeString(hexKey)
	check(err)
	db, err := sql.Open("mysql", os.Getenv("MYSQL_USER")+":"+os.Getenv("MYSQL_PASSWORD")+"@unix("+os.Getenv("MYSQL_HOST")+")/"+os.Getenv("MYSQL_DATABASE")+"?interpolateParams=true&transaction_isolation='READ-COMMITTED'")
	check(err)
	n, err := strconv.Atoi(os.Getenv("MYSQL_CONNECTIONS"))
	check(err)
	db.SetMaxOpenConns(n)
	db.SetMaxIdleConns(n)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	auth := func(r *http.Request) (int64, bool) {
		b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil || len(b) != 48 {
			return 0, false
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(b[:16])
		if !hmac.Equal(mac.Sum(nil), b[16:]) || int64(binary.LittleEndian.Uint64(b)>>8) <= time.Now().Unix() {
			return 0, false
		}
		return int64(binary.LittleEndian.Uint64(b[8:])), true
	}
	reply := func(w http.ResponseWriter, status int, v any) []byte {
		body, err := json.Marshal(v)
		check(err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(body)
		return body
	}

	type drawReply struct {
		Items []Item `json:"items"`
		Gems  int32  `json:"gems"`
	}
	errGems := errors.New("NotEnoughGems")
	draw := func(ctx context.Context, player int64, idem string, body []byte, banner Banner, count int) (out drawReply, err error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return out, err
		}
		defer tx.Rollback()
		sum := sha256.Sum256(append(body, "/gacha/draw"...))
		if _, err = tx.ExecContext(ctx, "INSERT INTO zuno_idempotency (player_id,idem_key,request,response,log) VALUES (?,?,?,'','')", player, idem, sum[:]); err != nil {
			return out, err
		}
		var name string
		if err = tx.QueryRowContext(ctx, "SELECT name,gems FROM Player WHERE id=? FOR UPDATE", player).Scan(&name, &out.Gems); err != nil {
			return out, err
		}
		if out.Gems < int32(count)*banner.Cost {
			return out, errGems
		}
		out.Gems -= int32(count) * banner.Cost
		if _, err = tx.ExecContext(ctx, "UPDATE Player SET gems=? WHERE id=?", out.Gems, player); err != nil {
			return out, err
		}
		for range count {
			total := int64(0)
			for _, p := range banner.Prizes {
				total += int64(p.Weight)
			}
			n, err := rand.Int(rand.Reader, big.NewInt(total))
			if err != nil {
				return out, err
			}
			roll, k := n.Int64(), 0
			for roll >= int64(banner.Prizes[k].Weight) {
				roll -= int64(banner.Prizes[k].Weight)
				k++
			}
			item := items[banner.Prizes[k].ItemID]
			if _, err = tx.ExecContext(ctx, "INSERT INTO PlayerItem (player_id,item_id,count) VALUES (?,?,1) AS new ON DUPLICATE KEY UPDATE count=PlayerItem.count+new.count", player, item.ID); err != nil {
				return out, err
			}
			out.Items = append(out.Items, item)
		}
		response, err := json.Marshal(out)
		if err != nil {
			return out, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE zuno_idempotency SET response=?,log=? WHERE player_id=? AND idem_key=?", response, response, player, idem); err != nil {
			return out, err
		}
		return out, tx.Commit()
	}

	http.HandleFunc("POST /gacha/draw", func(w http.ResponseWriter, r *http.Request) {
		player, ok := auth(r)
		if !ok {
			reply(w, 401, map[string]string{"error": "Unauthorized"})
			return
		}
		var req struct {
			BannerID int32 `json:"banner_id"`
			Count    int   `json:"count"`
		}
		var raw json.RawMessage
		if json.NewDecoder(r.Body).Decode(&raw) != nil || json.Unmarshal(raw, &req) != nil {
			reply(w, 400, map[string]string{"error": "BadRequest"})
			return
		}
		banner, ok := banners[req.BannerID]
		now := time.Now()
		if !ok || req.Count != 1 && req.Count != 10 || now.Before(banner.Starts) || !now.Before(banner.Ends) {
			reply(w, 422, map[string]string{"error": "BadCount"})
			return
		}
		out, err := draw(r.Context(), player, r.Header.Get("Idempotency-Key"), raw, banner, req.Count)
		if err != nil {
			reply(w, 503, map[string]string{"error": err.Error()})
			return
		}
		logger.Info("GachaDrawn", "player", player, "banner_id", req.BannerID, "count", req.Count, "gems", out.Gems, "items", out.Items)
		reply(w, 200, out)
	})

	http.HandleFunc("POST /home", func(w http.ResponseWriter, r *http.Request) {
		player, ok := auth(r)
		if !ok {
			reply(w, 401, map[string]string{"error": "Unauthorized"})
			return
		}
		type owned struct {
			PlayerID int64 `json:"player_id,string"`
			ItemID   int32 `json:"item_id"`
			Count    int32 `json:"count"`
		}
		var out struct {
			Player struct {
				ID   int64  `json:"id,string"`
				Name string `json:"name"`
				Gems int32  `json:"gems"`
			} `json:"player"`
			Items []owned `json:"items"`
		}
		out.Items = []owned{}
		p := &out.Player
		if err := db.QueryRowContext(r.Context(), "SELECT id,name,gems FROM Player WHERE id=?", player).Scan(&p.ID, &p.Name, &p.Gems); err != nil {
			reply(w, 422, map[string]string{"error": "UnknownPlayer"})
			return
		}
		rows, err := db.QueryContext(r.Context(), "SELECT player_id,item_id,count FROM PlayerItem WHERE player_id=? ORDER BY player_id,item_id LIMIT 101", player)
		if err != nil {
			reply(w, 503, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()
		for rows.Next() {
			var v owned
			check(rows.Scan(&v.PlayerID, &v.ItemID, &v.Count))
			out.Items = append(out.Items, v)
		}
		reply(w, 200, out)
	})
	if name := os.Getenv("CPU_PROFILE"); name != "" { // PGO のための記録
		f, err := os.Create(name)
		check(err)
		check(pprof.StartCPUProfile(f))
		time.AfterFunc(8*time.Second, func() { pprof.StopCPUProfile(); f.Close() })
	}
	check(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
