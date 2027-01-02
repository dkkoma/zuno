package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const dbSource = `
table Player {
  id: i64 key
  name: str(20)
  gems: i32
  vip: bool
  total: i64
}
table PlayerItem {
  player_id: i64 key
  item_id: i32 key
  count: i32
}
table Note { title: str(10) key
  body: str(16000) }

event Bought { item_id: i32 }

api /ping () { }
api /add (a: i64, b: i64) -> { sum: i64 } { return { sum: a + b } }
api /login (id: i64) -> { token: str } { return { token: issue_token(id, 3600) } }

api /join (id: i64, name: str, vip: bool, total: i64) {
  Player.insert({ id, name, vip, total, gems: 1000000 }) else fail AlreadyJoined
}
api /join/twice (id: i64) {
  let p: Player = { id, name: "", vip: false, total: 0, gems: 0 }
  Player.insert(p)
  Player.insert(p)
}
api /player (id: i64) -> { player: Player, items: [PlayerItem; ..3] } {
  let player = Player.get(id) else fail NoPlayer
  let items: [PlayerItem; ..3] = PlayerItem.list(id)
  return { player, items }
}
api /rename (id: i64, name: str, vip: bool, total: i64) -> { player: Player } {
  let mut p = Player.lock(id) else fail NoPlayer
  let mut same = Player.lock(id) else fail NoPlayer
  p.name = name
  p.vip = vip
  same.total = total
  require p.total == total && same.name == name else fail Broken
  spend(same, 1)
  require p.gems == same.gems else fail Broken
  return { player: p }
}
fn spend(mut p: Player, gems: i32) {
  require p.gems >= gems else fail NotEnoughGems
  p.gems = p.gems - gems
}
api /items/add (id: i64, item_id: i32, count: i32) -> { now: i32 } {
  let mut now = count
  for item in PlayerItem.get_all(id, [item_id]) { now = now + item.count }
  PlayerItem.add({ player_id: id, item_id, count })
  return { now }
}
api /items/many (id: i64, n: i32, ok: bool) {
  for i in 0..n {
    PlayerItem.add({ player_id: id, item_id: i, count: 1 })
  }
  require ok else fail Canceled
}
api /huge (id: i64) {
  let player = Player.lock(id) else fail NoPlayer
  let mut s = "x"
  for _ in 0..100 { s = s + s }
}
api /items/clash (id: i64) {
  let item = PlayerItem.lock(id, 1) else fail NoItem
  PlayerItem.add({ player_id: id, item_id: 1, count: 1 })
}
api /note (title: str, body: str) -> { title: str, body: str } {
  Note.insert({ title, body }) else fail Exists
  return { title, body }
}
api /note/read (title: str) -> { title: str, body: str } {
  let n = Note.get(title) else fail Broken
  return { title: n.title, body: n.body }
}
api /buy (item_id: i32) -> { gems: i32 } auth id idempotent {
  let mut p = Player.lock(id) else fail NoPlayer
  spend(p, 3)
  PlayerItem.add({ player_id: id, item_id, count: 1 })
  log Bought { item_id }
  return { gems: p.gems }
}
api /give (to: i64, gems: i32) auth id idempotent {
  let mut me = Player.lock(id) else fail NoPlayer
  let mut other = Player.lock(to) else fail NoPlayer
  spend(me, gems)
  other.gems = other.gems + gems
}
api /hello (size: i32) -> { s: str } auth id idempotent {
  let mut s = "あいうえお"
  for _ in 0..20 {
    if s.len < size { s = s + s }
  }
  return { s }
}
`

var (
	sharedMySQL = sync.OnceValues(toolchain.StartMySQL)
	databases   atomic.Int64
	// dbTool は、testdata/db と試すサーバーを Linux 用に 1 度だけ作り、置いた場所を返す。
	dbTool = sync.OnceValues(func() (string, error) {
		dir, err := os.MkdirTemp("", "zuno-db-")
		if err != nil {
			return "", err
		}
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "db"), "./testdata/db")
		cmd.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("%w\n%s", err, out)
		}
		bin, err := dbBinary()
		if err != nil {
			return "", err
		}
		return dir, os.WriteFile(filepath.Join(dir, "app"), bin, 0o755)
	})
	dbBinary = sync.OnceValues(func() ([]byte, error) {
		prog, err := compileSource("db.zn", dbSource, false)
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp("", "zuno-db-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		if err := toolchain.Link(prog.asm, filepath.Join(dir, "app")); err != nil {
			return nil, err
		}
		return os.ReadFile(filepath.Join(dir, "app"))
	})
)

func TestMain(m *testing.M) {
	http.DefaultClient.Timeout = 30 * time.Second // 返事が来ない誤りで、テストが止まらないように
	code := m.Run()
	if databases.Load() > 0 {
		if db, err := sharedMySQL(); err == nil {
			db.Stop()
		}
		if dir, err := dbTool(); err == nil {
			os.RemoveAll(dir)
		}
	}
	os.Exit(code)
}

// database は、テスト 1 つのためのデータベース。MySQL そのものは全部のテストで共有する。
type database struct {
	*toolchain.MySQL
	name string
}

