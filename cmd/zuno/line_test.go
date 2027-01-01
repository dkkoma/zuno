package main

import (
	"bufio"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const lineSource = `
table Player {
  id: i64 key
  count: i32
}
api /join () auth id { Player.insert({ id, count: 0 }) }
api /hit (word: str(100)) -> { id: i64, word: str, count: i32 } auth id idempotent {
  let mut p = Player.lock(id) else fail NotJoined
  p.count = p.count + 1
  return { id, word, count: p.count }
}
`

// MySQL の接続を 1 本にして、ほとんどの人を列に並ばせる。順番が来たときに、
// トークン、冪等キー、本文、切断の指定が、他の人のものと入れ替わらない。
func TestLine(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, lineSource)
	prog, err := compileSource("line.zn", lineSource, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=1", "TOKEN_KEYS=1:"+keyA)...)
	var wg sync.WaitGroup
	for id := range 60 {
		wg.Go(func() {
			conn, err := net.Dial("tcp", s.addr)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(20 * time.Second))
			in := bufio.NewReader(conn)
			token := base64.RawURLEncoding.EncodeToString(makeToken(keyA, 1, int64(id+1), time.Now().Add(time.Hour)))
			send := func(path, headers, body string) string {
				return fmt.Sprintf("POST %s HTTP/1.1\r\n%sAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s", path, headers, token, len(body), body)
			}
			receive := func() (string, bool) {
				resp, err := http.ReadResponse(in, nil)
				if err != nil {
					t.Errorf("%d: %v", id, err)
					return "", true
				}
				body, _ := io.ReadAll(resp.Body)
				return string(body), resp.Close
			}
			io.WriteString(conn, send("/join", "", ""))
			receive()
			for n := 1; n <= 8; n++ {
				// ヘッダーの長さを変えて、4 KiB の境目もまたがせる。最後だけ、切断を頼む。
				pad := "X-Pad: " + strings.Repeat("p", (id*67+n*501)%4200) + "\r\n"
				if n == 8 {
					pad += "Connection: close\r\n"
				}
				word := strings.Repeat(fmt.Sprintf("%d-%d.", id, n), 1+id%9)
				hit := send("/hit", fmt.Sprintf("%sIdempotency-Key: key%d\r\n", pad, n), `{"word":"`+word+`"}`)
				want := fmt.Sprintf(`{"id":"%d","word":"%s","count":%d}`, id+1, word, n)
				times := 1
				switch {
				case n == 8:
				case n%3 == 0: // 同じものを続けて送る。2 回目は、1 回目の返事と同じになる
					hit, times = hit+hit, 2
				case n%3 == 1: // 途中で切れて届く
					io.WriteString(conn, hit[:len(hit)/2])
					time.Sleep(time.Millisecond)
					hit = hit[len(hit)/2:]
				}
				io.WriteString(conn, hit)
				for range times {
					if got, closed := receive(); got != want || closed != (n == 8) {
						t.Errorf("%d: %q (切断 %t)、期待は %q", id, got, closed, want)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	if got := db.sql(t, "SELECT COUNT(*), MIN(count), MAX(count) FROM Player"); got != "60\t8\t8" {
		t.Errorf("回数が違います: %s", got)
	}
}
