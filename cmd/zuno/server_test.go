package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const serverSource = `
struct Item { id: i64, name: str, count: i32, rare: bool }

api /add (a: i64, b: i64) -> { sum: i64 } {
  return { sum: a + b }
}
api /ping () { }
api /echo (s: str) -> { s: str, n: i32 } {
  return { s, n: s.len }
}
api /items/reverse (items: [Item; ..3], tags: [str; ..2]) -> { items: [Item; ..3], tags: [str; ..2] } {
  let mut out: [Item; ..3] = []
  for i in 0..items.len { out.push(items[items.len - 1 - i]) }
  return { items: out, tags }
}
api /buy (gems: i32, cost: i32) -> { gems: i32 } {
  require gems >= cost else fail NotEnoughGems
  return { gems: spend(gems, cost) }
}
fn spend(gems: i32, cost: i32) -> i32 {
  if cost < 0 { fail BadCost }
  return gems - cost
}
api /big (n: i32) -> { s: str } {
  let mut s = "x"
  for _ in 0..30 {
    if s.len < n { s = s + s }
  }
  return { s }
}
`

// レスポンスとログと SQL の大きさの上限の前後で、正しく書くか、500 で断るかのどちらかになる。
// 空きはまとめて調べているので、調べ忘れがあると、隣のデータが壊れる。
func TestLimits(t *testing.T) {
	t.Parallel()
	const source = `
struct Row { id: i64, name: str, n: i32?, on: bool, at: Instant?, tags: [str; ..3], day: GameDay }
event Wrote { rows: [Row; ..5000] }
table Note { title: str(200) key
  n: i32 }
api /rows (n: i32, pad: i32, tag: str) -> { rows: [Row; ..5000], end: str, last: i32 } {
  let rows = make(n, tag)
  return { rows, end: long(pad), last: 7 }
}
api /log (n: i32, tag: str) { log Wrote { rows: make(n, tag) } }
fn make(n: i32, tag: str) -> [Row; ..5000] {
  let mut rows: [Row; ..5000] = []
  for i in 0..n { rows.push({ id: i, name: tag, n: i, on: false, at: none, tags: ["x", tag], day: game_day(now()) }) }
  return rows
}
fn long(n: i32) -> str {
  let mut s = ""
  let mut piece = "z"
  for i in 0..18 {
    if n >> i & 1 == 1 { s = s + piece }
    if n >> i > 1 { piece = piece + piece }
  }
  return s
}
api /ints (n: i32) -> { list: [i32; ..65536] } {
  let mut list: [i32; ..65536] = []
  for i in 0..n { list.push(i % 10) }
  return { list }
}
api /keys (n: i32) -> { a: i64, b: i64, c: i64 } {
  let key = long(n) + long(n)
  let a = Note.get_all([key])
  let b = Note.get_all([key, "x"])
  let c = Note.get_all(["x", key])
  return { a: a.len, b: b.len, c: c.len }
}
config { game_day { zone: "UTC", reset: 00:00 } }
`
	db := newDatabase(t, source)
	db.sql(t, "INSERT INTO Note VALUES ('x', 1)")
	s := startBinary(t, build(t, source), db.env("MYSQL_CONNECTIONS=2")...)
	const limit = 262144
	// 余白を 1 バイトずつ変えて、上限をまたぐ。名前に特別な文字を混ぜ、6 倍に伸びるものも試す。
	for _, tag := range []string{"", "名前", "\\u0001\\\"\\n"} {
		_, body := s.post(t, "/rows", fmt.Sprintf(`{"n":1000,"pad":0,"tag":"%s"}`, tag))
		n := 1000 * (limit - 20000) / len(body)
		_, body = s.post(t, "/rows", fmt.Sprintf(`{"n":%d,"pad":0,"tag":"%s"}`, n, tag))
		ok, bad := 0, 0
		for _, pad := range []int{0, 100, 1000, limit - len(body) - 200, limit - len(body) - 80, limit - len(body) - 20, limit - len(body) - 1, limit - len(body), limit - len(body) + 1, limit - len(body) + 10, limit - 1} {
			status, got := s.post(t, "/rows", fmt.Sprintf(`{"n":%d,"pad":%d,"tag":"%s"}`, n, pad, tag))
			want := strings.Replace(body, `"end":""`, `"end":"`+strings.Repeat("z", max(pad, 0))+`"`, 1)
			switch {
			case status == 200 && got == want && len(want) <= limit:
				ok++
			case status == 500 && got == `{"error":"Internal"}` && len(want) > limit-200:
				bad++
			default:
				t.Errorf("%q に %d 足す: %d %d バイト、期待は %d バイト", tag, pad, status, len(got), len(want))
			}
		}
		if ok < 4 || bad < 4 {
			t.Errorf("%q: 成功 %d、失敗 %d", tag, ok, bad)
		}
		// 途中の行で上限を超える。
		if status, _ := s.post(t, "/rows", fmt.Sprintf(`{"n":5000,"pad":0,"tag":"%s"}`, strings.Repeat(tag+"a", 20))); status != 500 {
			t.Errorf("5000 行: %d", status)
		}
		for _, n := range []int{n - 100, n + 100, 5000} {
			status, _ := s.post(t, "/log", fmt.Sprintf(`{"n":%d,"tag":"%s"}`, n, tag))
			if n < 2000 && status != 200 && n != n+100 && tag == "" || status != 200 && status != 500 {
				t.Errorf("ログ %d 行: %d", n, status)
			}
		}
	}
	// 1 つの最大は 11 文字なので、最悪なら超えるが、実際には収まる。
	for _, n := range []int{0, 1, 20000, 65536} {
		want := `{"list":[` + strings.TrimSuffix(strings.Repeat("0,1,2,3,4,5,6,7,8,9,", n/10+1)[:n*2], ",") + `]}`
		if status, got := s.post(t, "/ints", fmt.Sprintf(`{"n":%d}`, n)); status != 200 || got != want {
			t.Errorf("整数 %d 個: %d %d バイト", n, status, len(got))
		}
	}
	for _, n := range []int{3, 50000, 69000, 72000, 100000, 130000, 140000, 200000, 210000, 220000, 262143} {
		status, got := s.post(t, "/keys", fmt.Sprintf(`{"n":%d}`, n))
		if !(status == 200 && got == `{"a":"0","b":"1","c":"1"}`) && !(status == 500 && n > 50000) {
			t.Errorf("key %d 文字: %d %s", n, status, got)
		}
	}
	if status, got := s.post(t, "/keys", `{"n":1}`); status != 200 || got != `{"a":"0","b":"1","c":"1"}` {
		t.Errorf("最後: %d %s", status, got)
	}

	var wide strings.Builder
	for i := range 700 {
		fmt.Fprintf(&wide, "  c%d: i32\n", i)
	}
	if _, err := compileSource("a.zn", "table Wide { id: i64 key\n"+wide.String()+"}\napi /a () { }", false); err == nil || !strings.Contains(err.Error(), "1:7: Wide の項目が多すぎます") {
		t.Error(err)
	}
}

