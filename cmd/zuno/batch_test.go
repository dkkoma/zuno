package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const batchSource = `
table Player { id: i64 key
  gems: i32
  next: i64 }
table Item { player_id: i64 key
  item_id: i32 key
  count: i32 }
table Mark { id: i64 key }

api /login (id: i64) -> { token: str } { return { token: issue_token(id, 3600) } }
api /me () -> { id: i64 } auth id { return { id } }

// 続けて読む。1 つ目がないとき、2 つ目がないとき、途中で失敗した後も、同じ接続を使い続けられる。
api /three (a: i64, b: i64) -> { first: Player, second: Player, items: [Item; ..3] } {
  let first = Player.get(a) else fail NoFirst
  let second = Player.get(b) else fail NoSecond
  let items: [Item; ..3] = Item.list(a)
  return { first, second, items }
}
// 前の結果を使うので、まとめられない。
api /follow (id: i64) -> { second: Player } {
  let first = Player.get(id) else fail NoFirst
  let second = Player.get(first.next) else fail NoSecond
  return { second }
}
// 同じ行を 2 回確保しても、別のテーブルと混ぜても、変更は全部残る。
api /locks (a: i64, b: i64) -> { a: i32, b: i32, count: i32 } {
  let mut x = Player.lock(a) else fail NoFirst
  let mut item = Item.lock(a, 1) else fail NoItem
  let mut y = Player.lock(b) else fail NoSecond
  let seen = Player.get(a) else fail NoFirst
  x.gems = x.gems + 1
  y.gems = y.gems + 10
  item.count = item.count + 100
  let after = Player.get(a) else fail NoFirst
  let other = Item.get(a, 1) else fail NoItem
  require after.gems == x.gems && seen.gems <= x.gems else fail Broken
  return { a: x.gems, b: y.gems, count: other.count }
}
// 書いた直後に、まとめて読む。
api /write (id: i64, n: i32) -> { one: Item, all: [Item; ..100], marks: [Mark; ..3] } {
  let mut i = 0
  while i < n {
    Item.add({ player_id: id, item_id: i / 2, count: 1 })
    i = i + 1
  }
  let one = Item.get(id, 0) else fail Broken
  let all: [Item; ..100] = Item.list(id)
  let marks: [Mark; ..3] = Mark.list(id)
  return { one, all, marks }
}
// 続けて insert する。どれが重複しても、正しい名前で失敗する。
api /marks (a: i64, b: i64, c: i64) {
  Mark.insert({ id: a }) else fail First
  Mark.insert({ id: b }) else fail Second
  Mark.insert({ id: c }) else fail Second
  Item.add({ player_id: a, item_id: 1, count: 1 })
  Item.insert({ player_id: a, item_id: 1, count: 1 }) else fail Third
}

// 冪等。SQL を送る前に失敗する条件と、送った後に失敗する条件がある。
api /buy (limit: i32) -> { gems: i32 } auth id idempotent {
  let sale = Player.get(0) else fail Closed
  require sale.gems > 0 else fail SoldOut
  let mut p = Player.lock(id) else fail NoPlayer
  require p.gems >= 10 else fail NotEnoughGems
  p.gems = p.gems - 10
  Mark.insert({ id }) else fail Already
  return { gems: p.gems }
}
api /crash (by: i64) -> { n: i64 } auth id idempotent {
  let p = Player.get(id) else fail NoPlayer
  return { n: 100 / (p.gems - by) }
}
// 長くかかる処理。
api /slow (n: i64) -> { n: i64 } auth id idempotent {
  let mut p = Player.lock(1000) else fail NoPlayer
  p.gems = p.gems + 1
  return { n }
}
`

func startBatch(t *testing.T, env ...string) (*database, *server) {
	t.Helper()
	src := batchSource
	db := newDatabase(t, src)
	prog, err := compileSource("batch.zn", src, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"zn_rt_ask_get_Player", "zn_rt_ask_list_Item_1"} {
		if !strings.Contains(prog.asm, "call "+name) && !strings.Contains(prog.asm, strings.TrimPrefix(name, "zn_")+" の中") {
			t.Errorf("%s が使われていません", name)
		}
	}
	return db, startBinary(t, bin, db.env(env...)...)
}

