package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

const gatherSource = `
table Player { id: i64 key
  name: str(10)
  n: i32 }
table Item { player_id: i64 key
  item_id: i32 key
  count: i32(0..) }
table Tag { owner: i64 key
  name: str(10) key }
table Phone { id: i64 key
  device: str(10) unique
  n: i32 }

api /players (ids: [i64; ..4]) -> { list: [Player; ..4] } {
  let list = Player.get_all(ids)
  return { list }
}
api /tags (owner: i64, names: [str; ..3]) -> { tags: [Tag; ..3], two: [Tag; ..9] } {
  let tags = Tag.get_all(owner, names)
  let two: [Tag; ..9] = Tag.get_all(owner, ["a", "'"])
  return { tags, two }
}
// 素材を全部確保し、足りていれば減らす。
api /use (id: i64, items: [i32; ..3], n: i32) -> { items: [Item; ..3] } {
  let mut mine = Item.lock_all(id, items)
  require mine.len == items.len else fail NotEnough
  for i in 0..mine.len {
    require mine[i].count >= n else fail NotEnough
    mine[i].count = mine[i].count - n
  }
  return { items: mine }
}
// 同じ行を、いろいろな方法で何度確保しても、1 つの行として扱う。
api /mix (id: i64, ids: [i64; ..4]) -> { one: Player, all: [Player; ..4] } {
  let mut one = Player.lock(id) else fail NoPlayer
  let mut all = Player.lock_all(ids)
  let mut again = Player.lock(id) else fail NoPlayer
  let mut made = Player.lock_or({ id, name: "", n: 0 })
  one.n = one.n + 1
  for i in 0..all.len { add(all, i, 10) }
  again.n = again.n + 100
  made.n = made.n + 1000
  return { one, all }
}
fn add(mut all: [Player; ..4], i: i64, n: i32) { all[i].n = all[i].n + n }
api /open (id: i64, item_id: i32, n: i32) -> { count: i32 } {
  let mut item = Item.lock_or({ player_id: id, item_id, count: 5 })
  item.count = item.count + n
  return { count: item.count }
}
// 1 往復にまとめる。途中で失敗すれば、作った行も残らない。
api /open/two (id: i64, n: i32) -> { a: i32, b: i32, items: [Item; ..2] } {
  let mut a = Item.lock_or({ player_id: id, item_id: 1, count: n })
  let player = Player.lock(id) else fail NoPlayer
  let mut b = Item.lock_or({ player_id: id, item_id: 1, count: n + 1 })
  let items = Item.get_all(id, [1, 2])
  a.count = a.count + 1
  b.count = b.count + 1
  return { a: a.count, b: b.count, items }
}
api /phone (id: i64, device: str) -> { n: i32 } {
  let mut p = Phone.lock_or({ id, device, n: 0 })
  p.n = p.n + 1
  return { n: p.n }
}
api /phone/named (id: i64, device: str) { let p = Phone.lock_or({ id, device, n: 0 }) else fail Taken }
`