// 再帰がないので、関数をどこまで深く呼ぶかは、コンパイルのときに分かる。足りなければ断る。
func TestStack(t *testing.T) {
	t.Parallel()
	source := func(depth int) string {
		var out strings.Builder
		out.WriteString("api /a (x: i64) -> { x: i64 } { return { x: f0(x) } }\n")
		for i := range depth {
			fmt.Fprintf(&out, "fn f%d(x: i64) -> i64 {\n", i)
			sum := "x"
			for v := range 60 { // 最後まで使うので、レジスタに入りきらない
				fmt.Fprintf(&out, "  let v%d = x ^ %d\n", v, v)
				sum += fmt.Sprintf(" ^ v%d", v)
			}
			if i+1 < depth {
				sum += fmt.Sprintf(" ^ f%d(x)", i+1)
			}
			fmt.Fprintf(&out, "  return %s\n}\n", sum)
		}
		return out.String()
	}
	if _, err := compileSource("a.zn", source(1000), false); err == nil || !strings.Contains(err.Error(), "a.zn:2:4: 関数の呼び出しが深すぎます") {
		t.Errorf("深い: %v", err)
	}
	needDocker(t)
	s := startServer(t, source(350)) // 上限に近い深さでも、正しく動く
	if status, out := s.post(t, "/a", `{"x":5}`); status != 200 {
		t.Errorf("上限に近い: %d %s", status, out)
	}
}

