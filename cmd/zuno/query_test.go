package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

const querySource = `
table Player {
  id: i64 key
  device: str(20) unique
  guild: i32 index
  gems: i32(0..1000)
}
table Mail { player_id: i64 key
  mail_id: i32 key
  title: str(10) }
table News { id: i32 key }

struct Entry { n: i32(1..3), tags: [str(2); ..2], big: i64(-5..) }

api /check (count: i32(1..10), name: str(3), low: i64(..-1), list: [i32(0..5); ..3], e: Entry) -> { n: i32 } { return { n: count } }
api /set (id: i64, device: str(20), guild: i32, gems: i32) { Player.insert({ id, device, guild, gems }) else fail Taken }
api /device (device: str) -> { p: Player } {
  let p = Player.get_by_device(device) else fail None
  return { p }
}
// 同じ行を、key と別の項目の両方で確保しても、1 つの行として扱う。
api /both (id: i64, device: str) -> { gems: i32 } {
  let mut a = Player.lock(id) else fail None
  let mut b = Player.lock_by_device(device) else fail NoDevice
  a.gems = a.gems + 1
  b.gems = b.gems + 10
  return { gems: a.gems }
}
api /device/change (id: i64, device: str) {
  let mut p = Player.lock(id) else fail None
  p.device = device
}
api /gems (id: i64, n: i32) {
  let mut p = Player.lock(id) else fail None
  p.gems = p.gems + n
}
api /guild (guild: i32) -> { all: [Player; ..3], few: [Player; ..2], new: [Player; ..2] } {
  let all: [Player; ..3] = Player.list_by_guild(guild)
  let few: [Player; ..2] = Player.first_by_guild(guild)
  let new: [Player; ..2] = Player.last_by_guild(guild)
  return { all, few, new }
}
api /mail (id: i64, from: i32) -> { first: [Mail; ..2], last: [Mail; ..2], after: [Mail; ..2], before: [Mail; ..2], news: [News; ..2], older: [News; ..2] } {
  let first: [Mail; ..2] = Mail.first(id)
  let last: [Mail; ..2] = Mail.last(id)
  let after: [Mail; ..2] = Mail.first_after(id, from)
  let before: [Mail; ..2] = Mail.last_before(id, from)
  let news: [News; ..2] = News.last()
  let older: [News; ..2] = News.last_before(from)
  return { first, last, after, before, news, older }
}
api /mail/send (id: i64, mail_id: i32, title: str(10)) { Mail.insert({ player_id: id, mail_id, title }) else fail Sent }
api /mail/delete (id: i64, mail_id: i32) { Mail.delete(id, mail_id) }
api /leave (id: i64, again: bool) {
  let mut p = Player.lock(id) else fail None
  p.gems = 7
  Mail.delete_all(id)
  Player.delete(id)
  if again { Player.insert({ id, device: "new", guild: 9, gems: 1 }) }
}
table Bag { player_id: i64 key
  item_id: i32 key
  count: i32(0..99) }
api /bag (id: i64, a: i32, b: i32) {
  Bag.add({ player_id: id, item_id: 1, count: a }) else fail BagFull
  Bag.add({ player_id: id, item_id: 2, count: b }) else fail BagFull
}
api /bag/plain (id: i64, n: i32) { Bag.add({ player_id: id, item_id: 1, count: n }) }
`

