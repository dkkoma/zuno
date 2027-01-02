package main

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func TestIDErrors(t *testing.T) {
	t.Parallel()
	const head = "table A { id: id key, n: i32 }\nmaster M { id: i32 key }\napi /a (p: id, n: i64, q: id?) auth me {\n"
	tests := []struct{ name, src, want string }{
		{"足す", "let x = p + 1", "id に + は使えません"},
		{"引く", "let x = p - me", "id に - は使えません"},
		{"大小", "if p < me { }", "id に < は使えません"},
		{"符号", "let x = -p", "i64 が必要ですが、id です"},
		{"数にする", "let x: i64 = p", "i64 が必要ですが、id です"},
		{"数を ID にする", "let x: id = n", "id が必要ですが、i64 です"},
		{"計算した数を ID にする", "A.insert({ id: n + 1, n: 1 })", "id が必要ですが、i64 です"},
		{"数と比べる", "if p == n { }", "id が必要ですが、i64 です"},
		{"負の数", "let x: id = -1", "id は 0 以上です"},
		{"文字にする", "let x: str = p", "str が必要ですが、id です"},
		{"文字を ID にする", `let x: id = "1"`, "id が必要ですが、str です"},
		{"長さ", "let x = p.len", "len という項目はありません"},
		{"添字", "let x = p[0]", "[ ] は使えません"},
		{"ないかもしれない", "let x: id = q", "値がないかもしれない"},
		{"master を引く", "let x = M.get(p) else fail No", "id です"},
		{"回数", "for i in 0..p { }", "id です"},
	}
	for _, tt := range tests {
		if _, err := compileSource("a.zn", head+tt.src+"\n}", false); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v\n  期待は %s", tt.name, err, tt.want)
		}
	}
	for _, src := range []string{"master B { id: id key }\napi /a () { }", "table B { a: id key, b: id }\napi /a (a: id) { B.add({ a, b: 1 }) }"} {
		if _, err := compileSource("a.zn", src, false); err == nil {
			t.Errorf("エラーになりません: %s", src)
		}
	}
}

