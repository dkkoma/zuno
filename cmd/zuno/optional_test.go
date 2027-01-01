package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

const optionalSource = `
master Item { id: i32 key, name: str, next: i32? ref Item, limit: i32(1..9)? }
table Player {
  id: i64 key
  name: str(20)?
  guild: i32(0..)? index
  vip: bool?
  until: Instant?
  day: GameDay?
  total: i64?
}
struct S { n: i32, tag: str? }
event Seen { who: str?, s: S? }

api /echo (a: i64?, b: str(3)?, s: S?, list: [i32(0..5)?; ..3], n: i32) -> { a: i64?, b: str?, s: S?, list: [i32?; ..3], n: i32, none: bool, or: i64 } {
  log Seen { who: b, s }
  return { a, b, s, list, n, none: a == none, or: a.or(n + 1) }
}
api /all (a: i64?) -> { a: i64? } { return { a } }
api /pick (a: str?, b: str?) -> { x: str, n: i64 } {
  let x = a.or(b.or("どちらもない"))
  let y = b else fail NoB
  return { x, n: y.len + maybe(x.len > 3).or(100) }
}
fn maybe(yes: bool) -> i32? {
  if yes { return 7 }
  return none
}
// 箱の中身は、元を書き換えても、取り出したほうを書き換えても変わらない。
api /copies () -> { s: S, o: S?, a: S, b: S, c: S } {
  let mut s: S = { n: 1, tag: "x" }
  let mut o: S? = s
  s.n = 2
  let mut a = o else fail Broken
  a.n = 3
  a.tag = none
  let mut b = o.or(s)
  b.n = 4
  let empty: S? = none
  let c = empty.or(s)
  s.n = 5
  require o != none else fail Broken
  return { s, o, a, b, c }
}
api /item (id: i32) -> { item: Item, next: str } {
  let item = Item.get(id) else fail None
  let next = Item.get(item.next.or(id)) else fail None
  return { item, next: next.name }
}
api /new (p: Player) { Player.insert(p) else fail Taken }
api /set (p: Player) -> { same: bool } {
  let mut q = Player.lock(p.id) else fail None
  q.name = p.name
  q.guild = p.guild
  q.vip = p.vip
  q.until = p.until
  q.day = p.day
  q.total = p.total
  return { same: p.name == none }
}
api /get (id: i64) -> { p: Player, late: bool } {
  let p = Player.get(id) else fail None
  return { p, late: p.until.or(now()) < now() }
}
api /guild (guild: i32) -> { list: [Player; ..5] } {
  let list: [Player; ..5] = Player.list_by_guild(guild)
  return { list }
}
`

