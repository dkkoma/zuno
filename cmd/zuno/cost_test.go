package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// 往復、読む行、書く行の上限を、いろいろな書き方で計算する。
func TestCost(t *testing.T) {
	t.Parallel()
	const head = `const TEN = 10
table A { id: i64 key, n: i32, next: i64 }
table B { a: i64 key, b: i64 key, n: i32 }
table Long { id: i64 key, body: str(16000) }
table U { id: id key, n: i32 }
master M { id: i32 key, n: i32 }
fn add(id: i64) { B.add({ a: id, b: 1, n: 1 }) }
fn many(id: i64, n: i64) { for i in 0..n { B.add({ a: id, b: i, n: 1 }) } }
fn first(id: i64) {
  for i in 0..5 {
    add(i)
    if i == id { return }
  }
}
`
	const api = "api /a (id: i64, ids: [i64; ..3], n: i32(1..20), k: i32, m: i32(-5..5)) {\n"
	tests := []struct{ name, api, src, want string }{
		{"何もしない", api, "", "0 0 0"},
		{"読むだけ", api, "let a = A.get(id) else fail No", "1 1 0"},
		{"確保だけでも COMMIT を送る", api, "let a = A.lock(id) else fail No", "2 1 0"},
		{"確保して変更", api, "let mut a = A.lock(id) else fail No\na.n = 1", "2 1 1"},
		{"1 往復で 3 つ読む", api, "let a = A.get(id) else fail No\nlet b: [B; ..7] = B.list(id)\nlet c = A.get_all(ids)", "1 11 0"},
		{"受け取るリストのほうが大きい", api, "let c: [A; ..50] = A.get_all(ids)", "1 3 0"},
		{"渡す数が分かっている", api, "let c: [A; ..50] = A.get_all([1, id])", "1 2 0"},
		{"まとめて確保して変更", api, "let mut a = A.lock_all(ids)\nfor i in 0..a.len { a[i].n = 1 }", "2 3 3"},
		{"なければ作る", api, "let mut a = A.lock_or({ id, n: 1, next: 1 })\na.n = 2", "2 1 1"},
		{"多いほうの道", api, "if id > 0 { add(1) } else {\n add(1)\n add(2)\n}", "1 0 2"},
		{"失敗する道は数えない", api, "if id > 0 {\n add(1)\n add(2)\n fail No\n}\nadd(1)", "1 0 1"},
		{"終わる道", api, "if id > 0 {\n add(1)\n add(2)\n return\n}\nadd(1)", "1 0 2"},
		{"リストの数だけ", api, "for i in ids { add(i) }", "1 0 3"},
		{"定数の数だけ", api, "for i in 2..TEN { add(i) }", "1 0 8"},
		{"引数の範囲", api, "for i in 0..n { add(i) }", "1 0 20"},
		{"引数の範囲から計算", api, "let twice = n * 2 + ids.len\nfor i in 0..twice { add(i) }", "1 0 43"},
		{"負から始まる", api, "for i in m..n { add(i) }", "1 0 25"},
		{"二重の繰り返し", api, "for i in 0..n { for j in ids { add(j) } }", "1 0 60"},
		{"内側の回数が外側の番号で決まる", api, "for i in 0..4 { for j in 0..i { add(j) } }", "1 0 12"},
		{"1 回も回らない", api, "for i in 5..2 { add(i) }", "0 0 0"},
		{"関数に渡した数", api, "many(id, 4)\nmany(id, n)", "1 0 24"},
		{"途中で抜ける", api, "for i in ids {\n add(i)\n if i > 3 { break }\n}", "1 0 3"},
		{"途中で終わる", api, "for i in 0..9 {\n add(i)\n if i == id { return }\n}", "1 0 9"},
		{"関数の途中で終わる", api, "first(id)", "1 0 5"},
		{"行を消す", api, "B.delete(1, 1)", "1 0 1"},
		{"回数が決まらない", api, "for i in 0..k { add(i) }", "? 0 ? 回数が決まりません"},
		{"始まりが決まらない", api, "for i in k..3 { add(i) }", "? 0 ? 回数が決まりません"},
		{"変わる変数", api, "let mut c = 3\nc = k\nfor i in 0..c { add(i) }", "? 0 ? 回数が決まりません"},
		{"回数が決まらなくても、DB を使わない", api, "let mut c = 0\nfor i in 0..k { c = c + 1 }\nadd(c)", "1 0 1"},
		{"まとめて消す", api, "B.delete_all(id)", "1 0 ? 行の数が決まりません"},
		{"文が多いと、途中で送る", api, "for i in 0..2500 { B.delete(1, i) }", "3 0 2500"},
		{"長いと、途中で送る", api, "for i in 0..10 { Long.insert({ id: i, body: \"\" }) }", "2 0 10"},
		{"冪等の記録", "api /a () auth id idempotent {\n", "let mut u = U.lock(id) else fail No\nu.n = 1", "2 1 2"},
		{"冪等の記録だけ", "api /a () auth id idempotent {\n", "", "1 0 1"},
		{"マスターデータ", api, "let one = M.get(1) else fail No\nfor x in M.all() { print(x.n) }", "0 0 0"},
	}
	for _, tt := range tests {
		prog, err := compileSource("a.zn", head+tt.api+tt.src+"\n}", false)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		c := prog.costs[0]
		got := strings.TrimSpace(fmt.Sprintf("%s %s %s %s", count(c.Trips), count(c.Reads), count(c.Writes), strings.Join(c.Why, " / ")))
		numbers, why, _ := strings.Cut(tt.want, " 回数")
		if why == "" {
			numbers, why, _ = strings.Cut(tt.want, " 行の数")
		}
		if !strings.HasPrefix(got, numbers) || !strings.Contains(got, why) || why == "" && got != numbers {
			t.Errorf("%s: %s\n  期待は %s", tt.name, got, tt.want)
		}
	}
}