// 桁数の境目の ID が、どの読み方と書き方でも、同じ値のまま通ることを確かめる。
func TestID(t *testing.T) {
	t.Parallel()
	const src = `
const NPC = 42
table Thing { owner: id key
  id: id key
  mate: id?
  n: i32 }
table Name { code: id key
  who: id unique }
event Saw { a: id, list: [id; ..30], none: id? }

api /echo (a: id, b: id?) -> { a: id, b: id?, same: bool } {
  log Saw { a, list: [a, 0, NPC], none: b }
  return { a, b, same: a == b.or(NPC) }
}
api /tail (a: id) -> { a: id } { return { a } }
api /put (owner: id, ids: [id; ..30]) {
  for id in ids { Thing.insert({ owner, id, mate: id, n: 1 }) }
  Thing.insert({ owner, id: NPC, mate: none, n: 7 })
}
// 行をそのまま返すもの、計算にも使うもの、一部の項目だけを使うもの。
api /rows (owner: id) -> { rows: [Thing; ..40] } {
  let rows: [Thing; ..40] = Thing.list(owner)
  return { rows }
}
api /rows/built (owner: id) -> { rows: [Thing; ..40] } {
  let rows: [Thing; ..40] = Thing.list(owner)
  for r in rows { require r.owner == owner else fail Broken }
  return { rows }
}
api /some (owner: id, ids: [id; ..30]) -> { ids: [id; ..30], mates: [id?; ..30] } {
  let rows = Thing.get_all(owner, ids)
  let mut out: [id; ..30] = []
  let mut mates: [id?; ..30] = []
  for r in rows {
    out.push(r.id)
    mates.push(r.mate)
  }
  return { ids: out, mates }
}
api /after (owner: id, from: id?) -> { rows: [Thing; ..2] } {
  let rows: [Thing; ..2] = Thing.first_after(owner, from.or(0))
  return { rows }
}
api /swap (owner: id, id: id, to: id?) -> { thing: Thing } {
  let mut thing = Thing.lock(owner, id) else fail None
  let again = Thing.lock(owner, id) else fail None
  thing.mate = to
  require again.n == thing.n else fail Broken
  return { thing }
}
api /name (code: id, who: id) { Name.insert({ code, who }) else fail Taken }
api /who (who: id) -> { code: id } {
  let found = Name.get_by_who(who) else fail None
  return { code: found.code }
}
api /token (id: id) -> { token: str } { return { token: issue_token(id, 1h) } }
api /me () -> { me: id } auth me idempotent {
  log Saw { a: me, list: [], none: none }
  return { me }
}
`
	db := newDatabase(t, src)
	s := startBinary(t, build(t, src), db.env("MYSQL_CONNECTIONS=2")...)
	check := func(path, body, want string) {
		t.Helper()
		if _, got := s.post(t, path, body); got != want {
			t.Errorf("%s %s\n  %.700s\n  期待は %.700s", path, body, got, want)
		}
	}
	ids := []string{"0", "1", "9", "10"}
	for n := 3; n <= 19; n++ {
		ids = append(ids, "1"+strings.Repeat("0", n-1))
		if n < 19 {
			ids = append(ids, strings.Repeat("9", n))
		}
	}
	ids = append(ids, "8999999999999999999", "9000000000000000000", "9223372036854775806", "9223372036854775807")

	for _, id := range ids {
		check("/echo", `{"a":"`+id+`"}`, `{"a":"`+id+`","b":null,"same":false}`)
		check("/echo", `{"a":"`+id+`","b":"`+id+`"}`, `{"a":"`+id+`","b":"`+id+`","same":true}`)
		check("/echo", `{"b": "42", "a": `+id+`.0 }`, `{"a":"`+id+`","b":"42","same":false}`)
		check("/tail", `{"a":"`+id+`"}`, `{"a":"`+id+`"}`)
		// トークンの中では数で持つ。数に直し、また文字に戻しても同じ。
		_, token := s.post(t, "/token", `{"id":"`+id+`"}`)
		token = strings.Split(token, `"`)[3]
		out, _ := s.raw(t, fmt.Sprintf("POST /me HTTP/1.1\r\nAuthorization: Bearer %s\r\nIdempotency-Key: k\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}", token))
		if !strings.HasSuffix(out, `{"me":"`+id+`"}`) {
			logs, _ := exec.Command("docker", "logs", s.container).CombinedOutput()
			t.Fatalf("トークン %s: %s\n%s", id, out, logs)
		}
	}
	check("/echo", `{"a":"42"}`, `{"a":"42","b":null,"same":true}`)
	for _, bad := range []string{`"-1"`, `-1`, `"01"`, `"00"`, `""`, `"1x"`, `"x1"`, `"12345678x"`, `"1234567890123456x"`, `"9223372036854775808"`, `"9999999999999999999"`,
		`"10000000000000000000"`, `"100000000000000000000000000000"`, `"1`, `null`, `true`, `1.5`, `"1.5"`, `" 1"`, `"1 "`, `"+1"`, `"１"`, `[1]`, "\"1\x00\""} {
		check("/tail", `{"a":`+bad+`}`, `{"error":"BadRequest"}`)
	}
	lines := strings.Split(strings.TrimSpace(s.stdout(t)), "\n")
	for i, id := range ids { // /echo が 3 行、/me が 1 行
		for k, want := range []string{`"data":{"a":"` + id + `","list":["` + id + `","0","42"],"none":null}}`, `"none":"` + id + `"}}`, `"none":"42"}}`, `"player":"` + id + `","data":{"a":"` + id + `","list":[],"none":null}}`} {
			if at := i*4 + k; at >= len(lines) || !strings.HasSuffix(lines[at], want) {
				t.Fatalf("ログの %d 行目が %s で終わりません: %s", at, want, lines[min(at, len(lines)-1)])
			}
		}
	}

	quoted := `"` + strings.Join(ids[:30], `","`) + `"`
	for _, owner := range []string{"7", "4273027244068657995", "9223372036854775807"} {
		check("/put", `{"owner":"`+owner+`","ids":[`+quoted+`]}`, `{}`)
		var rows, mates []string
		for _, id := range ids[:30] {
			rows = append(rows, fmt.Sprintf(`{"owner":"%s","id":"%s","mate":"%s","n":1}`, owner, id, id))
			mates = append(mates, `"`+id+`"`)
			if id == "10" {
				rows = append(rows, fmt.Sprintf(`{"owner":"%s","id":"42","mate":null,"n":7}`, owner))
			}
		}
		all := `{"rows":[` + strings.Join(rows, ",") + `]}`
		check("/rows", `{"owner":"`+owner+`"}`, all)
		check("/rows/built", `{"owner":"`+owner+`"}`, all)
		check("/some", `{"owner":"`+owner+`","ids":[`+quoted+`]}`, `{"ids":[`+quoted+`],"mates":[`+strings.Join(mates, ",")+`]}`)
		check("/some", `{"owner":"`+owner+`","ids":["42"]}`, `{"ids":["42"],"mates":[null]}`)
		check("/after", `{"owner":"`+owner+`"}`, `{"rows":[`+rows[1]+`,`+rows[2]+`]}`)
		check("/after", `{"owner":"`+owner+`","from":"10"}`, `{"rows":[`+rows[4]+`,`+rows[5]+`]}`)
		check("/swap", `{"owner":"`+owner+`","id":"42","to":"`+owner+`"}`, `{"thing":{"owner":"`+owner+`","id":"42","mate":"`+owner+`","n":7}}`)
		check("/swap", `{"owner":"`+owner+`","id":"9"}`, `{"thing":{"owner":"`+owner+`","id":"9","mate":null,"n":1}}`)
	}
	if got := strings.Fields(db.sql(t, "SELECT SUM(mate IS NULL), SUM(id = 42 AND mate = owner), SUM(mate = id), COUNT(*) FROM Thing")); strings.Join(got[len(got)-4:], " ") != "3 3 87 93" {
		t.Errorf("DB の中身: %v", got)
	}

	check("/name", `{"code":"1","who":"9223372036854775807"}`, `{}`)
	check("/name", `{"code":"2","who":"9223372036854775807"}`, `{"error":"Taken"}`)
	check("/who", `{"who":"9223372036854775807"}`, `{"code":"1"}`)
	check("/who", `{"who":"1"}`, `{"error":"None"}`)

	// ほかの道具が負の数を書いていたら、正しい ID のふりをさせない。
	db.sql(t, "INSERT INTO Thing VALUES (8, -5, NULL, 0)")
	check("/rows", `{"owner":"8"}`, `{"error":"Internal"}`)
	check("/rows/built", `{"owner":"8"}`, `{"error":"Internal"}`)
}
