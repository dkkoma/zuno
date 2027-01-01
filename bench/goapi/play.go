package goapi

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"os"
	"strconv"
	"strings"
	"time"
)

// auth は、トークンの確認とログに使う、使い回しの作業場所。
type auth struct {
	mac     hash.Hash
	key     byte
	token   [48]byte
	sum     [32]byte
	idHigh  uint64
	idCount uint64

	// Log は、まだ標準出力に書いていない分析ログ。
	// レスポンスを送る前に、呼び出し側が書き切る。
	Log []byte
	// Now は今の時刻。Handler を呼ぶ側が、ひとまとまりの処理ごとに更新する。
	Now time.Time
}

var (
	authName     = []byte("authorization")
	unauthorized = []byte("HTTP/1.1 401 Error\r\nContent-Type: application/json\r\nContent-Length: 24\r\n\r\n{\"error\":\"Unauthorized\"}")
)

// Init は、環境変数 TOKEN_KEYS の先頭の鍵を読む。
func (h *Handler) Init() {
	number, key, _ := strings.Cut(os.Getenv("TOKEN_KEYS"), ":")
	n, err := strconv.Atoi(number)
	if err != nil {
		panic(err)
	}
	raw, err := hex.DecodeString(key)
	if err != nil {
		panic(err)
	}
	h.auth.key = byte(n)
	h.auth.mac = hmac.New(sha256.New, raw)
	var id [16]byte
	rand.Read(id[:])
	h.auth.idHigh = binary.LittleEndian.Uint64(id[:])
	h.auth.idCount = binary.LittleEndian.Uint64(id[8:])
	h.auth.Log = make([]byte, 0, 1<<20)
}

// check はトークンを確かめ、プレイヤーの ID を返す。
func (a *auth) check(value []byte) (int64, bool) {
	value = bytes.TrimSpace(value)
	if len(value) != 71 || string(value[:7]) != "Bearer " {
		return 0, false
	}
	if n, err := base64.RawURLEncoding.Decode(a.token[:], value[7:]); err != nil || n != 48 || a.token[0] != a.key {
		return 0, false
	}
	a.mac.Reset() // 2 回目からは、鍵を混ぜた後の状態から始まる
	a.mac.Write(a.token[:16])
	if !hmac.Equal(a.mac.Sum(a.sum[:0]), a.token[16:]) {
		return 0, false
	}
	if int64(binary.LittleEndian.Uint64(a.token[:])>>8) <= a.Now.Unix() {
		return 0, false
	}
	return int64(binary.LittleEndian.Uint64(a.token[8:])), true
}

func (h *Handler) play(out []byte, player int64) ([]byte, bool) {
	p := &h.p
	var stage, score, combo int64
	seen := 0
	p.expect('{')
	for !p.bad {
		key := p.str()
		p.expect(':')
		switch string(key) {
		case "stage":
			stage = p.int()
			seen |= 1
		case "score":
			score = p.int()
			seen |= 2
		case "combo":
			combo = p.int()
			seen |= 4
		default:
			return out, false
		}
		if !p.accept(',') {
			break
		}
	}
	p.expect('}')
	total := score + combo*100
	if p.bad || !p.end() || seen != 7 || stage != int64(int32(stage)) || combo != int64(int32(combo)) || total < score && combo > 0 {
		return out, false
	}

	a := &h.auth
	log := append(a.Log, `{"event":"Played","id":"`...)
	var id [16]byte
	binary.BigEndian.PutUint64(id[:], a.idHigh)
	binary.BigEndian.PutUint64(id[8:], a.idCount)
	a.idCount++
	log = hex.AppendEncode(log, id[:])
	log = append(log, `","time":"`...)
	log = a.Now.AppendFormat(log, "2006-01-02T15:04:05.000000Z")
	log = append(log, `","player":"`...)
	log = strconv.AppendInt(log, player, 10)
	log = append(log, `","data":{"stage":`...)
	log = strconv.AppendInt(log, stage, 10)
	log = append(log, `,"score":"`...)
	log = strconv.AppendInt(log, total, 10)
	log = append(log, `","combo":`...)
	log = strconv.AppendInt(log, combo, 10)
	a.Log = append(log, "}}\n"...)

	out = append(out, `{"stage":`...)
	out = strconv.AppendInt(out, stage, 10)
	out = append(out, `,"total":"`...)
	out = strconv.AppendInt(out, total, 10)
	return append(out, `"}`...), true
}