func newDatabase(t *testing.T, src string) *database {
	t.Helper()
	needDocker(t)
	name := fmt.Sprintf("test%d", databases.Add(1))
	m, err := sharedMySQL()
	if err != nil {
		t.Fatal(err)
	}
	prog, err := compileSource("db.zn", src, false)
	if err != nil {
		t.Fatal(err)
	}
	db := &database{m, name}
	if _, err := m.Exec("mysql", fmt.Sprintf("CREATE DATABASE %[1]s; GRANT ALL ON %[1]s.* TO zuno; USE %[1]s;\n%[2]s", name, prog.schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func (db *database) sql(t *testing.T, sql string) string {
	t.Helper()
	out, err := db.Exec(db.name, sql)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (db *database) env(more ...string) []string {
	return append([]string{"MYSQL_HOST=" + db.Addr, "MYSQL_USER=zuno", "MYSQL_PASSWORD=zuno", "MYSQL_DATABASE=" + db.name, "TOKEN_KEYS=1:" + keyA}, more...)
}

func startDB(t *testing.T, db *database, env ...string) *server {
	t.Helper()
	bin, err := dbBinary()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app")
	if err := os.WriteFile(path, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	return startBinary(t, path, db.env(env...)...)
}

// as は、プレイヤー id として呼ぶ。
func (s *server) as(t *testing.T, id int64, key, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+s.addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	_, out := s.post(t, "/login", fmt.Sprintf(`{"id":%d}`, id))
	req.Header.Set("Authorization", "Bearer "+strings.Split(out, `"`)[3])
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, buf.String()
}

func TestDB(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	s := startDB(t, db)
	const internal = `{"error":"Internal"}`
	long := strings.Repeat("長い", 8000)
	tests := []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"作る", "/join", `{"id":1,"name":"勇者","vip":true,"total":-9223372036854775808}`, 200, `{}`},
		{"重複", "/join", `{"id":1,"name":"","vip":true,"total":0}`, 422, `{"error":"AlreadyJoined"}`},
		{"危険な文字", "/join", `{"id":-9223372036854775808,"name":"'\"\\;--\u0000\n%_😀","vip":false,"total":9223372036854775807}`, 200, `{}`},
		{"長すぎる文字列", "/join", `{"id":5,"name":"123456789012345678901","vip":false,"total":0}`, 500, internal},
		{"長すぎたら作られない", "/player", `{"id":5}`, 422, `{"error":"NoPlayer"}`},
		{"20 文字ちょうど", "/join", `{"id":5,"name":"あいうえおかきくけこさしすせそたちつてと","vip":false,"total":0}`, 200, `{}`},
		{"名前のない重複", "/join/twice", `{"id":6}`, 500, internal},
		{"取り消される", "/player", `{"id":6}`, 422, `{"error":"NoPlayer"}`},
		{"読む", "/player", `{"id":1}`, 200, `{"player":{"id":"1","name":"勇者","gems":1000000,"vip":true,"total":"-9223372036854775808"},"items":[]}`},
		{"危険な文字を読む", "/player", `{"id":"-9223372036854775808"}`, 200,
			`{"player":{"id":"-9223372036854775808","name":"'\"\\;--\u0000\n%_😀","gems":1000000,"vip":false,"total":"9223372036854775807"},"items":[]}`},
		{"変える", "/rename", `{"id":1,"name":"","vip":false,"total":7}`, 200, `{"player":{"id":"1","name":"","gems":999999,"vip":false,"total":"7"}}`},
		{"変わっている", "/player", `{"id":1}`, 200, `{"player":{"id":"1","name":"","gems":999999,"vip":false,"total":"7"},"items":[]}`},
		{"足して作る", "/items/add", `{"id":1,"item_id":2,"count":5}`, 200, `{"now":5}`},
		{"足す", "/items/add", `{"id":1,"item_id":2,"count":2147483640}`, 200, `{"now":2147483645}`},
		{"あふれる", "/items/add", `{"id":1,"item_id":2,"count":3}`, 500, internal},
		{"引く", "/items/add", `{"id":1,"item_id":2,"count":-2147483640}`, 200, `{"now":5}`},
		{"別の項目", "/items/add", `{"id":1,"item_id":-1,"count":1}`, 200, `{"now":1}`},
		{"キーの順に並ぶ", "/player", `{"id":1}`, 200, `{"player":{"id":"1","name":"","gems":999999,"vip":false,"total":"7"},"items":[{"player_id":"1","item_id":-1,"count":1},{"player_id":"1","item_id":2,"count":5}]}`},
		{"たくさん足してから失敗", "/items/many", `{"id":1,"n":5000,"ok":false}`, 422, `{"error":"Canceled"}`},
		{"たくさん足す", "/items/many", `{"id":1,"n":3000,"ok":true}`, 200, `{}`},
		{"上限より多い行", "/player", `{"id":1}`, 500, internal},
		{"その後も動く", "/player", `{"id":5}`, 200, `{"player":{"id":"5","name":"あいうえおかきくけこさしすせそたちつてと","gems":1000000,"vip":false,"total":"0"},"items":[]}`},
		{"メモリの上限", "/huge", `{"id":1}`, 500, internal},
		{"行は解放されている", "/rename", `{"id":1,"name":"a","vip":false,"total":0}`, 200, `{"player":{"id":"1","name":"a","gems":999998,"vip":false,"total":"0"}}`},
		{"lock した行に add", "/items/clash", `{"id":1}`, 500, internal},
		{"長い文字列", "/note", `{"title":"a","body":"` + long + `"}`, 200, `{"title":"a","body":"` + long + `"}`},
		{"長い文字列を読む", "/note/read", `{"title":"a"}`, 200, `{"title":"a","body":"` + long + `"}`},
		{"大文字は別のキー", "/note", `{"title":"A","body":"A!"}`, 200, `{"title":"A","body":"A!"}`},
		{"末尾の空白も別のキー", "/note", `{"title":"a ","body":"a !"}`, 200, `{"title":"a ","body":"a !"}`},
		{"濁点も別のキー", "/note", `{"title":"が","body":"が!"}`, 200, `{"title":"が","body":"が!"}`},
		{"濁点なし", "/note", `{"title":"か","body":"か!"}`, 200, `{"title":"か","body":"か!"}`},
		{"読む A", "/note/read", `{"title":"A"}`, 200, `{"title":"A","body":"A!"}`},
		{"読む a ", "/note/read", `{"title":"a "}`, 200, `{"title":"a ","body":"a !"}`},
		{"読む が", "/note/read", `{"title":"が"}`, 200, `{"title":"が","body":"が!"}`},
		{"読む か", "/note/read", `{"title":"か"}`, 200, `{"title":"か","body":"か!"}`},
		{"文字列の重複", "/note", `{"title":"a","body":""}`, 422, `{"error":"Exists"}`},
		{"DB を使わない", "/add", `{"a":1,"b":2}`, 200, `{"sum":"3"}`},
		{"不正な本文", "/player", `{"id":`, 400, `{"error":"BadRequest"}`},
	}
	for _, tt := range tests {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s: got %d %.300q, want %d %.300q", tt.name, status, got, tt.status, tt.want)
		}
	}
	if got := db.sql(t, "SELECT COUNT(*), SUM(count) FROM PlayerItem"); got != "3001\t3006" {
		t.Errorf("3000 件の add: %q", got)
	}
	db.sql(t, "ALTER TABLE Player MODIFY gems INT NULL; UPDATE Player SET gems = NULL WHERE id = 5")
	if status, out := s.post(t, "/player", `{"id":5}`); status != 500 {
		t.Errorf("NULL: %d %s", status, out)
	}

	// 1 つの接続でまとめて送っても、DB を使うものと使わないものの順番が変わらない。
	var batch strings.Builder
	var want []string
	for i := range 300 {
		if i%3 == 0 {
			batch.WriteString(request("/add", fmt.Sprintf(`{"a":%d,"b":0}`, i)))
			want = append(want, fmt.Sprintf(`{"sum":"%d"}`, i))
		} else {
			batch.WriteString(request("/items/add", fmt.Sprintf(`{"id":9,"item_id":1,"count":%d}`, i%3)))
			want = append(want, fmt.Sprintf(`{"now":%d}`, i/3*3+i%3*(i%3+1)/2))
		}
	}
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	go io.WriteString(conn, batch.String())
	out, buf := "", make([]byte, 1<<16)
	for strings.Count(out, "}") < len(want) {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		out += string(buf[:n])
	}
	if got := regexp.MustCompile(`\{.*?\}`).FindAllString(out, -1); strings.Join(got, "") != strings.Join(want, "") {
		t.Errorf("順番が違います: %d 個 %.500v", len(got), got)
	}
}

// 同じキーの再送は、1 回だけ実行して同じ答えを返す。
func TestIdempotent(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	s := startDB(t, db)
	s.post(t, "/join", `{"id":1,"name":"a","vip":false,"total":0}`)
	s.post(t, "/join", `{"id":2,"name":"b","vip":false,"total":0}`)

	check := func(name string, id int64, key, path, body string, status int, want string) {
		t.Helper()
		if got, out := s.as(t, id, key, path, body); got != status || out != want {
			t.Errorf("%s: got %d %.200s, want %d %.200s", name, got, out, status, want)
		}
	}
	const buy = `{"item_id":1}`
	check("1 回目", 1, "k", "/buy", buy, 200, `{"gems":999997}`)
	check("再送", 1, "k", "/buy", buy, 200, `{"gems":999997}`)
	check("別のキー", 1, "K", "/buy", buy, 200, `{"gems":999994}`)
	check("前のキー", 1, "k", "/buy", buy, 200, `{"gems":999997}`)
	check("別のプレイヤーの同じキー", 2, "k", "/buy", buy, 200, `{"gems":999997}`)
	check("違う中身", 1, "k", "/buy", `{"item_id":2}`, 422, `{"error":"IdempotencyKeyReused"}`)
	check("違う API", 1, "k", "/hello", `{"size":1}`, 422, `{"error":"IdempotencyKeyReused"}`)
	check("キーなし", 1, "", "/buy", buy, 400, `{"error":"IdempotencyKeyRequired"}`)
	check("64 文字", 1, strings.Repeat("x", 64), "/buy", buy, 200, `{"gems":999991}`)
	check("65 文字", 1, strings.Repeat("x", 65), "/buy", buy, 400, `{"error":"BadIdempotencyKey"}`)
	check("危険なキー", 1, `'"\;--`, "/buy", buy, 200, `{"gems":999988}`)
	check("危険なキーの再送", 1, `'"\;--`, "/buy", buy, 200, `{"gems":999988}`)

	// 失敗は記録しないので、足りるようになってから送り直せば成功する。
	db.sql(t, "UPDATE Player SET gems = 2 WHERE id = 1")
	check("足りない", 1, "f", "/buy", buy, 422, `{"error":"NotEnoughGems"}`)
	db.sql(t, "UPDATE Player SET gems = 10 WHERE id = 1")
	check("足りる", 1, "f", "/buy", buy, 200, `{"gems":7}`)

	// DB をほかに使わない API と、大きなレスポンス。
	big := `{"s":"` + strings.Repeat("あいうえお", 1<<14) + `"}`
	check("大きい", 1, "b", "/hello", `{"size":245760}`, 200, big)
	check("大きい再送", 1, "b", "/hello", `{"size":245760}`, 200, big)

	// ログは再送のたびに出るが、id は同じ。
	ids := map[string]int{}
	for _, m := range regexp.MustCompile(`"id":"(\w{32})"`).FindAllStringSubmatch(s.stdout(t), -1) {
		ids[m[1]]++
	}
	if len(ids) != 6 {
		t.Errorf("ログの種類が %d です: %v", len(ids), ids)
	}
}

// inside は、MySQL と同じネットワークの中で、サーバーや道具を動かすコンテナを作る。
func (db *database) inside(t *testing.T, env []string, command ...string) string {
	t.Helper()
	tool, err := dbTool()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "-d", "--network", "container:" + db.Container, "--volumes-from", db.Container + ":ro", "-v", tool + ":/w:ro"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	out, err := exec.Command("docker", append(append(args, "zuno-tools:1"), command...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		if t.Failed() {
			var out, errs bytes.Buffer
			cmd := exec.Command("docker", "logs", id)
			cmd.Stdout, cmd.Stderr = &out, &errs // エラーの説明が、大量のログに埋もれないように分ける
			cmd.Run()
			t.Logf("%v:\n%s\nエラー出力:\n%s", command, tailOf(out.String(), 3000), tailOf(errs.String(), 3000))
		}
		exec.Command("docker", "rm", "-f", id).Run()
	})
	return id
}

// waitExit は、コンテナが終わるのを待ち、成功したことを確かめて、出力を返す。
func tailOf(s string, n int) string { return s[max(0, len(s)-n):] }

func waitExit(t *testing.T, id string) string {
	t.Helper()
	code, err := exec.Command("docker", "wait", id).Output()
	out, _ := exec.Command("docker", "logs", id).CombinedOutput()
	if err != nil || strings.TrimSpace(string(code)) != "0" {
		t.Fatalf("終了コード %s\n%s", code, out)
	}
	return string(out)
}

func logs(id string) string {
	out, _ := exec.Command("docker", "logs", id).Output()
	return string(out)
}

const players = 40

func (db *database) seed(t *testing.T, gems int) {
	db.sql(t, fmt.Sprintf(`INSERT INTO Player (id,name,gems,vip,total)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < %d) SELECT i, '', %d, 0, 0 FROM n`, players, gems))
}

// verify は、全員がちょうど draws 回だけ引いたことを、DB とログの両方で確かめる。
// 最初のジェムは、ちょうど draws 回分。最後の 1 回の再送は、前の成功を調べないと、ジェム不足で失敗する。
func (db *database) verify(t *testing.T, draws int, log string) {
	t.Helper()
	if got := db.sql(t, "SELECT COUNT(*) FROM Player WHERE gems = 0"); got != fmt.Sprint(players) {
		t.Errorf("ジェムが合っている人数: %s / %d", got, players)
	}
	if got := db.sql(t, fmt.Sprintf("SELECT COUNT(*) FROM (SELECT player_id FROM PlayerItem GROUP BY player_id HAVING SUM(count) = %d) x", draws)); got != fmt.Sprint(players) {
		t.Errorf("アイテムの数が合っている人数: %s / %d", got, players)
	}
	// 成功した全ての処理のログが、1 種類ずつ出ている。
	ids := map[string]bool{}
	for _, m := range regexp.MustCompile(`"id":"(\w{32})"`).FindAllStringSubmatch(log, -1) {
		ids[m[1]] = true
	}
	stored := strings.Fields(db.sql(t, `SELECT SUBSTRING(log, LOCATE('"id":"', log) + 6, 32) FROM zuno_idempotency`))
	if len(stored) != players*draws || len(ids) != players*draws {
		t.Errorf("DB に %d 件、ログに %d 種類。どちらも %d 件のはずです", len(stored), len(ids), players*draws)
	}
	for _, id := range stored {
		if !ids[id] {
			t.Errorf("%s のログが出ていません", id)
		}
	}
}

// 途中で何が壊れても、再送すれば、ちょうど 1 回だけ引いたことになる。
func TestExactlyOnce(t *testing.T) {
	t.Parallel()
	needDocker(t)
	load := func(t *testing.T, db *database, port string, draws, copies int) string {
		return db.inside(t, nil, "/w/db", "load", "http://127.0.0.1:"+port, fmt.Sprint(players), fmt.Sprint(draws), fmt.Sprint(copies))
	}
	running := func(id string) bool {
		out, _ := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", id).Output()
		return strings.TrimSpace(string(out)) == "true"
	}

	t.Run("同時に再送", func(t *testing.T) {
		t.Parallel()
		db := newDatabase(t, dbSource)
		db.seed(t, 3*25)
		app := db.inside(t, db.env("PORT=9001", "MYSQL_HOST=127.0.0.1"), "/w/app")
		t.Log(waitExit(t, load(t, db, "9001", 25, 3)))
		db.verify(t, 25, logs(app))
	})

	t.Run("MySQL との接続を切り続ける", func(t *testing.T) {
		t.Parallel()
		db := newDatabase(t, dbSource)
		db.seed(t, 3*50)
		app := db.inside(t, db.env("PORT=9002", "MYSQL_HOST=/var/run/mysqld/mysqld.sock", "MYSQL_CONNECTIONS=8"), "/w/app")
		client := load(t, db, "9002", 50, 2)
		kills := 0
		for running(client) {
			list := strings.Fields(db.sql(t, "SELECT id FROM information_schema.processlist WHERE db = '"+db.name+"' AND user = 'zuno'"))
			var sql strings.Builder
			for _, id := range list {
				fmt.Fprintf(&sql, "KILL %s;\n", id)
			}
			if _, err := db.Exec(db.name, sql.String()); err == nil { // 先に切れていればエラーになる
				kills += len(list)
			}
		}
		t.Logf("%d 回切断\n%s", kills, waitExit(t, client))
		if kills < 8 {
			t.Errorf("切断が %d 回だけです", kills)
		}
		db.verify(t, 50, logs(app))
	})

	// MySQL は、切った接続あての返事を、次につないだ別の接続に書くことがある (rt_db_answer)。
	// 他の人の返事を信じていれば、ジェムの数が合わなくなるか、500 になる。
	t.Run("絶え間なく切る", func(t *testing.T) {
		t.Parallel()
		db := newDatabase(t, dbSource)
		db.seed(t, 3*100)
		app := db.inside(t, db.env("PORT=9010", "MYSQL_HOST=/var/run/mysqld/mysqld.sock", "MYSQL_CONNECTIONS=8"), "/w/app")
		client := load(t, db, "9010", 100, 2)
		db.sql(t, `DELIMITER //
			CREATE PROCEDURE cut(n INT) BEGIN
				DECLARE x BIGINT;
				DECLARE CONTINUE HANDLER FOR 1094 BEGIN END; -- 先に切れていた
				WHILE n > 0 DO
					SET x = (SELECT id FROM information_schema.processlist WHERE db = '`+db.name+`' AND user = 'zuno' ORDER BY RAND() LIMIT 1);
					IF x IS NOT NULL THEN KILL x; END IF;
					DO SLEEP(0.001);
					SET n = n - 1;
				END WHILE;
			END//
			DELIMITER ;`)
		rounds := 0
		for running(client) {
			db.sql(t, "CALL cut(200)")
			rounds++
		}
		out := waitExit(t, client)
		all, _ := exec.Command("docker", "logs", app).CombinedOutput()
		t.Logf("最大 %d 回切断。別の接続の返事: %d 回\n%s", rounds*200, strings.Count(string(all), "合わない返事"), out)
		db.verify(t, 100, logs(app))
	})

	t.Run("COMMIT の前後で切る", func(t *testing.T) {
		t.Parallel()
		db := newDatabase(t, dbSource)
		db.seed(t, 3*25)
		proxy := db.inside(t, nil, "/w/db", "proxy", "127.0.0.1:3307", "127.0.0.1:3306", "5")
		app := db.inside(t, db.env("PORT=9003", "MYSQL_HOST=127.0.0.1:3307"), "/w/app")
		out := waitExit(t, load(t, db, "9003", 25, 1))
		t.Log(out)
		cuts := logs(proxy)
		if strings.Count(cuts, "送る前に") < 50 || strings.Count(cuts, "返事の前に") < 50 {
			t.Errorf("切断が足りません: %d 回", strings.Count(cuts, "\n"))
		}
		if strings.Contains(out, "ResultUnknown") {
			t.Errorf("idempotent なら、サーバーの中でやり直せるはずです: %s", out)
		}
		db.verify(t, 25, logs(app))
	})

	t.Run("サーバーを強制終了", func(t *testing.T) {
		t.Parallel()
		db := newDatabase(t, dbSource)
		db.seed(t, 3*80)
		app := db.inside(t, db.env("PORT=9004", "MYSQL_HOST=127.0.0.1"), "/w/app")
		client := load(t, db, "9004", 80, 1)
		kills := 0
		for running(client) {
			exec.Command("docker", "kill", app).Run()
			exec.Command("docker", "start", app).Run()
			time.Sleep(50 * time.Millisecond)
			kills++
		}
		t.Logf("%d 回終了\n%s", kills, waitExit(t, client))
		if kills < 3 {
			t.Errorf("強制終了が %d 回だけです", kills)
		}
		db.verify(t, 80, logs(app))
	})
}

// 問い合わせを途中で止められても (KILL)、接続が切れたときと同じように、つなぎ直してやり直す。
func TestDBInterrupted(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	s := startDB(t, db)
	db.sql(t, "INSERT INTO Player (id, name, vip, gems, total) VALUES (1, '', FALSE, 5, 0)")
	held := make(chan bool)
	go func() {
		db.sql(t, "BEGIN; SELECT * FROM Player WHERE id = 1 FOR UPDATE; DO SLEEP(2); COMMIT")
		close(held)
	}()
	time.Sleep(700 * time.Millisecond)
	done := make(chan string)
	go func() {
		status, out := s.post(t, "/rename", `{"id":1,"name":"勇者","vip":true,"total":7}`)
		done <- fmt.Sprint(status, " ", out)
	}()
	time.Sleep(300 * time.Millisecond)
	waiting := strings.Fields(db.sql(t, "SELECT id FROM information_schema.processlist WHERE db = '"+db.name+"' AND user = 'zuno' AND info LIKE '%FOR UPDATE%'"))
	if len(waiting) != 1 {
		t.Fatalf("行を待っている接続: %v", waiting)
	}
	db.sql(t, "KILL QUERY "+waiting[0])
	if got := <-done; !strings.HasPrefix(got, "200 ") || !strings.Contains(got, "勇者") {
		t.Error(got)
	}
	<-held
}

// idempotent でなければ、COMMIT の返事が届かないとき、結果が分からないことを正直に伝える。
func TestResultUnknown(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	db.inside(t, nil, "/w/db", "proxy", ":3308", "127.0.0.1:3306", "1")
	s := startDB(t, db, "MYSQL_HOST="+db.Addr+":3308")
	for id, want := range []string{"1", "0", "1", "0"} { // 返事の前と、送る前を交互に切る
		status, out := s.post(t, "/join", fmt.Sprintf(`{"id":%d,"name":"","vip":false,"total":0}`, id))
		if status != 503 || out != `{"error":"ResultUnknown"}` {
			t.Errorf("%d: %d %s", id, status, out)
		}
		if got := db.sql(t, fmt.Sprintf("SELECT COUNT(*) FROM Player WHERE id = %d", id)); got != want {
			t.Errorf("%d: 行が %s 個。%s 個のはずです", id, got, want)
		}
	}
}

// 2 人が互いの行を逆の順番で確保すると、片方は MySQL に取り消される。それをやり直して成功させる。
func TestDeadlock(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	db.seed(t, 1000000)
	app := db.inside(t, db.env("PORT=9005", "MYSQL_HOST=127.0.0.1"), "/w/app")
	before := db.sql(t, "SHOW GLOBAL STATUS LIKE 'Innodb_deadlocks'") + db.sql(t, "SELECT COUNT FROM information_schema.INNODB_METRICS WHERE NAME='lock_deadlocks'")
	t.Log(waitExit(t, db.inside(t, nil, "/w/db", "swap", "http://127.0.0.1:9005", "20", "30")))
	after := db.sql(t, "SHOW GLOBAL STATUS LIKE 'Innodb_deadlocks'") + db.sql(t, "SELECT COUNT FROM information_schema.INNODB_METRICS WHERE NAME='lock_deadlocks'")
	t.Logf("デッドロック: %s -> %s", before, after)
	if before == after {
		t.Error("デッドロックが起きていないので、テストになっていません")
	}
	// 奇数の人は 2 ずつ渡して 1 ずつもらい、偶数の人はその逆になる。
	if got := db.sql(t, "SELECT SUM(gems = 1000000 - 30), SUM(gems = 1000000 + 30), SUM(gems) FROM Player WHERE id <= 20"); got != "10\t10\t20000000" {
		t.Errorf("ジェムが合いません: %s\n%s", got, logs(app))
	}
}

// 作業場所が埋まったら列に並ばせ、長引けば 503 を返す。DB を使わない API は止まらない。
func TestAdmission(t *testing.T) {
	t.Parallel()
	t.Run("短い待ち", func(t *testing.T) { testAdmission(t, false) })
	t.Run("長い待ち", func(t *testing.T) { testAdmission(t, true) })
}

func testAdmission(t *testing.T, long bool) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	db.seed(t, 1000000)
	s := startDB(t, db, "MYSQL_CONNECTIONS=2")

	hold := func(seconds string) func() {
		done := make(chan error, 1)
		go func() {
			_, err := db.Exec(db.name, "BEGIN; SELECT * FROM Player WHERE id = 1 FOR UPDATE; SELECT SLEEP("+seconds+"); COMMIT")
			done <- err
		}()
		for range 100 {
			if strings.Contains(db.sql(t, "SELECT info FROM information_schema.processlist WHERE db = '"+db.name+"'"), "SLEEP("+seconds+")") {
				return func() {
					if err := <-done; err != nil {
						t.Error(err)
					}
				}
			}
		}
		t.Fatal("行を確保できません")
		return nil
	}
	type answer struct {
		status int
		body   string
		took   time.Duration
	}
	send := func(n int) chan answer {
		ch := make(chan answer, n)
		for range n {
			go func() {
				start := time.Now()
				status, body := s.post(t, "/rename", `{"id":1,"name":"x","vip":false,"total":1}`)
				ch <- answer{status, body, time.Since(start)}
			}()
		}
		return ch
	}

	if long {
		// 長引くと、列の人は 3 秒で、行を待つ人は 5 秒で諦める。
		// MySQL が諦める時刻を調べるのは約 1 秒ごとなので、6 秒を超えることもある。
		wait := hold("9")
		answers := send(20)
		busy, unavailable := 0, 0
		for range 20 {
			a := <-answers
			switch {
			case a.status == 503 && a.body == `{"error":"Busy"}` && a.took > 2500*time.Millisecond && a.took < 4500*time.Millisecond:
				busy++
			case a.status == 503 && a.body == `{"error":"Unavailable"}` && a.took > 4500*time.Millisecond && a.took < 7500*time.Millisecond:
				unavailable++
			default:
				t.Errorf("予想と違う返事: %+v", a)
			}
		}
		if busy != 18 || unavailable != 2 {
			t.Errorf("Busy %d, Unavailable %d", busy, unavailable)
		}
		wait()
		if status, out := s.post(t, "/player", `{"id":1}`); status != 200 {
			t.Errorf("空いた後も使えません: %d %s", status, out)
		}
		return
	}

	// 短い間なら、並んで待てば全員成功する。
	wait := hold("1")
	answers := send(20)
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	if status, _ := s.post(t, "/add", `{"a":1,"b":2}`); status != 200 || time.Since(start) > 200*time.Millisecond {
		t.Errorf("DB を使わない API が待たされました: %d %v", status, time.Since(start))
	}
	for range 20 {
		if a := <-answers; a.status != 200 {
			t.Errorf("待てば成功するはずです: %+v", a)
		}
	}
	wait()

	// 待っている間に切断した人がいても、他の人に影響しない。
	wait = hold("1.5")
	for range 30 {
		s.hangUp(t, request("/rename", `{"id":1,"name":"y","vip":false,"total":2}`)+request("/rename", `{"id":1,"name":"y","vip":false,"total":2}`))
	}
	answers = send(5)
	for range 5 {
		if a := <-answers; a.status != 200 || !strings.Contains(a.body, `"name":"x"`) {
			t.Errorf("切断の後: %+v", a)
		}
	}
	wait()

	// DB を待つ間に、同じ接続から次のリクエストが届いても、返事の順番は変わらない。
	wait = hold("0.3")
	rename := request("/rename", `{"id":1,"name":"z","vip":false,"total":3}`)
	add := request("/add", `{"a":1,"b":2}`)
	out, closed := s.raw(t, rename, add, add+rename[:50], rename[50:], add)
	if order := regexp.MustCompile(`"sum"|"name":"z"`).FindAllString(out, -1); strings.Join(order, " ") != `"name":"z" "sum" "sum" "name":"z" "sum"` || closed {
		t.Errorf("順番が違います: %q", out)
	}
	wait()

	// 処理中に終了を頼まれても、終わらせて返事をしてから止まる。
	wait = hold("1")
	answers = send(6)
	time.Sleep(300 * time.Millisecond)
	if out, err := exec.Command("docker", "stop", s.container).CombinedOutput(); err != nil {
		t.Errorf("%v %s", err, out)
	}
	for range 6 {
		if a := <-answers; a.status != 200 {
			t.Errorf("終了の途中: %+v", a)
		}
	}
	wait()
}

// hangUp は、リクエストを送ってから、返事を待たずに切る。
func (s *server) hangUp(t *testing.T, data string) {
	t.Helper()
	conn, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	conn.Close()
}

// 接続できないときは 503 を返し、MySQL が戻れば、起動し直さなくても動く。
func TestDBDown(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	env := func(more ...string) []string { return append([]string{"PORT=9006", "TOKEN_KEYS=1:" + keyA}, more...) }
	for name, e := range map[string][]string{
		"ポート":    db.env("PORT=9006", "MYSQL_HOST=127.0.0.1:3999"),
		"ソケット":   db.env("PORT=9007", "MYSQL_HOST=/nope.sock"),
		"パスワード":  db.env("PORT=9008", "MYSQL_HOST=127.0.0.1", "MYSQL_PASSWORD=wrong"),
		"データベース": db.env("PORT=9009", "MYSQL_HOST=127.0.0.1", "MYSQL_DATABASE=nope"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			app := db.inside(t, e, "/w/app")
			port := strings.TrimPrefix(e[len(db.env())], "PORT=")
			out, err := exec.Command("docker", "exec", app, "python3", "-c", `
import urllib.request, urllib.error, time
for i in range(100):
    try:
        urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:`+port+`/ping", b"")).read(); break
    except urllib.error.URLError: time.sleep(0.05)
for i in range(3):
    try: urllib.request.urlopen("http://127.0.0.1:`+port+`/player", b'{"id":1}')
    except urllib.error.HTTPError as e: print(e.code, e.headers["Retry-After"], e.read().decode())
`).CombinedOutput()
			if want := strings.Repeat("503 1 {\"error\":\"Unavailable\"}\n", 3); err != nil || string(out) != want {
				t.Errorf("got %q %v", out, err)
			}
			all, _ := exec.Command("docker", "logs", app).CombinedOutput()
			if n := strings.Count(string(all), "MySQL に接続できません"); n != 1 {
				t.Errorf("知らせが %d 回: %s", n, all)
			}
			t.Logf("%s", all)
		})
	}
	// 設定が足りなければ起動しない。
	for _, e := range [][]string{
		env(), env("MYSQL_HOST=127.0.0.1", "MYSQL_USER=a"), env("MYSQL_HOST=localhost", "MYSQL_USER=a", "MYSQL_DATABASE=b"),
		env("MYSQL_HOST=1.2.3", "MYSQL_USER=a", "MYSQL_DATABASE=b"), env("MYSQL_HOST=1.2.3.256", "MYSQL_USER=a", "MYSQL_DATABASE=b"),
		env("MYSQL_HOST=1.2.3.4:", "MYSQL_USER=a", "MYSQL_DATABASE=b"), env("MYSQL_HOST=1.2.3.4:5:6", "MYSQL_USER=a", "MYSQL_DATABASE=b"),
		env("MYSQL_HOST=1.2.3.4", "MYSQL_USER=a", "MYSQL_DATABASE=b", "MYSQL_CONNECTIONS=0"),
	} {
		id := db.inside(t, e, "/w/app")
		code, _ := exec.Command("docker", "wait", id).Output()
		if out, _ := exec.Command("docker", "logs", id).CombinedOutput(); strings.TrimSpace(string(code)) != "1" || !strings.Contains(string(out), "環境変数 MYSQL_") {
			t.Errorf("%v: %s %s", e, code, out)
		}
	}
}

