package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"zuno/internal/toolchain"
)

// /same は、読んだ行を JSON のまま返す api と、いったん構造体にしてから返す api の組。
// 後者は、行を計算にも使っている (.len や項目) ので、構造体に組み立てられる。
const directSource = `
table Row { owner: i64 key
  id: i32 key
  big: i64
  small: i32
  on: bool
  name: str(50)
  at: Instant
  day: GameDay
  big2: i64?
  small2: i32?
  on2: bool?
  name2: str(50)?
  at2: Instant?
  day2: GameDay? }
table Pair { a: i32 key
  b: i32 key }
table Wrong { id: i64 key
  n: i32
  m: i64 }
struct Page { rows: [Row; ..40], n: i32 }

api /list (owner: i64) -> { rows: [Row; ..40] } {
  let rows: [Row; ..40] = Row.list(owner)
  return { rows }
}
api /list/built (owner: i64) -> { rows: [Row; ..40] } {
  let rows: [Row; ..40] = Row.list(owner)
  require rows.len >= 0 else fail Never
  return { rows }
}
api /one (owner: i64, id: i32) -> { row: Row } {
  let row = Row.get(owner, id) else fail None
  return { row }
}
api /one/built (owner: i64, id: i32) -> { row: Row } {
  let row = Row.get(owner, id) else fail None
  require row.id == id else fail Never
  return { row }
}
// いろいろな読み方と、2 回の return、同じ行を 2 か所に置く書き方。
api /many (owner: i64, ids: [i32; ..5], short: bool) -> { all: [Row; ..40], first: [Row; ..2], last: [Row; ..2], some: [Row; ..5], again: [Row; ..2], one: Row } {
  let all: [Row; ..40] = Row.list(owner)
  let first: [Row; ..2] = Row.first(owner)
  let last: [Row; ..2] = Row.last_before(owner, 3)
  let some = Row.get_all(owner, ids)
  let one = Row.get(owner, 1) else fail None
  if short { return { all, first: last, last: first, some, again: last, one } }
  return { all, first, last, some, again: first, one }
}
api /pairs (a: i32, b: i32) -> { list: [Pair; ..3], one: Pair } {
  let list: [Pair; ..3] = Pair.list(a)
  let one = Pair.get(a, b) else fail None
  return { list, one }
}
// if の中と外で、同じ名前を使う。
api /either (owner: i64, tail: bool) -> { rows: [Row; ..2] } {
  if tail {
    let rows: [Row; ..2] = Row.last(owner)
    return { rows }
  }
  let rows: [Row; ..2] = Row.first_after(owner, 3)
  return { rows }
}
// 片方の return だけが、読んだ行でないもの。
api /mixed (owner: i64, empty: bool) -> Page {
  let rows: [Row; ..40] = Row.list(owner)
  if empty { return { rows: [], n: 0 } }
  return { rows, n: 1 }
}
// 読んだ行を返す前に、書く。
api /touch (owner: i64, b: i32) -> { row: Row, rows: [Row; ..40] } {
  let row = Row.get(owner, 1) else fail None
  let rows: [Row; ..40] = Row.list(owner)
  Pair.insert({ a: 100, b }) else fail Dup
  return { row, rows }
}
api /wrong (id: i64) -> { w: Wrong } {
  let w = Wrong.get(id) else fail None
  return { w }
}
`