type server struct {
	addr, container string
}

func startServer(t *testing.T, src string, env ...string) *server {
	t.Helper()
	return startBinary(t, build(t, src), env...)
}

// startSys は、ランタイムの関数を直接呼ぶ api を持つサーバーを動かす。
func startSys(t *testing.T, src string, env ...string) *server {
	t.Helper()
	prog, err := compileSource("sys.zn", src, true)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	return startBinary(t, bin, env...)
}

func startBinary(t *testing.T, bin string, env ...string) *server {
	t.Helper()
	image, err := toolchain.Image(bin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { toolchain.RemoveImage(image) })
	docker := func(args ...string) string {
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// PORT を既定値と変えて、環境変数を読んでいることも確かめる。
	args := []string{"run", "-d", "--platform", "linux/amd64", "-e", "PORT=9000", "-p", "127.0.0.1::9000"}
	for _, e := range env {
		if dir, ok := strings.CutPrefix(e, "volume:"); ok { // 手元のフォルダを /data に見せる
			args = append(args, "-v", dir+":/data:ro")
			continue
		}
		args = append(args, "-e", e)
	}
	id := docker(append(args, image)...)
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id).Run() })
	s := &server{strings.Split(docker("port", id, "9000"), "\n")[0], id}
	for range 100 {
		if resp, err := http.Post("http://"+s.addr+"/ping", "", nil); err == nil {
			resp.Body.Close()
			return s
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("サーバーが起動しません: %s", docker("logs", id))
	return nil
}

func (s *server) post(t *testing.T, path, body string) (int, string) {
	t.Helper()
	resp, err := http.Post("http://"+s.addr+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

// raw は、データをそのまま送り、接続が閉じるか 300 ミリ秒静かになるまで読む。
// 返事の後に閉じるように頼んだときは、混んでいて遅れても、閉じるまで待つ。
func (s *server) raw(t *testing.T, parts ...string) (out string, closed bool) {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i, part := range parts {
		if i > 0 {
			time.Sleep(15 * time.Millisecond)
		}
		if _, err := io.WriteString(conn, part); err != nil {
			t.Fatal(err)
		}
	}
	wait := 300 * time.Millisecond
	all := strings.ToLower(strings.Join(parts, ""))
	if regexp.MustCompile(`connection:\s*close\r\n| http/1\.0\r\n`).MatchString(all) { // サーバーが閉じるまで待つ
		wait = 10 * time.Second
	}
	buf := make([]byte, 1<<16)
	for {
		conn.SetReadDeadline(time.Now().Add(wait))
		n, err := conn.Read(buf)
		out += string(buf[:n])
		if err != nil {
			return out, err == io.EOF
		}
	}
}

func request(path, body string) string {
	return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)
}

func TestServer(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, serverSource)

	const bad = `{"error":"BadRequest"}`
	tests := []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"足し算", "/add", `{"a":1,"b":2}`, 200, `{"sum":"3"}`},
		{"空白と順番", "/add", " {\n\t\"b\" : 2 , \"a\"\r: 1 } ", 200, `{"sum":"3"}`},
		{"文字列の整数", "/add", `{"a":"9007199254740993","b":"-1"}`, 200, `{"sum":"9007199254740992"}`},
		{"小数点付きの整数", "/add", `{"a":1.0,"b":-2.00}`, 200, `{"sum":"-1"}`},
		{"最小値", "/add", `{"a":-9223372036854775808,"b":0}`, 200, `{"sum":"-9223372036854775808"}`},
		{"最大値", "/add", `{"a":9223372036854775807,"b":0}`, 200, `{"sum":"9223372036854775807"}`},
		{"最大値の次", "/add", `{"a":9223372036854775808,"b":0}`, 400, bad},
		{"最小値の前", "/add", `{"a":-9223372036854775809,"b":0}`, 400, bad},
		{"桁が多すぎる", "/add", `{"a":99999999999999999999,"b":0}`, 400, bad},
		{"計算のあふれ", "/add", `{"a":9223372036854775807,"b":1}`, 500, `{"error":"Internal"}`},
		{"知らない項目", "/add", `{"a":1,"x":{"y":[1,-2.5e+3,null,true,"\u3042"],"z":{}},"b":2}`, 200, `{"sum":"3"}`},
		{"足りない項目", "/add", `{"a":1}`, 400, bad},
		{"重複した項目", "/add", `{"a":1,"a":1,"b":2}`, 400, bad},
		{"型違い", "/add", `{"a":true,"b":2}`, 400, bad},
		{"小数", "/add", `{"a":1.5,"b":2}`, 400, bad},
		{"指数", "/add", `{"a":1e3,"b":2}`, 400, bad},
		{"先頭の 0", "/add", `{"a":01,"b":2}`, 400, bad},
		{"空の本文", "/add", ``, 400, bad},
		{"途中で終わる", "/add", `{"a":1,"b":`, 400, bad},
		{"余分なデータ", "/add", `{"a":1,"b":2}x`, 400, bad},
		{"余分なカンマ", "/add", `{"a":1,"b":2,}`, 400, bad},
		{"深すぎる入れ子", "/add", `{"a":1,"b":2,"c":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + `}`, 400, bad},
		{"引数なし", "/ping", ``, 200, `{}`},
		{"引数なしに空の {}", "/ping", ` {} `, 200, `{}`},
		{"引数なしに不正な本文", "/ping", `{`, 400, bad},
		{"入れ子", "/items/reverse", `{"tags":["a"],"items":[{"id":1,"name":"剣","count":2,"rare":true},{"rare":false,"count":-3,"name":"","id":"5"}]}`, 200,
			`{"items":[{"id":"5","name":"","count":-3,"rare":false},{"id":"1","name":"剣","count":2,"rare":true}],"tags":["a"]}`},
		{"空のリスト", "/items/reverse", `{"tags":[],"items":[ ]}`, 200, `{"items":[],"tags":[]}`},
		{"リストの上限", "/items/reverse", `{"tags":["a","b","c"],"items":[]}`, 400, bad},
		{"i32 の範囲外", "/buy", `{"gems":2147483648,"cost":1}`, 400, bad},
		{"成功", "/buy", `{"gems":10,"cost":3}`, 200, `{"gems":7}`},
		{"require の失敗", "/buy", `{"gems":1,"cost":3}`, 422, `{"error":"NotEnoughGems"}`},
		{"関数の中の fail", "/buy", `{"gems":1,"cost":-3}`, 422, `{"error":"BadCost"}`},
		{"大きなレスポンス", "/big", `{"n":131072}`, 200, `{"s":"` + strings.Repeat("x", 131072) + `"}`},
		{"大きすぎるレスポンス", "/big", `{"n":262144}`, 500, `{"error":"Internal"}`},
		{"メモリの上限", "/big", `{"n":100000000}`, 500, `{"error":"Internal"}`},
		{"エラーの後も動く", "/add", `{"a":1,"b":2}`, 200, `{"sum":"3"}`},
		{"? 以降は無視", "/add?x=1", `{"a":1,"b":2}`, 200, `{"sum":"3"}`},
		{"ない API", "/nope", `{}`, 404, `{"error":"NotFound"}`},
		{"長さが同じ別の API", "/adx", `{}`, 404, `{"error":"NotFound"}`},
	}
	for _, tt := range tests {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s: got %d %.200q, want %d %.200q", tt.name, status, got, tt.status, tt.want)
		}
	}

	// 8 桁ずつの処理の境目を、全ての桁数で確かめる。
	for digits := 1; digits <= 19; digits++ {
		for _, n := range []string{"1234567890123456789"[:digits], strings.Repeat("9", digits), "1" + strings.Repeat("0", digits-1)} {
			if n == strings.Repeat("9", 19) {
				continue
			}
			for _, in := range []string{n, "-" + n, `"` + n + `"`, n + ".0"} {
				want := fmt.Sprintf(`{"sum":"%s"}`, strings.TrimSuffix(strings.Trim(in, `"`), ".0"))
				if status, got := s.post(t, "/add", `{"a":`+in+`,"b":0}`); status != 200 || got != want {
					t.Errorf("%s: got %d %s, want %s", in, status, got, want)
				}
			}
			for _, broken := range []string{n + "x", "x" + n, n + ":", n + "/", `"` + n, n + `"`} {
				if status, got := s.post(t, "/add", `{"a":`+broken+`,"b":0}`); status != 400 {
					t.Errorf("%s: 400 が必要ですが、%d %s です", broken, status, got)
				}
			}
		}
	}

	t.Run("JSON の文字列", func(t *testing.T) { testStrings(t, s) })
	t.Run("HTTP", func(t *testing.T) { testHTTP(t, s) })
	t.Run("zstd", func(t *testing.T) { testHTTPZstd(t, s) })
	t.Run("遅い受信側", func(t *testing.T) { testSlowReader(t, s) })
	t.Run("同時接続", func(t *testing.T) { testConcurrent(t, s) })
	t.Run("終了", func(t *testing.T) {
		start := time.Now()
		if out, err := exec.Command("docker", "stop", s.container).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		code, _ := exec.Command("docker", "inspect", "-f", "{{.State.ExitCode}}", s.container).Output()
		if strings.TrimSpace(string(code)) != "0" || time.Since(start) > 3*time.Second {
			t.Errorf("SIGTERM で終わりません: 終了コード %s, %v", code, time.Since(start))
		}
	})
}