// 引数の範囲、キー以外での検索、続きの読み取り、削除。
func TestQuery(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, querySource)
	prog, err := compileSource("query.zn", querySource, false)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=1")...)
	db.sql(t, "INSERT INTO News VALUES (1),(2),(3),(4)")

	const bad = `{"error":"BadRequest"}`
	checkBody := func(count, name, low, list, entry string) string {
		return fmt.Sprintf(`{"count":%s,"name":%s,"low":%s,"list":%s,"e":%s}`, count, name, low, list, entry)
	}
	const entry = `{"n":3,"tags":["ああ"],"big":-5}`
	player := func(id int, device string, guild, gems int) string {
		return fmt.Sprintf(`{"id":"%d","device":"%s","guild":%d,"gems":%d}`, id, device, guild, gems)
	}
	mail := func(ids ...int) string {
		var list []string
		for _, id := range ids {
			list = append(list, fmt.Sprintf(`{"player_id":"1","mail_id":%d,"title":"m%d"}`, id, id))
		}
		return "[" + strings.Join(list, ",") + "]"
	}
	type step struct {
		name, path, body string
		status           int
		want             string
	}
	steps := []step{
		{"範囲の中", "/check", checkBody("10", `"あいう"`, "-1", "[0,5]", entry), 200, `{"n":10}`},
		{"大きい", "/check", checkBody("11", `"a"`, "-1", "[]", entry), 400, bad},
		{"小さい", "/check", checkBody("0", `"a"`, "-1", "[]", entry), 400, bad},
		{"長い", "/check", checkBody("1", `"あいうえ"`, "-1", "[]", entry), 400, bad},
		{"上限だけ", "/check", checkBody("1", `"a"`, "0", "[]", entry), 400, bad},
		{"リストの中", "/check", checkBody("1", `"a"`, "-1", "[6]", entry), 400, bad},
		{"構造体の中", "/check", checkBody("1", `"a"`, "-1", "[]", `{"n":4,"tags":[],"big":0}`), 400, bad},
		{"構造体の中のリスト", "/check", checkBody("1", `"a"`, "-1", "[]", `{"n":3,"tags":["abc"],"big":0}`), 400, bad},
		{"i64 の下限", "/check", checkBody("1", `"a"`, "-1", "[]", `{"n":3,"tags":["ab"],"big":-6}`), 400, bad},

		{"作る 1", "/set", `{"id":1,"device":"a","guild":5,"gems":10}`, 200, `{}`},
		{"作る 2", "/set", `{"id":2,"device":"b","guild":5,"gems":20}`, 200, `{}`},
		{"作る 3", "/set", `{"id":3,"device":"c","guild":5,"gems":30}`, 200, `{}`},
		{"unique の重複", "/set", `{"id":4,"device":"a","guild":5,"gems":0}`, 422, `{"error":"Taken"}`},
		{"範囲の外は保存できない", "/set", `{"id":4,"device":"d","guild":5,"gems":1001}`, 500, `{"error":"Internal"}`},
		{"引く", "/device", `{"device":"b"}`, 200, `{"p":` + player(2, "b", 5, 20) + `}`},
		{"ない", "/device", `{"device":"B"}`, 422, `{"error":"None"}`},
		{"同じ行を別の方法で", "/both", `{"id":1,"device":"a"}`, 200, `{"gems":21}`},
		{"別の行", "/both", `{"id":1,"device":"b"}`, 200, `{"gems":22}`},
		{"2 つ目がない", "/both", `{"id":1,"device":"z"}`, 422, `{"error":"NoDevice"}`},
		{"使われている値に変える", "/device/change", `{"id":1,"device":"b"}`, 422, `{"error":"Duplicate"}`},
		{"変える", "/device/change", `{"id":1,"device":"A"}`, 200, `{}`},
		{"引いて負にする", "/gems", `{"id":1,"n":-23}`, 500, `{"error":"Internal"}`},
		{"ちょうど 0", "/gems", `{"id":1,"n":-22}`, 200, `{}`},
		{"index で引く", "/guild", `{"guild":5}`, 200, `{"all":[` + player(1, "A", 5, 0) + "," + player(2, "b", 5, 30) + "," + player(3, "c", 5, 30) +
			`],"few":[` + player(1, "A", 5, 0) + "," + player(2, "b", 5, 30) + `],"new":[` + player(3, "c", 5, 30) + "," + player(2, "b", 5, 30) + `]}`},
		{"誰もいない", "/guild", `{"guild":6}`, 200, `{"all":[],"few":[],"new":[]}`},
	}
	for i := range 5 {
		steps = append(steps, step{"送る", "/mail/send", fmt.Sprintf(`{"id":1,"mail_id":%d,"title":"m%d"}`, i+1, i+1), 200, `{}`})
	}
	steps = append(steps, []step{
		{"続きを読む", "/mail", `{"id":1,"from":3}`, 200, `{"first":` + mail(1, 2) + `,"last":` + mail(5, 4) + `,"after":` + mail(4, 5) + `,"before":` + mail(2, 1) + `,"news":[{"id":4},{"id":3}],"older":[{"id":2},{"id":1}]}`},
		{"消す", "/mail/delete", `{"id":1,"mail_id":4}`, 200, `{}`},
		{"ないものを消す", "/mail/delete", `{"id":1,"mail_id":4}`, 200, `{}`},
		{"消えている", "/mail", `{"id":1,"from":9}`, 200, `{"first":` + mail(1, 2) + `,"last":` + mail(5, 3) + `,"after":[],"before":` + mail(5, 3) + `,"news":[{"id":4},{"id":3}],"older":[{"id":4},{"id":3}]}`},
		{"退会", "/leave", `{"id":1,"again":false}`, 200, `{}`},
		{"手紙もない", "/mail", `{"id":1,"from":9}`, 200, `{"first":[],"last":[],"after":[],"before":[],"news":[{"id":4},{"id":3}],"older":[{"id":4},{"id":3}]}`},
		{"もういない", "/device", `{"device":"A"}`, 422, `{"error":"None"}`},
		{"消して作り直す", "/leave", `{"id":2,"again":true}`, 200, `{}`},
		{"新しい行だけ", "/device", `{"device":"new"}`, 200, `{"p":` + player(2, "new", 9, 1) + `}`},
		{"足す", "/bag", `{"id":1,"a":99,"b":1}`, 200, `{}`},
		{"あふれたら名前が返る", "/bag", `{"id":1,"a":0,"b":99}`, 422, `{"error":"BagFull"}`},
		{"i32 もあふれる", "/bag", `{"id":1,"a":2147483647,"b":0}`, 422, `{"error":"BagFull"}`},
		{"負は足せない", "/bag", `{"id":1,"a":-1,"b":0}`, 422, `{"error":"BagFull"}`},
		{"名前なし", "/bag/plain", `{"id":1,"n":1}`, 500, `{"error":"Internal"}`},
	}...)
	for _, tt := range steps {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s: got %d %.600s, want %d %.600s", tt.name, status, got, tt.status, tt.want)
		}
	}
	if got := db.sql(t, "SELECT item_id, count FROM Bag"); got != "1\t99\n2\t1" {
		t.Errorf("Bag: %q", got)
	}
}