// get_all、lock_all、lock_or。
func TestGather(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, gatherSource)
	s := startBinary(t, build(t, gatherSource), db.env("MYSQL_CONNECTIONS=4")...)
	db.sql(t, `INSERT INTO Player VALUES (1,'a',0),(2,'b',0),(3,'c',0);
		INSERT INTO Item VALUES (1,1,5),(1,2,6),(2,1,7);
		INSERT INTO Tag VALUES (1,'a'),(1,''''),(1,'あ'),(2,'a')`)
	player := func(id int, name string, n int) string {
		return fmt.Sprintf(`{"id":"%d","name":"%s","n":%d}`, id, name, n)
	}
	a, b, c := player(1, "a", 0), player(2, "b", 0), player(3, "c", 0)
	item := func(id, count int) string {
		return fmt.Sprintf(`{"player_id":"1","item_id":%d,"count":%d}`, id, count)
	}
	tag := func(name string) string { return `{"owner":"1","name":"` + name + `"}` }
	const notEnough, internal = `{"error":"NotEnough"}`, `{"error":"Internal"}`
	for _, tt := range []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"key の順に並ぶ", "/players", `{"ids":[3,1,2]}`, 200, `{"list":[` + a + "," + b + "," + c + `]}`},
		{"空", "/players", `{"ids":[]}`, 200, `{"list":[]}`},
		{"重複とない行", "/players", `{"ids":[2,9,2,-9223372036854775808]}`, 200, `{"list":[` + b + `]}`},
		{"文字列の key", "/tags", `{"owner":1,"names":["あ","') OR 1=1 -- ","a"]}`, 200,
			`{"tags":[` + tag("a") + "," + tag("あ") + `],"two":[` + tag("'") + "," + tag("a") + `]}`},
		{"使う", "/use", `{"id":1,"items":[2,1],"n":5}`, 200, `{"items":[` + item(1, 0) + "," + item(2, 1) + `]}`},
		{"足りない", "/use", `{"id":1,"items":[2,1],"n":1}`, 422, notEnough},
		{"持っていない", "/use", `{"id":1,"items":[2,3],"n":1}`, 422, notEnough},
		{"失敗したら減らない", "/use", `{"id":1,"items":[1,2],"n":0}`, 200, `{"items":[` + item(1, 0) + "," + item(2, 1) + `]}`},
		{"混ぜる", "/mix", `{"id":2,"ids":[3,2]}`, 200, `{"one":` + player(2, "b", 1111) + `,"all":[` + player(2, "b", 1111) + "," + player(3, "c", 10) + `]}`},
		{"混ぜたものがない", "/mix", `{"id":4,"ids":[3,2]}`, 422, `{"error":"NoPlayer"}`},
		{"保存されている", "/players", `{"ids":[2,3,4]}`, 200, `{"list":[` + player(2, "b", 1111) + "," + player(3, "c", 10) + `]}`},
		{"なければ作る", "/open", `{"id":7,"item_id":1,"n":2}`, 200, `{"count":7}`},
		{"あれば読む", "/open", `{"id":7,"item_id":1,"n":2}`, 200, `{"count":9}`},
		{"変えなくても作る", "/open", `{"id":7,"item_id":2,"n":0}`, 200, `{"count":5}`},
		{"範囲の外", "/open", `{"id":7,"item_id":3,"n":-6}`, 500, internal},
		{"まとめて作る", "/open/two", `{"id":3,"n":50}`, 200, `{"a":52,"b":52,"items":[{"player_id":"3","item_id":1,"count":50}]}`},
		{"まとめて読む", "/open/two", `{"id":3,"n":0}`, 200, `{"a":54,"b":54,"items":[{"player_id":"3","item_id":1,"count":52}]}`},
		{"途中で失敗", "/open/two", `{"id":8,"n":0}`, 422, `{"error":"NoPlayer"}`},
		{"unique を作る", "/phone", `{"id":1,"device":"x"}`, 200, `{"n":1}`},
		{"今の行を使う", "/phone", `{"id":1,"device":"y"}`, 200, `{"n":2}`},
		{"unique の重複", "/phone", `{"id":2,"device":"x"}`, 422, `{"error":"Duplicate"}`},
		{"名前を付ける", "/phone/named", `{"id":2,"device":"x"}`, 422, `{"error":"Taken"}`},
	} {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s: got %d %.600s, want %d %.600s", tt.name, status, got, tt.status, tt.want)
		}
	}
	if got := db.sql(t, "SELECT CONCAT(player_id, ' ', item_id, ' ', count) FROM Item WHERE player_id > 2 ORDER BY player_id, item_id"); got != "3 1 54\n7 1 9\n7 2 5" {
		t.Errorf("Item: %q", got)
	}

	// まだない行を、大勢で同時に作って変える。1 つも失われない。
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 5 {
				if status, out := s.post(t, "/open", `{"id":100,"item_id":1,"n":1}`); status != 200 {
					t.Errorf("%d %s", status, out)
				}
			}
		})
	}
	wg.Wait()
	if got := db.sql(t, "SELECT count FROM Item WHERE player_id = 100"); got != "85" {
		t.Errorf("同時に変更: %s", got)
	}
}