func TestOptional(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, optionalSource)
	prog, err := compileSource("optional.zn", optionalSource, false)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "master.json"), []byte(`{"Item":[{"id":1,"name":"剣","next":2,"limit":null},{"id":2,"name":"盾","limit":9}]}`), 0o644)
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=1", "MASTER_FILE=/data/master.json", "volume:"+dir)...)

	const empty = `{"id":"1","name":null,"guild":null,"vip":null,"until":null,"day":null,"total":null}`
	const full = `{"id":"2","name":"勇者","guild":0,"vip":false,"until":1798797165123,"day":"2027-01-01","total":"-9223372036854775808"}`
	const bad = `{"error":"BadRequest"}`
	steps := []struct {
		name, path, body string
		status           int
		want             string
	}{
		{"全部ある", "/echo", `{"a":1,"b":"あいう","s":{"n":1,"tag":"t"},"list":[1,null,3],"n":9}`, 200,
			`{"a":"1","b":"あいう","s":{"n":1,"tag":"t"},"list":[1,null,3],"n":9,"none":false,"or":"1"}`},
		{"null", "/echo", `{"a":null,"b": null,"s":{"n":1,"tag":null},"list":[],"n":9}`, 200,
			`{"a":null,"b":null,"s":{"n":1,"tag":null},"list":[],"n":9,"none":true,"or":"10"}`},
		{"省略", "/echo", `{"list":[],"n":0}`, 200, `{"a":null,"b":null,"s":null,"list":[],"n":0,"none":true,"or":"1"}`},
		{"途中だけ省略", "/echo", `{"a":0,"s":{"n":1},"list":[null],"n":9}`, 200, `{"a":"0","b":null,"s":{"n":1,"tag":null},"list":[null],"n":9,"none":false,"or":"0"}`},
		{"順番が違う", "/echo", `{"n":9,"list":[],"b":"","zz":null}`, 200, `{"a":null,"b":"","s":null,"list":[],"n":9,"none":true,"or":"10"}`},
		{"必要なものは省略できない", "/echo", `{"a":1,"list":[]}`, 400, bad},
		{"必要なものは null にできない", "/echo", `{"list":[],"n":null}`, 400, bad},
		{"nul", "/echo", `{"a":nul,"list":[],"n":1}`, 400, bad},
		{"2 回", "/echo", `{"a":null,"a":1,"list":[],"n":1}`, 400, bad},
		{"範囲の外", "/echo", `{"b":"1234","list":[],"n":1}`, 400, bad},
		{"リストの範囲の外", "/echo", `{"list":[6],"n":1}`, 400, bad},
		{"全部省略できる", "/all", `{}`, 200, `{"a":null}`},
		{"両方ある", "/pick", `{"a":"abcd","b":"xy"}`, 200, `{"x":"abcd","n":"9"}`},
		{"片方だけ", "/pick", `{"b":"xy"}`, 200, `{"x":"xy","n":"102"}`},
		{"ないと失敗", "/pick", `{"a":"abcd"}`, 422, `{"error":"NoB"}`},
		{"写し", "/copies", `{}`, 200, `{"s":{"n":5,"tag":"x"},"o":{"n":1,"tag":"x"},"a":{"n":3,"tag":null},"b":{"n":4,"tag":"x"},"c":{"n":2,"tag":"x"}}`},
		{"マスター", "/item", `{"id":1}`, 200, `{"item":{"id":1,"name":"剣","next":2,"limit":null},"next":"盾"}`},
		{"マスターの省略", "/item", `{"id":2}`, 200, `{"item":{"id":2,"name":"盾","next":null,"limit":9},"next":"盾"}`},
		{"NULL を入れる", "/new", `{"p":{"id":1}}`, 200, `{}`},
		{"値を入れる", "/new", `{"p":` + full + `}`, 200, `{}`},
		{"NULL を読む", "/get", `{"id":1}`, 200, `{"p":` + empty + `,"late":false}`},
		{"値を読む", "/get", `{"id":2}`, 200, `{"p":` + full + `,"late":true}`},
		{"index", "/guild", `{"guild":0}`, 200, `{"list":[` + full + `]}`},
		{"NULL から値へ", "/set", `{"p":` + strings.Replace(full, `"2"`, `"1"`, 1) + `}`, 200, `{"same":false}`},
		{"変わっている", "/get", `{"id":1}`, 200, `{"p":` + strings.Replace(full, `"2"`, `"1"`, 1) + `,"late":true}`},
		{"値から NULL へ", "/set", `{"p":` + strings.Replace(empty, `"1"`, `"2"`, 1) + `}`, 200, `{"same":true}`},
		{"NULL になった", "/get", `{"id":2}`, 200, `{"p":` + strings.Replace(empty, `"1"`, `"2"`, 1) + `,"late":false}`},
	}
	for _, tt := range steps {
		if status, got := s.post(t, tt.path, tt.body); status != tt.status || got != tt.want {
			t.Errorf("%s: got %d %.600s, want %d %.600s", tt.name, status, got, tt.status, tt.want)
		}
	}
	if out := s.stdout(t); !strings.Contains(out, `"data":{"who":"あいう","s":{"n":1,"tag":"t"}}`) || !strings.Contains(out, `"data":{"who":null,"s":null}`) {
		t.Errorf("ログ: %.600s", out)
	}
}

func TestOptionalErrors(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, src, want string }{
		{"取り出さずに使う", "let a: i64? = 1\nlet b: i64 = a", "3:14: i64 が必要ですが、値がないかもしれない i64? です"},
		{"計算", "let a: i64? = 1\nlet b = a + 1", "3:11: i64? を比べられるのは none だけ"},
		{"値と比べる", "let a: i64? = 1\nif a == 1 { }", "3:6: i64? を比べられるのは none だけ"},
		{"型のない none", "let a = none", "2:9: none の型が決まりません"},
		{"いつもある値", "let a = 1\nlet b = a else fail X", "3:11: i64 にはいつも値がある"},
		{"or の型", "let a: i64? = 1\nlet b = a.or(\"\")", "i64 が必要ですが、str です"},
		{"print", "let a: i64? = 1\nprint(a)", "i64? は print できません"},
		{"リスト", "let a: [i64; ..3]? = none", "リストに ? は付けられません"},
		{"項目", "let a: S? = none\nlet b = a.x", "S? に x という項目はありません"},
	}
	for _, tt := range tests {
		src := "api /a () {\n" + tt.src + "\n}\nstruct S { x: i64 }"
		if _, err := compileSource("a.zn", src, false); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
	if _, err := compileSource("a.zn", "table A { a: i64? key }\napi /a () { }", false); err == nil || !strings.Contains(err.Error(), "key に ? は") {
		t.Error(err)
	}
}