// 一番重くなるように使い、往復の数と応答の長さが、計算した上限を超えず、ちょうど届くことを確かめる。
func TestCostBound(t *testing.T) {
	t.Parallel()
	const src = `
table Row { id: i64 key
  name: str(20)
  n: i32
  on: bool
  at: Instant?
  day: GameDay }
table Long { id: i64 key
  body: str(16000) }
struct Nothing { }
api /token (id: id) -> { token: str } { return { token: issue_token(id, 1h) } }
api /none () { }
api /rows () -> { one: Row, rows: [Row; ..5], n: i32, none: Nothing } {
  let one = Row.get(-9000000000000000001) else fail No
  let rows: [Row; ..5] = Row.first()
  return { one, rows, n: -2000000000, none: { } }
}
api /follow (ids: [i64; ..3]) {
  let mut rows = Row.lock_all(ids)
  let next = Row.lock_all([rows[0].id, 5])
  for i in 0..rows.len { rows[i].n = rows[i].n + 1 }
}
api /deletes (n: i32(0..2500)) { for i in 0..n { Long.delete(i) } }
api /long (body: str(16000), n: i32(0..12)) { for i in 0..n { Long.insert({ id: i, body }) } }
api /once () auth id idempotent { }
`
	db := newDatabase(t, src)
	prog, err := compileSource("cost.zn", src, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		db.sql(t, fmt.Sprintf("INSERT INTO `Row` VALUES (%d, REPEAT(CHAR(1), 20), -2000000000, false, '1000-01-01 00:00:00', '2027-01-01')", -9000000000000000001-i))
	}
	tap := db.inside(t, nil, "/w/db", "tap", ":3309", "127.0.0.1:3306")
	host, _, _ := strings.Cut(db.Addr, ":")
	s := startServer(t, src, db.env("MYSQL_HOST="+host+":3309", "MYSQL_CONNECTIONS=1")...)

	_, token := s.post(t, "/token", `{"id":1}`)
	token = strings.Split(token, `"`)[3]
	sent := func() int { return strings.Count(logs(tap), "SQL") }
	call := func(path, body string) (trips int, reply string) {
		t.Helper()
		before := sent()
		out, _ := s.raw(t, fmt.Sprintf("POST %s HTTP/1.1\r\nAuthorization: Bearer %s\r\nIdempotency-Key: %d\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", path, token, before, len(body), body))
		head, reply, _ := strings.Cut(out, "\r\n\r\n")
		if !strings.Contains(head, " 200 ") {
			t.Fatalf("%s: %.300s", path, out)
		}
		time.Sleep(50 * time.Millisecond) // 中継の記録が届くのを待つ
		return sent() - before, reply
	}
	call("/rows", "{}") // 接続のときの SQL を、数えないように

	long := strings.Repeat("あ", 16000)
	tests := []struct {
		path, body string
		trips      int
	}{
		{"/none", "{}", 0},
		{"/rows", "{}", 1},
		{"/follow", `{"ids":[-9000000000000000001,-9000000000000000002,-9000000000000000003]}`, 3},
		{"/deletes", `{"n":2500}`, 3},
		{"/long", `{"n":12,"body":"` + long + `"}`, 2}, // 上限は、区切りが一番悪いとして 3
		{"/once", "{}", 1},
	}
	for _, tt := range tests {
		for _, c := range prog.costs {
			if c.API.Path != tt.path {
				continue
			}
			trips, reply := call(tt.path, tt.body)
			most := c.Trips
			if trips != tt.trips || int64(trips) > most || tt.path != "/long" && int64(trips) != most {
				t.Errorf("%s: 往復は %d 回、期待は %d 回、上限は %d 回", tt.path, trips, tt.trips, most)
			}
			if c.Texts != 0 || int64(len(reply)) != c.Bytes {
				t.Errorf("%s: 応答は %d バイト、上限は %d バイトと文字列 %d 個\n%.600s", tt.path, len(reply), c.Bytes, c.Texts, reply)
			}
		}
	}
}