// つながるのに何も返さない MySQL を、いつまでも待たない。ほかのリクエストも止めない。
func TestDBSilent(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tool, err := dbTool()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "run", "--rm", "-v", tool+":/w:ro", "-e", "PORT=9000", "-e", "TOKEN_KEYS=1:"+keyA,
		"-e", "MYSQL_HOST=127.0.0.1", "-e", "MYSQL_USER=a", "-e", "MYSQL_DATABASE=b", "zuno-tools:1", "python3", "-c", `
import socket, subprocess, threading, time, urllib.request, urllib.error
silent = socket.create_server(("127.0.0.1", 3306))
app = subprocess.Popen(["/w/app"])
def post(path, body=b""):
    start = time.time()
    try: status = urllib.request.urlopen("http://127.0.0.1:9000" + path, body).status
    except urllib.error.HTTPError as e: status = e.code
    return status, time.time() - start
while True:
    try: post("/ping"); break
    except urllib.error.URLError: time.sleep(0.05)
t = threading.Thread(target=lambda: print("待った結果", *post("/player", b'{"id":1}'))); t.start()
time.sleep(1)
status, took = post("/ping")
print("その間", status, took < 0.5)
t.join()
app.terminate()
print("終了", app.wait(5))
`).CombinedOutput()
	var took float64
	lines := strings.Split(string(out), "\n")
	if err != nil || len(lines) < 4 || lines[0] != "その間 200 True" || lines[len(lines)-2] != "終了 0" {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := fmt.Sscanf(lines[len(lines)-3], "待った結果 503 %f", &took); err != nil || took < 9.5 || took > 11.5 {
		t.Errorf("10 秒で諦めるはずです: %v\n%s", err, out)
	}
}

