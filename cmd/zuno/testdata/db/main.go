// データベースのテストで、サーバーと同じネットワークの中で動かす道具。
//
//	db load  <URL> <人数> <回数> <同時に送る数>   成功するまで再送しながら /buy を呼ぶ
//	db swap  <URL> <人数> <回数>                 互いに逆の順番で行を確保する /give を呼ぶ
//	db proxy <待ち受け> <MySQL> <間隔>            間隔ごとに、COMMIT の前か後で接続を切る中継
//	db tap <待ち受け> <MySQL>                     SQL を 1 回送るごとに、1 行書く中継
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func main() {
	num := func(i int) int {
		n, err := strconv.Atoi(os.Args[i])
		if err != nil {
			panic(err)
		}
		return n
	}
	switch os.Args[1] {
	case "load":
		load(os.Args[2], num(3), num(4), num(5))
	case "swap":
		swap(os.Args[2], num(3), num(4))
	case "proxy":
		proxy(os.Args[2], os.Args[3], int64(num(4)))
	case "tap":
		tap(os.Args[2], os.Args[3])
	}
}

var (
	client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 1000}}
	counts sync.Map // 返事の種類 -> *int64
)

func count(what string) {
	n, _ := counts.LoadOrStore(what, new(int64))
	atomic.AddInt64(n.(*int64), 1)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// post は、結果がはっきりするまで、同じリクエストを送り直す。
func post(url, token, key, body string) (int, string) {
	for range 3000 {
		req, err := http.NewRequest("POST", url, strings.NewReader(body))
		if err != nil {
			fatal("%v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := client.Do(req)
		if err != nil {
			count("切断")
		} else {
			out, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case err != nil:
				count("切断")
			case resp.StatusCode == 503:
				if resp.Header.Get("Retry-After") == "" {
					fatal("503 に Retry-After がありません")
				}
				count(string(out))
			default:
				count(strconv.Itoa(resp.StatusCode))
				return resp.StatusCode, string(out)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	fatal("%s %s が終わりません", url, key)
	return 0, ""
}

func login(url string, id int) string {
	_, out := post(url+"/login", "", "", fmt.Sprintf(`{"id":%d}`, id))
	var v struct{ Token string }
	if json.Unmarshal([]byte(out), &v) != nil || v.Token == "" {
		fatal("ログインできません: %s", out)
	}
	return v.Token
}

func load(url string, players, draws, copies int) {
	var all sync.WaitGroup
	for p := 1; p <= players; p++ {
		all.Go(func() {
			token := login(url, p)
			for d := range draws {
				// 同じキーで同時に送る。全部に同じレスポンスが返らなければいけない。
				outs := make([]string, copies)
				var same sync.WaitGroup
				for c := range copies {
					same.Go(func() {
						status, out := post(url+"/buy", token, fmt.Sprintf("draw-%d", d), fmt.Sprintf(`{"item_id":%d}`, d%3))
						if status != 200 {
							fatal("プレイヤー %d の %d 回目: %d %s", p, d, status, out)
						}
						outs[c] = out
					})
				}
				same.Wait()
				for _, out := range outs {
					// 残りのジェムは、引いた回数で決まる。二重に引くか抜けていれば、ずれる。
					if want := fmt.Sprintf(`{"gems":%d}`, (draws-d-1)*3); out != want {
						fatal("プレイヤー %d の %d 回目: got %s, want %s", p, d, out, want)
					}
				}
			}
		})
	}
	all.Wait()
	report()
}

func swap(url string, players, times int) {
	var all sync.WaitGroup
	for p := 1; p <= players; p++ {
		all.Go(func() {
			token := login(url, p)
			for i := range times {
				to := p + 1
				if p%2 == 0 {
					to = p - 1
				}
				if status, out := post(url+"/give", token, fmt.Sprintf("give-%d", i), fmt.Sprintf(`{"to":%d,"gems":%d}`, to, 1+p%2)); status != 200 {
					fatal("%d から %d: %d %s", p, to, status, out)
				}
			}
		})
	}
	all.Wait()
	report()
}

func report() {
	counts.Range(func(k, v any) bool {
		fmt.Printf("%s: %d\n", k, *v.(*int64))
		return true
	})
}

func proxy(listen, server string, every int64) {
	l, err := net.Listen("tcp", listen)
	if err != nil {
		fatal("%v", err)
	}
	var commits int64
	for {
		down, err := l.Accept()
		if err != nil {
			fatal("%v", err)
		}
		up, err := net.Dial("tcp", server)
		if err != nil {
			down.Close()
			continue
		}
		var cut atomic.Bool // MySQL の返事を渡さずに切る
		go func() {
			defer up.Close()
			defer down.Close()
			buf := make([]byte, 1<<20)
			for {
				n, err := down.Read(buf)
				if err != nil {
					return
				}
				if bytes.HasSuffix(buf[:n], []byte("COMMIT")) {
					if c := atomic.AddInt64(&commits, 1); c%every == 0 {
						if c/every%2 == 0 {
							fmt.Println("送る前に切断")
							return
						}
						fmt.Println("返事の前に切断")
						cut.Store(true)
					}
				}
				if _, err := up.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
		go func() {
			defer up.Close()
			defer down.Close()
			buf := make([]byte, 1<<20)
			for {
				n, err := up.Read(buf)
				if err != nil || cut.Load() {
					return
				}
				if _, err := down.Write(buf[:n]); err != nil {
					return
				}
			}
		}()
	}
}

// tap は、そのまま中継しながら、COM_QUERY (3) の先頭を見るたびに 1 行書く。
// 返事を待ってから次を送るので、行の数が、往復の数になる。
func tap(listen, server string) {
	l, err := net.Listen("tcp", listen)
	if err != nil {
		fatal("%v", err)
	}
	for {
		down, err := l.Accept()
		if err != nil {
			fatal("%v", err)
		}
		up, err := net.Dial("tcp", server)
		if err != nil {
			fatal("%v", err)
		}
		go func() {
			defer down.Close()
			io.Copy(down, up)
		}()
		go func() {
			defer up.Close()
			head := make([]byte, 5)
			for {
				if _, err := io.ReadFull(down, head); err != nil {
					return
				}
				size := int64(head[0]) | int64(head[1])<<8 | int64(head[2])<<16
				body := make([]byte, max(size-1, 0))
				if _, err := io.ReadFull(down, body); err != nil {
					return
				}
				if bytes.Contains(body, []byte("`zuno_idempotency` WHERE `created_at`<")) {
					fmt.Println("掃除", size) // 古い冪等レコードを消す SQL。リクエストとは関係なく送られる
				} else if head[3] == 0 && head[4] == 3 {
					fmt.Println("SQL", size)
				}
				if _, err := up.Write(append(head, body...)); err != nil {
					return
				}
			}
		}()
	}
}
