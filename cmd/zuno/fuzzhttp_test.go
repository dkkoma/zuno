package main

import (
	"bufio"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRandomHTTP は、正しいリクエストをでたらめな切れ目で送る接続と、壊れたデータを送ったり
// 途中で切ったりする接続を、同時にたくさん動かす。正しいほうには、必ず正しい返事が順番どおりに届く。
func TestRandomHTTP(t *testing.T) {
	t.Parallel()
	// SOAK=10m ADDR=127.0.0.1:9000 のようにすると、既に動いているサーバーを長く試す (bench/soak.sh)。
	s := &server{addr: os.Getenv("ADDR")}
	length := 4 * time.Second
	if s.addr == "" {
		s = startDB(t, newDatabase(t, dbSource), "MYSQL_CONNECTIONS=4")
	} else if d, err := time.ParseDuration(os.Getenv("SOAK")); err == nil {
		length = d
	}
	seed := rand.Uint64()
	if text := os.Getenv("SEED"); text != "" {
		fmt.Sscan(text, &seed)
	}
	if status, out := s.post(t, "/join", `{"id":1,"name":"勇者","vip":true,"total":5}`); status != 200 {
		t.Fatal(out)
	}
	const player = `{"player":{"id":"1","name":"勇者","gems":1000000,"vip":true,"total":"5"},"items":[]}`

	// one は、リクエスト 1 つと、その返事。total は、この接続が足したアイテムの数。
	one := func(rng *rand.Rand, id int, total *int) (in string, status int, want string) {
		path, body := "/add", ""
		switch rng.IntN(7) {
		case 0, 1:
			a, b := rng.Int64N(1e12), rng.Int64N(1e12)
			body, status, want = fmt.Sprintf(`{"a":%d,"b":"%d"}`, a, b), 200, fmt.Sprintf(`{"sum":"%d"}`, a+b)
		case 2:
			path, body, status, want = "/player", `{"id":1}`, 200, player
		case 3:
			n := 1 + rng.IntN(5)
			*total += n
			path, body, status, want = "/items/add", fmt.Sprintf(`{"id":%d,"item_id":3,"count":%d}`, id, n), 200, fmt.Sprintf(`{"now":%d}`, *total)
		case 4:
			path, body, status, want = "/player", `{"id":77}`, 422, `{"error":"NoPlayer"}`
		case 5: // 大きな本文。受信バッファの境目をまたぐ
			title := fmt.Sprintf("%d-%d", id%100, rng.IntN(100)) // 長く動かしても、データが増えすぎないように
			text := strings.Repeat("長", 1+rng.IntN(5000))
			path, body, status, want = "/note", fmt.Sprintf(`{"title":"%s","body":"%s"}`, title, text), 0, text
		case 6:
			path, body, status, want = "/none", "zz", 404, `{"error":"NotFound"}`
		}
		head := ""
		for range rng.IntN(5) {
			head += fmt.Sprintf("X-%s: %s\r\n", strings.Repeat("h", 1+rng.IntN(20)), strings.Repeat("v ", rng.IntN(60)))
		}
		length := fmt.Sprintf("Content-Length: %d\r\n", len(body))
		if rng.IntN(2) == 0 {
			head = length + head
		} else {
			head += strings.ToLower(length)
		}
		return "POST " + path + " HTTP/1.1\r\n" + head + "\r\n" + body, status, want
	}

	var all sync.WaitGroup
	stop := time.Now().Add(length)
	var mu sync.Mutex
	served, broke := 0, 0
	for i := range 12 {
		all.Go(func() {
			rng := rand.New(rand.NewPCG(seed, uint64(i)))
			for round := 0; time.Now().Before(stop); round++ {
				id, total := 1000+i*100000+round, 0
				conn, err := net.Dial("tcp", s.addr)
				if err != nil {
					t.Error(err)
					return
				}
				type answer struct {
					status int
					body   string
				}
				var stream strings.Builder
				var wants []answer
				for range 1 + rng.IntN(30) {
					in, status, want := one(rng, id, &total)
					stream.WriteString(in)
					wants = append(wants, answer{status, want})
				}
				go func() { // 読みながら書く。大きな返事が溜まって、互いに待ち合うのを避ける
					rng := rand.New(rand.NewPCG(seed, uint64(id)))
					for rest := stream.String(); rest != ""; {
						n := min(len(rest), 1+rng.IntN([]int{3, 200, 5000, 100000}[rng.IntN(4)]))
						if _, err := io.WriteString(conn, rest[:n]); err != nil {
							return // 読む側で分かる
						}
						rest = rest[n:]
						if rng.IntN(3) == 0 {
							time.Sleep(time.Duration(rng.IntN(1500)) * time.Microsecond)
						}
					}
				}()
				conn.SetReadDeadline(time.Now().Add(20 * time.Second))
				r := bufio.NewReader(conn)
				for k, want := range wants {
					resp, err := http.ReadResponse(r, nil)
					var body []byte
					if err == nil {
						body, err = io.ReadAll(resp.Body)
					}
					if want.status == 0 && err == nil { // 同じ題名が先にあれば Exists
						if resp.StatusCode == 200 && strings.HasSuffix(string(body), `"body":"`+want.body+`"}`) || resp.StatusCode == 422 && string(body) == `{"error":"Exists"}` {
							continue
						}
					}
					if err != nil || resp.StatusCode != want.status || string(body) != want.body {
						t.Errorf("種 %d の %d-%d、%d 個目: %v %.200s\nwant %d %.200s", seed, i, round, k, err, body, want.status, want.body)
						conn.Close()
						return
					}
				}
				conn.(*net.TCPConn).SetLinger(0)
				conn.Close()
				mu.Lock()
				served += len(wants)
				mu.Unlock()
			}
		})
		all.Go(func() {
			rng := rand.New(rand.NewPCG(seed, uint64(1000+i)))
			g := &shaper{rng: rng}
			for time.Now().Before(stop) {
				conn, err := net.Dial("tcp", s.addr)
				if err != nil {
					t.Error(err)
					return
				}
				var stream string
				total := 0
				for range 1 + rng.IntN(6) {
					in, _, _ := one(rng, 999, &total)
					stream += in
				}
				if rng.IntN(3) > 0 {
					stream = g.mutate(stream)
				}
				io.WriteString(conn, stream[:rng.IntN(len(stream)+1)])
				// 普通に閉じた接続は、Mac 側のポート番号を 30 秒ほど使い続けるので、数を抑える。
				switch rng.IntN(20) {
				case 0: // 返事を待たずに切る
				case 1:
					conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
					io.Copy(io.Discard, conn)
				default:
					conn.(*net.TCPConn).SetLinger(0) // 強制的に切る
				}
				conn.Close()
				time.Sleep(2 * time.Millisecond)
				mu.Lock()
				broke++
				mu.Unlock()
			}
		})
	}
	all.Wait()
	if status, out := s.post(t, "/player", `{"id":1}`); status != 200 || out != player {
		t.Errorf("その後: %d %s", status, out)
	}
	t.Logf("種 %d: 正しいリクエスト %d 件、壊れた接続 %d 本", seed, served, broke)
}