func TestDirect(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, directSource)
	prog, err := compileSource("direct.zn", directSource, false)
	if err != nil {
		t.Fatal(err)
	}
	// 狙った読み取りだけが、JSON のまま返す関数になっているか。
	for name, want := range map[string]bool{
		"rt_direct_list_Row_1": true, "rt_direct_get_Row": true, "rt_direct_take_get_all_Row": true, "rt_direct_take_last_before_Row_2": true, "rt_direct_take_list_Pair_1": true,
		"rt_direct_last_Row_1": true, "rt_direct_first_after_Row_2": true,
		"rt_list_Row_1": true, "rt_get_Row": true, "rt_take_get_all_Row": false, "rt_take_list_Pair_1": false, "rt_get_Wrong": false,
	} {
		if got := strings.Contains(prog.asm, "\nzn_"+name+":"); got != want {
			t.Errorf("%s: あるか=%v", name, got)
		}
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=2")...)

	// 桁数と符号の境目を全部通す。残りは、でたらめな値。
	var bigs, smalls []int64
	for n := int64(1); n > 0 && n <= 1e18; n *= 10 {
		bigs = append(bigs, n-1, n, -n, n+n/3)
		if n <= 1e9 {
			smalls = append(smalls, n-1, n, -n, n+n/3)
		}
	}
	bigs = append(bigs, 9223372036854775807, -9223372036854775808, 8999999999999999999, 9000000000000000000)
	smalls = append(smalls, 2147483647, -2147483648)
	names := []string{"", "勇者", `"`, `\\`, "a\nb", "\x01\x1f", strings.Repeat("あ", 50), strings.Repeat(`"`, 50), "0123456789abcdef", "0123456789abcde\t"}
	hex := func(s string) string { return fmt.Sprintf("CONVERT(X'%X' USING utf8mb4)", s) }
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(list []int64) int64 { return list[r.IntN(len(list))] }
	null := func(s string) string {
		if r.IntN(3) == 0 {
			return "NULL"
		}
		return s
	}
	owners := []int64{1, -1, 0, 9223372036854775807, 99}
	var rows []string
	for o, owner := range owners[:4] {
		for id := range 30 {
			k := o*30 + id
			rows = append(rows, fmt.Sprintf("(%d,%d,%d,%d,%d,%s,'%d-02-03 04:05:06.%03d','2027-%02d-28',%s,%s,%s,%s,%s,%s)", owner, id, bigs[k%len(bigs)], smalls[k%len(smalls)], k%2, hex(names[k%len(names)]),
				1000+r.IntN(8999), r.IntN(1000), r.IntN(12)+1, null(fmt.Sprint(pick(bigs))), null(fmt.Sprint(pick(smalls))), null(fmt.Sprint(r.IntN(2))), null(hex(names[r.IntN(len(names))])), null("'2027-01-01 00:00:00.000'"), null("'9999-12-31'")))
		}
	}
	db.sql(t, "INSERT INTO `Row` VALUES "+strings.Join(rows, ","))
	db.sql(t, "INSERT INTO Pair VALUES (1,1),(1,2),(1,-3),(2,5),(3,1),(3,2),(3,3),(3,4)")

	ask := func(path, body string) string {
		status, got := s.post(t, path, body)
		if !json.Valid([]byte(got)) {
			t.Errorf("%s %s: JSON ではありません: %.300s", path, body, got)
		}
		return fmt.Sprint(status, " ", got)
	}
	both := func(path, body string) {
		if got, want := ask(path, body), ask(path+"/built", body); got != want {
			t.Errorf("%s %s:\n got %.3000s\nwant %.3000s", path, body, got, want)
		}
	}
	for _, owner := range owners {
		both("/list", fmt.Sprintf(`{"owner":"%d"}`, owner))
		for id := range 31 {
			both("/one", fmt.Sprintf(`{"owner":"%d","id":%d}`, owner, id))
		}
	}

	// /list の結果を基準に、ほかの読み方を確かめる。
	var page struct{ Rows []json.RawMessage }
	_, body := s.post(t, "/list", `{"owner":"1"}`)
	if json.Unmarshal([]byte(body), &page); len(page.Rows) != 30 {
		t.Fatalf("行の数: %d", len(page.Rows))
	}
	list := func(ids ...int) string {
		var parts []string
		for _, id := range ids {
			parts = append(parts, string(page.Rows[id]))
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	all := strings.TrimSuffix(strings.TrimPrefix(body, `{"rows":`), "}")
	for _, tt := range []struct{ path, body, want string }{
		{"/many", `{"owner":"1","ids":[7,2,99],"short":false}`, `200 {"all":` + all + `,"first":` + list(0, 1) + `,"last":` + list(2, 1) + `,"some":` + list(2, 7) + `,"again":` + list(0, 1) + `,"one":` + string(page.Rows[1]) + `}`},
		{"/many", `{"owner":"1","ids":[],"short":true}`, `200 {"all":` + all + `,"first":` + list(2, 1) + `,"last":` + list(0, 1) + `,"some":[],"again":` + list(2, 1) + `,"one":` + string(page.Rows[1]) + `}`},
		{"/many", `{"owner":"99","ids":[1],"short":false}`, `422 {"error":"None"}`},
		{"/pairs", `{"a":1,"b":2}`, `200 {"list":[{"a":1,"b":-3},{"a":1,"b":1},{"a":1,"b":2}],"one":{"a":1,"b":2}}`},
		{"/pairs", `{"a":3,"b":1}`, `500 {"error":"Internal"}`}, // 上限は 3 行
		{"/pairs", `{"a":2,"b":5}`, `200 {"list":[{"a":2,"b":5}],"one":{"a":2,"b":5}}`},
		{"/either", `{"owner":"1","tail":true}`, `200 {"rows":` + list(29, 28) + `}`},
		{"/either", `{"owner":"1","tail":false}`, `200 {"rows":` + list(4, 5) + `}`},
		{"/touch", `{"owner":"1","b":1}`, `200 {"row":` + string(page.Rows[1]) + `,"rows":` + all + `}`},
		{"/touch", `{"owner":"1","b":1}`, `422 {"error":"Dup"}`},
		{"/touch", `{"owner":"1","b":2}`, `200 {"row":` + string(page.Rows[1]) + `,"rows":` + all + `}`},
		{"/mixed", `{"owner":"1","empty":false}`, `200 {"rows":` + all + `,"n":1}`},
		{"/mixed", `{"owner":"1","empty":true}`, `200 {"rows":[],"n":0}`},
	} {
		if got := ask(tt.path, tt.body); got != tt.want {
			t.Errorf("%s %s:\n got %.2000s\nwant %.2000s", tt.path, tt.body, got, tt.want)
		}
	}

	if got := db.sql(t, "SELECT b FROM Pair WHERE a = 100"); got != "1\n2" {
		t.Errorf("/touch で書いた行: %q", got)
	}

	// テーブルの形が違って数でないものが届いても、壊れた JSON を返さない。
	db.sql(t, "ALTER TABLE Wrong MODIFY n VARCHAR(40), MODIFY m VARCHAR(40)")
	for i, tt := range []struct{ n, m, want string }{
		{"12", "34", `200 {"w":{"id":"0","n":12,"m":"34"}}`}, {"007", "1", `200 {"w":{"id":"1","n":7,"m":"1"}}`}, {"7", "0000000012", `200 {"w":{"id":"2","n":7,"m":"12"}}`},
		{"1x", "1", ""}, {"", "1", ""}, {"1", "", ""}, {"1", "12345678x", ""}, {"1", "12345678901x34567", ""}, {"1", `1234567890123456"8`, ""}, {"1", "9999999999999999999", ""}, {"9999999999", "1", ""},
		{"1", "12345678901234567890123", ""}, {"-", "1", ""}, {"1", "1-2", ""}, {":", "1", ""}, {"/", "1", ""},
	} {
		db.sql(t, fmt.Sprintf("INSERT INTO Wrong VALUES (%d,'%s','%s')", i, tt.n, tt.m))
		if tt.want == "" {
			tt.want = `500 {"error":"Internal"}`
		}
		if got := ask("/wrong", fmt.Sprintf(`{"id":"%d"}`, i)); got != tt.want {
			t.Errorf("n=%q m=%q: got %s, want %s", tt.n, tt.m, got, tt.want)
		}
	}

	// 大勢が同時に読んでも、行を待つ間に替わったリクエストと混ざらない。
	want := map[int64]string{}
	for _, owner := range owners {
		want[owner] = ask("/list", fmt.Sprintf(`{"owner":"%d"}`, owner))
	}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 40 {
				owner := owners[(i+k)%len(owners)]
				status, got := s.post(t, "/list", fmt.Sprintf(`{"owner":"%d"}`, owner))
				if got := fmt.Sprint(status, " ", got); got != want[owner] {
					t.Errorf("同時に読む: owner=%d got %.300s", owner, got)
					return
				}
			}
		}()
	}
	wg.Wait()
}