func TestQueryErrors(t *testing.T) {
	t.Parallel()
	const head = "table A { id: i64 key, n: i32 index, u: str(5) unique }\ntable B { a: i64 key, b: i64 key }\napi /a () {\n  "
	tests := []struct{ name, src, want string }{
		{"index のない項目", head + "let x = A.get_by_n(1) else fail No\n}", "get_by_n は使えません。A に、unique を付けた n という項目が必要"},
		{"unique は list できない", head + "let x: [A; ..3] = A.list_by_u(\"\")\n}", "index を付けた u"},
		{"delete_all の全部の key", head + "B.delete_all(1, 2)\n}", "B.delete_all の引数は 1 個ですが、2 個"},
		{"key が 1 つの delete_all", head + "A.delete_all(1)\n}", "delete を使います"},
		{"delete の key 不足", head + "B.delete(1)\n}", "B.delete の引数は 2 個ですが、1 個"},
		{"続きの引数", head + "let x: [B; ..3] = B.first(1, 2)\n}", "B.first の引数は 0 から 1 個"},
		{"上限のない last", head + "let x = B.last(1)\n}", "読む行数の上限"},
		{"逆の範囲", "table A { id: i64 key, n: i32(3..1) }\napi /a () { }", "1:31: i32 の範囲として"},
		{"i32 に入らない範囲", "api /a (n: i32(0..3000000000)) { }", "i32 の範囲として"},
		{"変数の範囲", "api /a () {\n let x: i32(0..3) = 1\n}", "2:12:"},
	}
	for _, tt := range tests {
		if _, err := compileSource("a.zn", tt.src, false); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}