// 自作の RSA-OAEP を、Go の標準ライブラリで元に戻せる。
func TestRSA(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	for _, bits := range []int{1024, 2048, 3072, 4096} {
		for range 2 {
			key, err := rsa.GenerateKey(rand.Reader, bits)
			if err != nil {
				t.Fatal(err)
			}
			der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
			var inputs, texts [][]byte
			for n := range 20 {
				text := make([]byte, min(n*5, bits/8-42))
				rand.Read(text)
				texts = append(texts, text)
				inputs = append(inputs, append(append(binary.LittleEndian.AppendUint32(nil, uint32(len(text))), text...), block...))
			}
			for i, r := range tl.call(t, 'r', inputs...) {
				got, err := rsa.DecryptOAEP(sha1.New(), nil, key, r.data, nil)
				if err != nil || !bytes.Equal(got, texts[i]) {
					t.Errorf("%d ビット, %d バイト: %v", bits, len(texts[i]), err)
				}
			}
			long := make([]byte, bits/8-41)
			broken := append(append(binary.LittleEndian.AppendUint32(nil, 3), "abc"...), block[:len(block)/2]...)
			for _, r := range tl.call(t, 'r', append(append(binary.LittleEndian.AppendUint32(nil, uint32(len(long))), long...), block...), broken) {
				if len(r.data) != 0 {
					t.Errorf("%d ビット: 断るはずの入力が通りました", bits)
				}
			}
		}
	}
	var inputs [][]byte
	for n := range 200 {
		b := make([]byte, n)
		rand.Read(b)
		inputs = append(inputs, b)
	}
	for i, r := range tl.call(t, '1', inputs...) {
		if want := sha1.Sum(inputs[i]); !bytes.Equal(r.data, want[:]) {
			t.Errorf("SHA-1 %d バイト: %s", i, hex.EncodeToString(r.data))
		}
	}
}