// 続けて書いた読み取りと書き込みをまとめて送っても、1 つずつ送ったときと同じ結果になる。
func TestBatch(t *testing.T) {
	t.Parallel()
	db, s := startBatch(t, "MYSQL_CONNECTIONS=1")
	db.sql(t, "INSERT INTO Player VALUES (1,10,2),(2,20,3); INSERT INTO Item VALUES (1,1,5),(1,2,6)")
	const p1, p2 = `{"id":"1","gems":10,"next":"2"}`, `{"id":"2","gems":20,"next":"3"}`
	const items = `[{"player_id":"1","item_id":1,"count":5},{"player_id":"1","item_id":2,"count":6}]`
	check := func(path, body string, status int, want string) {
		t.Helper()
		if got, out := s.post(t, path, body); got != status || out != want {
			t.Errorf("%s %s: got %d %.300s, want %d %.300s", path, body, got, out, status, want)
		}
	}
	check("/three", `{"a":1,"b":2}`, 200, `{"first":`+p1+`,"second":`+p2+`,"items":`+items+`}`)
	connection := db.sql(t, "SELECT id FROM information_schema.processlist WHERE db = '"+db.name+"' AND user = 'zuno'")
	check("/three", `{"a":9,"b":2}`, 422, `{"error":"NoFirst"}`)
	check("/three", `{"a":1,"b":9}`, 422, `{"error":"NoSecond"}`)
	check("/three", `{"a":8,"b":9}`, 422, `{"error":"NoFirst"}`)
	check("/three", `{"a":2,"b":1}`, 200, `{"first":`+p2+`,"second":`+p1+`,"items":[]}`)
	check("/three", `{"a":1,"b":1}`, 200, `{"first":`+p1+`,"second":`+p1+`,"items":`+items+`}`)
	check("/follow", `{"id":1}`, 200, `{"second":`+p2+`}`)
	check("/follow", `{"id":2}`, 422, `{"error":"NoSecond"}`)
	check("/locks", `{"a":1,"b":2}`, 200, `{"a":11,"b":30,"count":105}`)
	check("/locks", `{"a":1,"b":1}`, 200, `{"a":22,"b":22,"count":205}`)
	check("/locks", `{"a":2,"b":1}`, 422, `{"error":"NoItem"}`)
	check("/locks", `{"a":1,"b":9}`, 422, `{"error":"NoSecond"}`)
	check("/locks", `{"a":9,"b":1}`, 422, `{"error":"NoFirst"}`)
	check("/locks", `{"a":1,"b":2}`, 200, `{"a":23,"b":40,"count":305}`)

	check("/marks", `{"a":1,"b":2,"c":3}`, 422, `{"error":"Third"}`)
	check("/marks", `{"a":1,"b":1,"c":3}`, 422, `{"error":"Second"}`)
	db.sql(t, "INSERT INTO Mark VALUES (50)")
	check("/marks", `{"a":50,"b":1,"c":3}`, 422, `{"error":"First"}`)
	check("/marks", `{"a":1,"b":2,"c":50}`, 422, `{"error":"Second"}`)
	check("/marks", `{"a":1,"b":2,"c":2}`, 422, `{"error":"Second"}`)
	if got := db.sql(t, "SELECT id FROM Mark"); got != "50" {
		t.Errorf("取り消されていません: %q", got)
	}
	if now := db.sql(t, "SELECT id FROM information_schema.processlist WHERE db = '"+db.name+"' AND user = 'zuno'"); now != connection {
		t.Errorf("途中で接続が切れました: %s -> %s", connection, now)
	}
	check("/write", `{"id":50,"n":3}`, 200, `{"one":{"player_id":"50","item_id":0,"count":2},"all":[{"player_id":"50","item_id":0,"count":2},{"player_id":"50","item_id":1,"count":1}],"marks":[{"id":"50"}]}`)
	check("/write", `{"id":60,"n":1}`, 200, `{"one":{"player_id":"60","item_id":0,"count":1},"all":[{"player_id":"60","item_id":0,"count":1}],"marks":[]}`)
	// 1 つの文にまとめる行数の上限を越える。
	check("/write", `{"id":70,"n":5000}`, 500, `{"error":"Internal"}`)
	if got := db.sql(t, "SELECT COUNT(*) FROM Item WHERE player_id = 70"); got != "0" && got != "2500" {
		t.Errorf("5000 件の add: %s", got)
	}
}