// 文字列の扱いを、Go の encoding/json と比べる。
func testStrings(t *testing.T, s *server) {
	valid := []string{
		``, `abc`, `"\"\\\/\b\f\n\r\t"`, `\u0000\u001f\u0041\u3042\uD83D\uDE00`, `あ😀é`, "\x7f",
		"\u0080\u07ff\u0800\ud7ff\ue000\uffff\U00010000\U0010ffff", strings.Repeat("長い", 5000) + `\n`,
	}
	valid[2] = `\"\\\/\b\f\n\r\t`
	for _, in := range valid {
		body := `{"s":"` + in + `"}`
		var want, got struct{ S string }
		if err := json.Unmarshal([]byte(body), &want); err != nil {
			t.Fatal(err)
		}
		status, out := s.post(t, "/echo", body)
		if err := json.Unmarshal([]byte(out), &got); status != 200 || err != nil || got.S != want.S {
			t.Errorf("%.80q: got %d %.200q (%v)", in, status, out, err)
		}
	}
	invalid := []string{
		`\x`, `\u12`, `\u12g4`, `\ud800`, `\ud800x`, `\ud800\u0041`, `\udc00`, "a\nb", "\x00", `\`,
		"\x80", "\xc0\x80", "\xc1\xbf", "\xc3", "\xe0\x80\x80", "\xed\xa0\x80", "\xf0\x80\x80\x80", "\xf4\x90\x80\x80", "\xf5\x80\x80\x80", "\xff", "\xe3\x81", "\xf0\x9f\x98",
	}
	for _, in := range invalid {
		for _, prefix := range []string{"", `\n`} { // 速い処理と、\ がある場合の処理の両方
			if status, out := s.post(t, "/echo", `{"s":"`+prefix+in+`"}`); status != 400 {
				t.Errorf("%q: 400 が必要ですが、%d %q です", prefix+in, status, out)
			}
		}
	}
}

func testHTTP(t *testing.T, s *server) {
	add := request("/add", `{"a":1,"b":2}`)
	const ok = `{"sum":"3"}`
	count := func(out string) int { return strings.Count(out, ok) }

	if out, closed := s.raw(t, add); count(out) != 1 || closed {
		t.Errorf("1 回: closed=%v %q", closed, out)
	}
	if out, _ := s.raw(t, strings.Split(add, "")...); count(out) != 1 {
		t.Errorf("1 バイトずつ: %q", out)
	}
	if out, _ := s.raw(t, strings.Repeat(add, 500)); count(out) != 500 {
		t.Errorf("500 個をまとめて: %d 個", count(out))
	}
	if out, _ := s.raw(t, add+add[:20], add[20:]+add[:50], add[50:]); count(out) != 3 {
		t.Errorf("境目がずれる: %d 個 %q", count(out), out)
	}
	mixed := request("/add", `{"a":1,`) + add + request("/nope", "zz") + add
	if out, _ := s.raw(t, mixed); count(out) != 2 || strings.Count(out, "HTTP/1.1 ") != 4 {
		t.Errorf("エラーを挟む: %q", out)
	}
	if out, closed := s.raw(t, "GET /add HTTP/1.1\r\n\r\n"+add); !strings.Contains(out, "405") || count(out) != 1 || closed {
		t.Errorf("GET: %q", out)
	}
	if out, closed := s.raw(t, "POST /add HTTP/1.1\r\ncOnTeNt-LeNgTh:13  \r\nCONNECTION:\tClose\r\n\r\n"+`{"a":1,"b":2}`+add); count(out) != 1 || !closed {
		t.Errorf("Connection: close: closed=%v %q", closed, out)
	}
	if out, closed := s.raw(t, "POST /add HTTP/1.0\r\nContent-Length: 13\r\n\r\n"+`{"a":1,"b":2}`); count(out) != 1 || !closed {
		t.Errorf("HTTP/1.0: closed=%v %q", closed, out)
	}

	// どれもエラーを返し、接続を閉じる。
	refused := []struct{ name, in, status string }{
		{"長さなし", "POST /add HTTP/1.1\r\n\r\n", "411"},
		{"chunked", "POST /add HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n", "501"},
		{"大きすぎる本文", "POST /add HTTP/1.1\r\nContent-Length: 65537\r\n\r\n", "413"},
		{"大きすぎる長さ", "POST /add HTTP/1.1\r\nContent-Length: 99999999999999999999\r\n\r\n", "400"},
		{"負の長さ", "POST /add HTTP/1.1\r\nContent-Length: -1\r\n\r\n", "400"},
		{"食い違う長さ", "POST /add HTTP/1.1\r\nContent-Length: 1\r\nContent-Length: 2\r\n\r\n", "400"},
		{"HTTP でない", "hello\r\n\r\n", "400"},
		{"空行", "\r\n", "400"},
		{"HTTP/2", "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n", "400"},
		{"名前の前の空白", "POST /add HTTP/1.1\r\n X: 1\r\n\r\n", "400"},
		{"コロンの前の空白", "POST /add HTTP/1.1\r\nContent-Length : 1\r\n\r\n", "400"},
		{"ヘッダーの 0", "POST /add HTTP/1.1\r\nX: \x00\r\n\r\n", "400"},
		{"改行だけ", "POST /add HTTP/1.1\nX: 1\n\n", "400"},
		{"大きすぎるヘッダー", "POST /add HTTP/1.1\r\nX: " + strings.Repeat("a", 17000), "431"},
	}
	for _, tt := range refused {
		if out, closed := s.raw(t, tt.in); !strings.HasPrefix(out, "HTTP/1.1 "+tt.status) || !closed {
			t.Errorf("%s: closed=%v %q", tt.name, closed, out)
		}
	}

	// 上限ちょうどの本文は通る。
	body := `{"s":"` + strings.Repeat("a", 65536-8) + `"}`
	if status, out := s.post(t, "/echo", body); status != 200 || len(out) < 65500 {
		t.Errorf("上限ちょうど: %d %.100q", status, out)
	}
}

func testHTTPZstd(t *testing.T, s *server) {
	big := `{"s":"` + strings.Repeat("ガチャ 10 連 ", 2000) + `"}`
	files := zstdCommand(t, [][]byte{[]byte(`{"a":1,"b":2}`), []byte(big), []byte(`{"s":"` + strings.Repeat("x", 65536) + `"}`)}, "zstd -q $f -o $f.z")
	send := func(path, body string, headers ...string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest("POST", "http://"+s.addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", "gzip") // Go が勝手に付けるのを防ぐ
		for i := 0; i < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(out)
	}

	if resp, out := send("/add", string(files["00000.z"]), "Content-Encoding", "ZSTD"); resp.StatusCode != 200 || out != `{"sum":"3"}` {
		t.Errorf("圧縮した本文: %d %q", resp.StatusCode, out)
	}
	if resp, out := send("/add", `{"a":1,"b":2}`, "Content-Encoding", "identity"); resp.StatusCode != 200 || out != `{"sum":"3"}` {
		t.Errorf("identity: %d %q", resp.StatusCode, out)
	}
	if resp, _ := send("/add", `{"a":1,"b":2}`, "Content-Encoding", "gzip"); resp.StatusCode != 415 {
		t.Errorf("gzip: %d", resp.StatusCode)
	}
	if resp, out := send("/add", `{"a":1,"b":2}`, "Content-Encoding", "zstd"); resp.StatusCode != 400 || out != `{"error":"BadRequest"}` {
		t.Errorf("zstd でない本文: %d %q", resp.StatusCode, out)
	}
	if resp, out := send("/echo", string(files["00002.z"]), "Content-Encoding", "zstd"); resp.StatusCode != 413 || out != `{"error":"BodyTooLarge"}` {
		t.Errorf("展開すると大きすぎる本文: %d %q", resp.StatusCode, out)
	}
	if resp, out := send("/echo", string(files["00001.z"]), "Content-Encoding", "zstd"); resp.Header.Get("Content-Encoding") != "" || !strings.HasPrefix(out, big[:len(big)-1]) {
		t.Errorf("頼んでいないのに圧縮しました: %v %.50q", resp.Header, out)
	}

	// 圧縮したレスポンス。
	var packed [][]byte
	for _, accept := range []string{"zstd", "gzip, deflate , zstd", "br,zstd,gzip"} {
		resp, out := send("/echo", string(files["00001.z"]), "Content-Encoding", "zstd", "Accept-Encoding", accept)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "zstd" || len(out) > 1000 {
			t.Errorf("%s: %d %v %d バイト", accept, resp.StatusCode, resp.Header, len(out))
		}
		packed = append(packed, []byte(out))
	}
	for name, out := range zstdCommand(t, packed, "zstd -dqc <$f >$f.out") {
		if strings.HasSuffix(name, ".out") && !strings.HasPrefix(string(out), big[:len(big)-1]) {
			t.Errorf("圧縮したレスポンスが元に戻りません: %.50q", out)
		}
	}
	for _, accept := range []string{"zstd;q=0", "zstdx", "xzstd", "gzip"} {
		if resp, _ := send("/echo", string(files["00001.z"]), "Content-Encoding", "zstd", "Accept-Encoding", accept); resp.Header.Get("Content-Encoding") != "" {
			t.Errorf("%s: 圧縮しました", accept)
		}
	}
	if resp, out := send("/add", `{"a":1,"b":2}`, "Accept-Encoding", "zstd"); resp.Header.Get("Content-Encoding") != "" || out != `{"sum":"3"}` {
		t.Errorf("小さなレスポンス: %v %q", resp.Header, out)
	}
	if resp, out := send("/buy", `{"gems":1,"cost":3}`, "Accept-Encoding", "zstd"); resp.StatusCode != 422 || out != `{"error":"NotEnoughGems"}` {
		t.Errorf("エラー: %v %q", resp.StatusCode, out)
	}
}

// 受け取りが遅い相手がいても、レスポンスが欠けず、他の接続も止まらない。
func testSlowReader(t *testing.T, s *server) {
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	const n = 200
	go io.WriteString(conn, strings.Repeat(request("/big", `{"n":131072}`), n))
	time.Sleep(200 * time.Millisecond) // 読まずに待ち、送信側を詰まらせる
	if status, _ := s.post(t, "/add", `{"a":1,"b":2}`); status != 200 {
		t.Errorf("他の接続が止まりました: %d", status)
	}
	want := int64(n * len(`{"s":"`+strings.Repeat("x", 131072)+`"}`))
	var got int64
	buf := make([]byte, 1<<20)
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	headers := int64(-1)
	for headers < 0 || got < want+headers {
		k, err := conn.Read(buf)
		if headers < 0 {
			headers = n * int64(strings.Index(string(buf[:k]), "\r\n\r\n")+4)
		}
		got += int64(k)
		if err != nil {
			t.Fatalf("%d / %d バイトで途切れました: %v", got, want+headers, err)
		}
	}
	if got != want+headers {
		t.Errorf("got %d バイト, want %d", got, want+headers)
	}
}

// 他の接続のデータと混ざらないことを確かめる。
func testConcurrent(t *testing.T, s *server) {
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "client"), "./testdata/concurrent")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err := exec.Command("docker", "run", "--rm", "--network", "container:"+s.container, "-v", dir+":/w:ro", "zuno-tools:1", "/w/client").CombinedOutput()
	if err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}