// 確かめる、読む、決める、書く、の順番を守らない api は、コンパイルできない。
func TestOrder(t *testing.T) {
	t.Parallel()
	const head = `table A { id: i64 key, n: i32, next: i64 }
table B { a: i64 key, b: i64 key, n: i32 }
master M { id: i32 key, n: i32 }
fn read(id: i64) -> i32 {
  let a = A.get(id) else fail No
  return a.n
}
fn write(id: i64) { B.add({ a: id, b: 1, n: 1 }) }
fn lower(mut a: A) { a.n = a.n - 1 }
api /a (id: i64, ids: [i64; ..3]) {
`
	const wrote, loop, third, ok = "行目で書いた後なので、もう行を読めません", "for の中 (そこから呼ぶ関数も含む) では、行を読めません", "行を読むのは 2 段までですが、ここは 3 段目です", ""
	tests := []struct{ name, src, want string }{
		{"insert の後", "B.insert({ a: 1, b: 1, n: 1 }) else fail X\nlet a = A.get(id) else fail No", "12:11: 11 " + wrote},
		{"削除の後", "B.delete(1, 1)\nlet b: [B; ..3] = B.list(id)", wrote},
		{"行の変更の後", "let mut a = A.lock(id) else fail No\na.n = 1\nlet b: [B; ..3] = B.list(id)", "13:21: 12 " + wrote},
		{"関数の中の変更の後", "let mut a = A.lock(id) else fail No\nlower(a)\nlet b: [B; ..3] = B.list(id)", "13:21: 9 " + wrote},
		{"lock_all の行の変更の後", "let mut a = A.lock_all(ids)\na[0].n = 1\nlet b: [B; ..3] = B.list(id)", wrote},
		{"関数の中で書いた後に、関数の中で読む", "write(1)\nprint(read(2))", "5:13: 8 " + wrote},
		{"片方の道だけで書いた後", "if id > 0 { write(1) }\nprint(read(2))", wrote},
		{"書いた道は終わる", "if id > 0 {\n write(1)\n return\n}\nprint(read(2))", ok},
		{"書いた道は失敗する", "if id > 0 {\n write(1)\n fail X\n} else { }\nprint(read(2))", ok},
		{"繰り返しの中で書いた後", "for i in 0..3 { write(i) }\nprint(read(2))", wrote},
		{"書く値を読む", "B.add({ a: 1, b: 1, n: read(1) })", ok},
		{"保存する前の行の変更", "let mut b: B = { a: 1, b: 1, n: 1 }\nb.n = 2\nB.insert({ a: 1, b: b.n, n: read(1) })", ok},
		{"繰り返しの中", "for i in ids {\n let a = A.get(i) else fail No\n}", "12:12: " + loop},
		{"繰り返しの中の関数", "for i in ids { print(read(i)) }", "5:13: " + loop},
		{"回すリストを読む", "for a in A.get_all(ids) { print(a.n) }", ok},
		{"繰り返しの中のマスターデータ", "for i in 0..3 {\n let m = M.get(i) else fail No\n}\nwrite(1)\nlet n = M.all()", ok},
		{"3 段", "let a = A.get(id) else fail No\nlet b = A.get(a.next) else fail No\nlet c = A.get(b.next) else fail No", "13:11: " + third},
		{"関数の中で 3 段", "print(read(1))\nprint(read(2))\nprint(read(3))", third},
		{"まとめて 2 段", "let a = A.get(id) else fail No\nlet x = A.get(2) else fail No\nlet b = A.get(a.next) else fail No\nlet c: [B; ..3] = B.list(x.next)", ok},
		{"どちらの道も 2 段まで", "let a = A.get(id) else fail No\nif a.n > 0 { print(read(1)) } else { print(read(2)) }", ok},
		{"片方の道が 2 段で、その後にもう 1 段", "if id > 0 {\n print(read(1))\n print(read(2))\n}\nprint(read(3))", third},
		{"lock_all の型", "let a = A.lock_all([\"a\"])", "i64 が必要ですが、str です"},
		{"lock_all に数", "let a = A.lock_all(id)", "i64 のリストが必要ですが、i64 です"},
		{"lock_all の key の数", "let b = B.lock_all(ids)", "B.lock_all の引数は 2 個ですが、1 個"},
		{"get_all の上限", "let a: [A; ..2] = A.get_all(ids)", "リストの上限が足りません。引数のリストと同じ 3 以上に"},
		{"get_all の else", "let a = A.get_all(ids) else fail X", "なかった行は、結果に入りません"},
		{"get_all の行の変更", "let mut a = A.get_all(ids)", "get と list で読んだ行は、変更しても保存されません"},
		{"lock_all の写し", "let mut a = A.lock_all(ids)\nlet mut b = a", "行のリストの写しは、変更しても保存されません"},
		{"lock_all の行の写し", "let mut a = A.lock_all(ids)\nlet mut b = a[0]", "行の写しは、変更しても保存されません"},
		{"lock_or の項目", "let mut a = A.lock_or({ id })", "項目 n がありません"},
	}
	for _, tt := range tests {
		_, err := compileSource("a.zn", head+tt.src+"\n}", false)
		if tt.want == ok && err != nil || tt.want != ok && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: %v\n  期待は %q", tt.name, err, tt.want)
		}
	}
}
