package main

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

const columnsSource = `
table User { id: i64 key
  name: str(20) unique
  gems: i32
  memo: str(100)?
  seen: Instant?
  vip: bool
  day: GameDay }
table Item { user_id: i64 key
  kind: str(5) key
  count: i32
  note: str(50) }
event Saw { user: User }

api /new (user: User) { User.insert(user) else fail Taken }
api /give (user_id: i64, kind: str(5), count: i32, note: str(50)) { Item.insert({ user_id, kind, count, note }) else fail Taken }
api /show (id: i64) -> { user: User, items: [Item; ..9] } {
  let user = User.get(id) else fail None
  let items: [Item; ..9] = Item.list(id)
  return { user, items }
}

// 行があるかだけを見る。項目は 1 つも使わない。
api /exists (id: i64) -> { yes: bool } {
  let user = User.get(id) else fail None
  return { yes: true }
}
api /one (id: i64) -> { gems: i32 } {
  let user = User.get(id) else fail None
  return { gems: user.gems }
}
// 名前で引いて、名前も使う。
api /byname (name: str(20)) -> { id: i64, name: str } {
  let user = User.get_by_name(name) else fail None
  return { id: user.id, name: user.name }
}
// for、.len、添字で使う。
api /count (id: i64) -> { n: i64, sum: i32 } {
  let items: [Item; ..9] = Item.list(id)
  let mut sum = 0
  for item in items { sum = sum + item.count }
  return { n: items.len, sum: narrow(sum) }
}
api /kinds (id: i64) -> { first: str, n: i64 } {
  let items: [Item; ..9] = Item.list(id)
  require items.len > 0 else fail None
  return { first: items[0].kind, n: items.len }
}
// 関数に渡したり、ログに書いたりする行は、全部の項目が要る。
api /passed (id: i64) -> { memo: str } {
  let user = User.get(id) else fail None
  return { memo: memo(user) }
}
api /logged (id: i64) -> { gems: i32 } {
  let user = User.get(id) else fail None
  log Saw { user }
  return { gems: user.gems }
}
// 同じ名前の変数で、違う項目を使う。
api /either (id: i64, which: bool) -> { text: str } {
  if which {
    let user = User.get(id) else fail None
    return { text: user.name }
  }
  let user = User.get(id) else fail None
  return { text: user.memo.or("なし") }
}
// 同じ行を 2 回確保する。片方だけが使う項目も、もう片方から変わって見える。
api /twice (id: i64) -> { gems: i32, vip: bool } {
  let mut user = User.lock(id) else fail None
  let mut same = User.lock(id) else fail None
  user.gems = user.gems + 1
  same.vip = !same.vip
  return { gems: same.gems, vip: user.vip }
}
// 読まない項目のある行を変更しても、読まなかった項目は変わらない。
api /items/add (id: i64, n: i32) {
  let mut items: [Item; ..9] = Item.lock_all(id, ["a", "b"])
  for i in 0..items.len { items[i].count = items[i].count + n }
}
fn memo(user: User) -> str { return user.memo.or("なし") }
fn narrow(n: i32) -> i32 { return n }
`

// 使わない項目は MySQL に頼まず、それでも結果が変わらないことを確かめる。
func TestColumns(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, columnsSource)
	prog, err := compileSource("columns.zn", columnsSource, false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile("SELECT (?:`\\w+`,?|1)+ FROM `(?:User|Item)`").FindAllString(prog.asm, -1) {
		seen[strings.ReplaceAll(m, "`", "")] = true
	}
	var got []string
	for s := range seen {
		got = append(got, s)
	}
	sort.Strings(got)
	want := []string{
		"SELECT 1 FROM User",
		"SELECT count FROM Item",
		"SELECT gems FROM User",
		"SELECT gems,vip FROM User", // lock。全部の api で使う項目を合わせる
		"SELECT id,name FROM User",
		"SELECT kind FROM Item",
		"SELECT kind,count FROM Item", // lock_all
		"SELECT kind,count,note FROM Item",
		"SELECT name,gems,memo,seen,vip,day FROM User",
		"SELECT name,memo FROM User",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("SQL:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=1")...)

	user := func(gems int, vip bool) string {
		return fmt.Sprintf(`{"id":"1","name":"勇者","gems":%d,"memo":"めも","seen":1798797165123,"vip":%v,"day":"2027-01-01"}`, gems, vip)
	}
	item := func(kind string, count int) string {
		return fmt.Sprintf(`{"user_id":"1","kind":"%s","count":%d,"note":"n%s"}`, kind, count, kind)
	}
	show := func(gems int, vip bool, a, b int) string {
		return `{"user":` + user(gems, vip) + `,"items":[` + item("a", a) + "," + item("b", b) + "," + item("c", 7) + `]}`
	}
	for _, tt := range []struct {
		path, body string
		status     int
		want       string
	}{
		{"/new", `{"user":` + user(10, false) + `}`, 200, `{}`},
		{"/give", item("a", 1), 200, `{}`}, {"/give", item("b", 2), 200, `{}`}, {"/give", item("c", 7), 200, `{}`},
		{"/show", `{"id":1}`, 200, show(10, false, 1, 2)},
		{"/exists", `{"id":1}`, 200, `{"yes":true}`},
		{"/exists", `{"id":2}`, 422, `{"error":"None"}`},
		{"/one", `{"id":1}`, 200, `{"gems":10}`},
		{"/byname", `{"name":"勇者"}`, 200, `{"id":"1","name":"勇者"}`},
		{"/count", `{"id":1}`, 200, `{"n":"3","sum":10}`},
		{"/count", `{"id":2}`, 200, `{"n":"0","sum":0}`},
		{"/kinds", `{"id":1}`, 200, `{"first":"a","n":"3"}`},
		{"/passed", `{"id":1}`, 200, `{"memo":"めも"}`},
		{"/logged", `{"id":1}`, 200, `{"gems":10}`},
		{"/either", `{"id":1,"which":true}`, 200, `{"text":"勇者"}`},
		{"/either", `{"id":1,"which":false}`, 200, `{"text":"めも"}`},
		{"/twice", `{"id":1}`, 200, `{"gems":11,"vip":true}`},
		{"/items/add", `{"id":1,"n":5}`, 200, `{}`},
		{"/show", `{"id":1}`, 200, show(11, true, 6, 7)},
	} {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s %s: got %d %.900s, want %d %s", tt.path, tt.body, status, got, tt.status, tt.want)
		}
	}
	if out := s.stdout(t); !strings.Contains(out, `"memo":"めも","seen":"2027-01-01T`) {
		t.Errorf("ログ: %.600s", out)
	}
}
