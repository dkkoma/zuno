package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zuno/internal/sdk"
	"zuno/internal/syntax"
	"zuno/internal/toolchain"
)

const sdkSource = `
config { client { min_version: 1.2.0 } }
table Player { id: i64 key
  gems: i32(0..) }
struct Node { n: i32, tag: str?, when: Instant, day: GameDay? }
struct Deep { lists: [[i64; ..3]; ..3], nodes: [Node; ..3], maybe: [i32?; ..3], node: Node?, class: str }

api /echo (big: i64, d: Deep, flag: bool, opt: i64?) -> { big: i64, d: Deep, flag: bool, opt: i64?, error: str, inner: { x: i32, ys: [{ y: i64 }; ..2] } } {
  return { big, d, flag, opt, error: "項目", inner: { x: 1, ys: [{ y: 9007199254740993 }] } }
}
api /long (text: str(16000)) -> { text: str } { return { text } }
api /get (n: i32(1..3)) { check(n) }
fn check(n: i32) { if n == 2 { fail Two } }
api /join (id: i64) -> { token: str } {
  Player.insert({ id, gems: 10 }) else fail Joined
  return { token: issue_token(id, 1h) }
}
api /buy (cost: i32(1..)) -> { gems: i32 } auth id idempotent {
  let mut p = Player.lock(id) else fail NoPlayer
  require p.gems >= cost else fail NotEnoughGems
  p.gems = p.gems - cost
  return { gems: p.gems }
}
`

// 本物の Godot の中で動かし、送った値がそのまま返ることと、通信が切れても 1 回だけ実行されることを確かめる。
const sdkScript = `extends SceneTree

const Api = preload("res://api.gd")

func show(name: String, r) -> void:
	print("RESULT ", name, " ", r.ok, " ", r.error, " ", r.http_status)

func _initialize() -> void:
	var api := Api.new()
	root.add_child(api)
	await process_frame
	api.base_url = OS.get_environment("URL")

	var old = await api.get_(1)
	show("old", old)
	var asked := [0]
	api.update_required.connect(func(): asked[0] += 1)
	await api.get_(1)
	print("RESULT update_required ", asked[0])
	api.app_version = "1.2.0"

	var node := Api.Node_.new()
	node.n = -5
	node.when_ = 1798797165123
	var full := Api.Node_.new()
	full.tag = "勇者"
	full.day = "2027-01-01"
	var deep := Api.Deep.new()
	deep.lists = [[9223372036854775807, -1], []]
	deep.nodes = [node, full]
	deep.maybe = [1, null]
	deep.class_ = "予約語"
	var e = await api.echo(-9223372036854775807 - 1, deep, true)
	show("echo", e)
	print("RESULT same ", e.big == -9223372036854775807 - 1, " ", JSON.stringify(e.d.to_json()) == JSON.stringify(deep.to_json()), " ", e.flag, " ", e.opt, " ", e.error_, " ", e.inner.ys[0].y, " ", typeof(e.d.nodes[0].n) == TYPE_INT, " ", e.d.node, " ", e.d.nodes[1].tag, " ", e.d.nodes[1].day)
	var e2 = await api.echo(1, deep, false, 7)
	print("RESULT opt ", e2.opt, " ", e2.flag)

	var text := "長い文章。".repeat(3000)
	var long = await api.long(text)
	print("RESULT long ", long.ok, " ", long.text == text)
	show("range", await api.get_(4))
	show("two", await api.get_(2))
	show("ok", await api.get_(3))

	var joined = await api.join(77)
	show("join", joined)
	show("unauthorized", await api.buy(3))
	api.token = joined.token
	var bought = await api.buy(3) # 1 回目の返事は途中で失われ、2 回目は 502 になる
	show("buy", bought)
	print("RESULT gems ", bought.gems, " ", bought.idempotency_key.length())
	var again = await api.buy(3, bought.idempotency_key)
	print("RESULT again ", again.gems)
	show("poor", await api.buy(100))

	api.base_url = "http://127.0.0.1:1"
	api.max_attempts = 2
	show("down", await api.long("a"))
	quit()
`

const godotImage = "zuno-godot:1"

func TestGodot(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, sdkSource)
	if exec.Command("docker", "image", "inspect", godotImage).Run() != nil {
		t.Skip("Godot のイメージがありません。internal/sdk/Dockerfile の説明を見て作ると、この試験も動きます")
	}
	prog, err := compileSource("sdk.zn", sdkSource, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=2")...)

	// 間に入って、/buy の最初の返事を捨て、次は負荷分散装置のふりをして 502 を返す。
	var buys atomic.Int64
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		try := int64(0)
		if r.URL.Path == "/buy" && len(r.Header.Get("Authorization")) > 10 {
			try = buys.Add(1)
		}
		if try == 2 {
			http.Error(w, "<html>Bad Gateway</html>", 502)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > 1000 { // 大きいものは zstd で縮むはず
			t.Errorf("%s: 圧縮の使い方が変です。%d バイト %v", r.URL.Path, len(body), r.Header)
		}
		req, _ := http.NewRequest("POST", "http://"+s.addr+r.URL.Path, bytes.NewReader(body))
		req.Header = r.Header
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		if try == 1 {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
			return
		}
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})}
	go proxy.Serve(l)
	defer proxy.Close()

	file, err := syntax.Parse("sdk.zn", sdkSource, false)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, text := range map[string]string{"api.gd": sdk.Godot(file), "test.gd": sdkScript, "project.godot": "config_version=5\n[debug]\ngdscript/warnings/untyped_declaration=0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	name := fmt.Sprintf("zuno-godot-%d", time.Now().UnixNano())
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
	out, err := exec.Command("docker", "run", "--rm", "--name", name, "--add-host", "host.docker.internal:host-gateway", "-v", dir+":/w",
		"-e", fmt.Sprintf("URL=http://host.docker.internal:%d", l.Addr().(*net.TCPAddr).Port),
		godotImage, "timeout", "20", "godot", "--headless", "--path", "/w", "-s", "res://test.gd").CombinedOutput()
	var got []string
	for _, line := range strings.Split(string(out), "\n") {
		if text, ok := strings.CutPrefix(line, "RESULT "); ok {
			got = append(got, text)
		} else if strings.Contains(line, "ERROR") || strings.Contains(line, "WARNING") {
			t.Errorf("Godot: %s", line)
		}
	}
	want := `old false UpdateRequired 426
update_required 1
echo true  200
same true true true <null> 項目 9007199254740993 true <null> 勇者 2027-01-01
opt 7 false
long true true
range false BadRequest 400
two false Two 422
ok true  200
join true  200
unauthorized false Unauthorized 401
buy true  200
gems 7 32
again 7
poor false NotEnoughGems 422
down false NetworkError 0`
	if err != nil || strings.Join(got, "\n") != want {
		t.Errorf("%v\n%.6000s", err, out)
	}
}