// 前回成功した後で、同じ条件なら失敗するようになっていても、再送には前回の答えを返す。
func TestReplayBeforeFail(t *testing.T) {
	t.Parallel()
	db, s := startBatch(t)
	db.sql(t, "INSERT INTO Player VALUES (0,1,0),(1,10,0),(2,10,0),(3,0,0)")
	check := func(name string, id int64, key, path, body string, status int, want string) {
		t.Helper()
		if got, out := s.as(t, id, key, path, body); got != status || out != want {
			t.Errorf("%s: got %d %.200s, want %d %.200s", name, got, out, status, want)
		}
	}
	const buy = `{"limit":1}`
	check("1 回目", 1, "k", "/buy", buy, 200, `{"gems":0}`)
	check("ジェムが足りなくなってからの再送", 1, "k", "/buy", buy, 200, `{"gems":0}`)
	check("別のキー", 1, "other", "/buy", buy, 422, `{"error":"NotEnoughGems"}`)
	db.sql(t, "UPDATE Player SET gems = 100 WHERE id = 1")
	check("重複するようになってからの再送", 1, "k", "/buy", buy, 200, `{"gems":0}`)
	check("重複", 1, "other", "/buy", buy, 422, `{"error":"Already"}`)
	db.sql(t, "UPDATE Player SET gems = 0 WHERE id = 0")
	check("売り切れてからの再送", 1, "k", "/buy", buy, 200, `{"gems":0}`)
	check("売り切れ", 2, "k", "/buy", buy, 422, `{"error":"SoldOut"}`)
	db.sql(t, "DELETE FROM Player WHERE id = 0")
	check("終わってからの再送", 1, "k", "/buy", buy, 200, `{"gems":0}`)
	check("終わった", 2, "k", "/buy", buy, 422, `{"error":"Closed"}`)
	check("終わってから、同じキーで違う中身", 1, "k", "/buy", `{"limit":2}`, 422, `{"error":"IdempotencyKeyReused"}`)
	check("不正な本文は調べるまでもない", 1, "k", "/buy", `{"limit":"x"}`, 400, `{"error":"BadRequest"}`)

	check("割り切れる", 1, "c", "/crash", `{"by":50}`, 200, `{"n":"2"}`)
	db.sql(t, "UPDATE Player SET gems = 50 WHERE id = 1")
	check("0 で割るようになってからの再送", 1, "c", "/crash", `{"by":50}`, 200, `{"n":"2"}`)
	check("0 で割る", 1, "d", "/crash", `{"by":50}`, 500, `{"error":"Internal"}`)
	if got := db.sql(t, "SELECT gems FROM Player WHERE id IN (1,2) ORDER BY id"); got != "50\n10" {
		t.Errorf("再送で変更されています: %q", got)
	}
}

// 同じキーの処理がまだ途中なら、失敗したとは言わず、後で送り直してもらう。
func TestReplayWhileRunning(t *testing.T) {
	t.Parallel()
	db, s := startBatch(t)
	db.sql(t, "INSERT INTO Player VALUES (1,0,0),(1000,0,0)")
	held := make(chan error, 1)
	go func() {
		_, err := db.Exec(db.name, "BEGIN; SELECT * FROM Player WHERE id = 1000 FOR UPDATE; SELECT SLEEP(2); COMMIT")
		held <- err
	}()
	wait := func(what string) {
		t.Helper()
		for range 100 {
			if strings.Contains(db.sql(t, "SELECT info FROM information_schema.processlist WHERE db = '"+db.name+"' AND id != CONNECTION_ID()"), what) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s が始まりません", what)
	}
	wait("SLEEP(2)")
	first := make(chan string)
	go func() {
		status, out := s.as(t, 1, "k", "/slow", `{"n":7}`)
		first <- fmt.Sprint(status, out)
	}()
	wait("WHERE `id`=1000 FOR UPDATE")
	if status, out := s.as(t, 1, "k", "/buy", `{"limit":1}`); status != 503 { // Closed になる条件
		t.Errorf("処理中の再送: %d %s", status, out)
	}
	if status, out := s.as(t, 1, "k2", "/buy", `{"limit":1}`); status != 422 || out != `{"error":"Closed"}` {
		t.Errorf("別のキー: %d %s", status, out)
	}
	if err := <-held; err != nil {
		t.Error(err)
	}
	if got := <-first; got != `200{"n":"7"}` && got != `200 {"n":"7"}` {
		t.Errorf("待っていたほう: %s", got)
	}
	if status, out := s.as(t, 1, "k", "/slow", `{"n":7}`); status != 200 || out != `{"n":"7"}` {
		t.Errorf("終わった後の再送: %d %s", status, out)
	}
}
