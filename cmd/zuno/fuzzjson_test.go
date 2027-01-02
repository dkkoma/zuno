package main

import (
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// shape は、でたらめに作った型。name は i64 i32 id bool str か、構造体の名前。
type shape struct {
	name   string
	elem   *shape // リスト
	cap    int    // リストの要素の数か、文字列の文字数の上限
	opt    *shape // 値がないことがある
	ranged bool   // i32(min..max)
	min    int64
	max    int64
	fields []shapeField
}

type shapeField struct {
	name string
	typ  *shape
}

func (s *shape) String() string {
	if s.elem != nil {
		return fmt.Sprintf("[%s; ..%d]", s.elem, s.cap)
	}
	switch {
	case s.opt != nil:
		return s.opt.String() + "?"
	case s.ranged:
		return fmt.Sprintf("%s(%d..%d)", s.name, s.min, s.max)
	case s.cap > 0:
		return fmt.Sprintf("str(%d)", s.cap)
	}
	return s.name
}

type shaper struct {
	rng     *rand.Rand
	structs []*shape
	out     strings.Builder
}

func (g *shaper) shape(depth int) *shape {
	s := g.solid(depth)
	if (s.name == "i64" || s.name == "i32") && g.rng.IntN(4) == 0 {
		a, b := int64(int32(g.rng.Uint32())), int64(g.rng.IntN(1000))
		s = &shape{name: s.name, ranged: true, min: min(a, b), max: max(a, b)}
	}
	if s.name == "str" && g.rng.IntN(4) == 0 {
		s = &shape{name: "str", cap: 1 + g.rng.IntN(20)}
	}
	if s.elem == nil && g.rng.IntN(4) == 0 {
		return &shape{opt: s}
	}
	return s
}

func (g *shaper) solid(depth int) *shape {
	k := g.rng.IntN(9)
	switch {
	case k == 0:
		return &shape{name: "id"}
	case k < 2 || depth == 0 && k > 5:
		return &shape{name: "i64"}
	case k == 2:
		return &shape{name: "i32"}
	case k == 3:
		return &shape{name: "bool"}
	case k < 6:
		return &shape{name: "str"}
	case k == 6:
		return &shape{elem: g.shape(depth - 1), cap: 1 + g.rng.IntN(5)}
	case k == 7 && len(g.structs) > 0: // 同じ構造体を、いろいろな場所で使う
		return g.structs[g.rng.IntN(len(g.structs))]
	}
	return g.record(depth)
}

func (g *shaper) record(depth int) *shape {
	s := &shape{}
	for i := range 1 + g.rng.IntN(7) { // 名前の長さを変え、8 バイトごとの比較の境目を試す。頭が同じ名前も混ぜる
		name := strings.Repeat("a", g.rng.IntN(20)) + string(rune('b'+i))
		s.fields = append(s.fields, shapeField{name, g.shape(depth - 1)})
	}
	s.name = fmt.Sprintf("S%d", len(g.structs))
	g.structs = append(g.structs, s)
	fmt.Fprintf(&g.out, "struct %s {", s.name)
	for i, f := range s.fields {
		fmt.Fprintf(&g.out, "%s %s: %s", map[bool]string{true: ","}[i > 0], f.name, f.typ)
	}
	g.out.WriteString(" }\n")
	return s
}

func (g *shaper) space() string {
	if g.rng.IntN(8) > 0 {
		return ""
	}
	return []string{" ", "\n", "\t", "\r\n", "    "}[g.rng.IntN(5)]
}

func (g *shaper) text(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r < 32 || r == '"' || r == '\\' || g.rng.IntN(20) == 0:
			if r == '\n' && g.rng.IntN(2) == 0 {
				b.WriteString(`\n`)
			} else if r >= 0x10000 {
				hi, lo := utf16.EncodeRune(r)
				fmt.Fprintf(&b, `\u%04x\u%04X`, hi, lo)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (g *shaper) str() string {
	var b strings.Builder
	for range g.rng.IntN(4) {
		b.WriteString([]string{"勇者", "abc", "0123456789abcdef", "é", "😀", "\x00", "\n", `"`, `\`, "\x1f", "\x7f", "あいうえおかきくけこ", " ", "/"}[g.rng.IntN(14)])
	}
	return b.String()
}

// junk は、知らない項目の値。
func (g *shaper) junk(depth int) string {
	switch k := g.rng.IntN(8); {
	case k == 0 && depth > 0:
		return "[" + g.junk(depth-1) + "," + g.space() + g.junk(depth-1) + "]"
	case k == 1 && depth > 0:
		return `{"` + "x" + `":` + g.junk(depth-1) + `,"y":` + g.junk(depth-1) + "}"
	case k == 2:
		return g.text(g.str())
	}
	return []string{"null", "true", "false", "0", "-1.5e+10", "1E-2", "123456789012345678901234567890", "[]", "{}", `""`}[g.rng.IntN(10)]
}

// value は、でたらめな値の JSON と、サーバーが返すはずの正規の形を返す。
func (g *shaper) value(t *shape) (in, want string) {
	integer := func(n int64, quoted bool) string {
		s := strconv.FormatInt(n, 10)
		if g.rng.IntN(6) == 0 {
			s += ".0"
		}
		if quoted {
			s = `"` + s + `"`
		}
		return s
	}
	number := func(bits int) int64 {
		if t.ranged {
			return []int64{t.min, t.max, t.min + g.rng.Int64N(t.max-t.min+1)}[g.rng.IntN(3)]
		}
		switch g.rng.IntN(4) {
		case 0:
			return []int64{0, 1, -1, math.MaxInt32, math.MinInt32, 9, 10, 99, 100, 99999999, 100000000}[g.rng.IntN(11)]
		case 1:
			if bits == 64 {
				return []int64{math.MaxInt64, math.MinInt64}[g.rng.IntN(2)]
			}
		}
		return int64(g.rng.Uint64()) >> (64 - bits + g.rng.IntN(bits))
	}
	switch {
	case t.opt != nil:
		if g.rng.IntN(3) == 0 {
			return "null", "null"
		}
		return g.value(t.opt)
	case t.elem != nil:
		n := g.rng.IntN(t.cap + 1)
		in, want = "["+g.space(), "["
		for i := range n {
			a, b := g.value(t.elem)
			if i > 0 {
				in, want = in+","+g.space(), want+","
			}
			in, want = in+a+g.space(), want+b
		}
		return in + "]", want + "]"
	case t.name == "i64":
		n := number(64)
		return integer(n, g.rng.IntN(2) == 0), fmt.Sprintf(`"%d"`, n)
	case t.name == "id": // 桁数の境目をよく通るように、でたらめな長さにする
		n := g.rng.Int64() >> g.rng.IntN(63)
		if g.rng.IntN(8) == 0 {
			n = []int64{0, math.MaxInt64, 999999999999999999, 1000000000000000000, 8999999999999999999, 9000000000000000000}[g.rng.IntN(6)]
		}
		return integer(n, g.rng.IntN(3) > 0), fmt.Sprintf(`"%d"`, n)
	case t.name == "i32":
		n := number(32)
		return integer(n, g.rng.IntN(5) == 0), fmt.Sprint(n)
	case t.name == "bool":
		b := fmt.Sprint(g.rng.IntN(2) == 0)
		return b, b
	case t.name == "str":
		s := g.str()
		if runes := []rune(s); t.cap > 0 && len(runes) > t.cap {
			s = string(runes[:t.cap])
		}
		return g.text(s), canonical(s)
	}
	type pair struct{ key, value string }
	var pairs []pair
	for i, f := range t.fields {
		a, b := g.value(f.typ)
		key := `"` + f.name + `"`
		if g.rng.IntN(10) == 0 {
			key = g.text(f.name)
		}
		if f.typ.opt == nil || b != "null" || g.rng.IntN(2) == 0 { // 値がなければ、項目ごと省略してもよい
			pairs = append(pairs, pair{key, a})
		}
		want += map[bool]string{true: "{", false: ","}[i == 0] + `"` + f.name + `":` + b
	}
	if g.rng.IntN(4) == 0 {
		at := g.rng.IntN(len(pairs) + 1)
		pairs = append(pairs[:at], append([]pair{{[]string{`"zz"`, `"a"`, `""`, `"aaaaaaaaaaaaaaaaaaaaaaaaaaaaa"`}[g.rng.IntN(4)], g.junk(3)}}, pairs[at:]...)...)
	}
	if g.rng.IntN(3) == 0 {
		g.rng.Shuffle(len(pairs), func(i, j int) { pairs[i], pairs[j] = pairs[j], pairs[i] })
	}
	in = "{" + g.space()
	for i, p := range pairs {
		if i > 0 {
			in += "," + g.space()
		}
		in += p.key + g.space() + ":" + g.space() + p.value + g.space()
	}
	return in + "}", want + "}"
}

// canonical は、サーバーが書くのと同じ形の JSON 文字列。
func canonical(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range []byte(s) {
		switch {
		case c == '"' || c == '\\':
			b.WriteString(`\` + string(rune(c)))
		case c == '\n':
			b.WriteString(`\n`)
		case c < 32:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// judge は、JSON を読む処理の、素直に書いた見本。サーバーと同じ答えになるはず。
type judge struct {
	b string
	i int
}

type broken struct{}

func (j *judge) fail() { panic(broken{}) }
func (j *judge) ws() byte {
	for j.i < len(j.b) && strings.IndexByte(" \n\r\t", j.b[j.i]) >= 0 {
		j.i++
	}
	if j.i == len(j.b) {
		return 0
	}
	return j.b[j.i]
}
func (j *judge) eat(c byte) bool {
	if j.ws() != c || j.i == len(j.b) {
		return false
	}
	j.i++
	return true
}
func (j *judge) need(c byte) {
	if !j.eat(c) {
		j.fail()
	}
}
func (j *judge) match(s string) bool {
	if strings.HasPrefix(j.b[j.i:], s) {
		j.i += len(s)
		return true
	}
	return false
}
func (j *judge) digits() string {
	start := j.i
	for j.i < len(j.b) && j.b[j.i] >= '0' && j.b[j.i] <= '9' {
		j.i++
	}
	return j.b[start:j.i]
}
func (j *judge) hex() rune {
	if j.i+4 > len(j.b) {
		j.fail()
	}
	v, err := strconv.ParseUint(j.b[j.i:j.i+4], 16, 16)
	if err != nil || strings.ContainsAny(j.b[j.i:j.i+4], "+-_") {
		j.fail()
	}
	j.i += 4
	return rune(v)
}
func (j *judge) str() string {
	j.need('"')
	var out strings.Builder
	for {
		if j.i == len(j.b) {
			j.fail()
		}
		c := j.b[j.i]
		switch {
		case c == '"':
			j.i++
			return out.String()
		case c < 32:
			j.fail()
		case c == '\\':
			j.i++
			if j.i == len(j.b) {
				j.fail()
			}
			e := j.b[j.i]
			j.i++
			if k := strings.IndexByte(`"\/bfnrt`, e); k >= 0 {
				out.WriteByte("\"\\/\b\f\n\r\t"[k])
				continue
			}
			if e != 'u' {
				j.fail()
			}
			r := j.hex()
			if utf16.IsSurrogate(r) {
				if !j.match(`\u`) {
					j.fail()
				}
				if r = utf16.DecodeRune(r, j.hex()); r == utf8.RuneError {
					j.fail()
				}
			}
			out.WriteRune(r)
		default:
			r, n := utf8.DecodeRuneInString(j.b[j.i:])
			if r == utf8.RuneError && n == 1 {
				j.fail()
			}
			out.WriteString(j.b[j.i : j.i+n])
			j.i += n
		}
	}
}
func (j *judge) integer(bits int) int64 {
	j.ws()
	quoted := j.match(`"`)
	sign := ""
	if j.match("-") {
		sign = "-"
	}
	d := j.digits()
	n, err := strconv.ParseInt(sign+d, 10, bits)
	if err != nil || len(d) > 1 && d[0] == '0' {
		j.fail()
	}
	if j.match(".") && strings.Trim(j.digits()+"x", "0") != "x" {
		j.fail()
	}
	if j.b[j.i-1] == '.' || quoted && !j.match(`"`) || !quoted && (j.match("e") || j.match("E")) {
		j.fail()
	}
	return n
}
func (j *judge) skip(depth int) {
	if depth > 32 {
		j.fail()
	}
	switch c := j.ws(); {
	case c == '"':
		j.str()
	case j.match("true") || j.match("false") || j.match("null"):
	case c == '[':
		j.i++
		if j.eat(']') {
			return
		}
		for j.skip(depth + 1); j.eat(','); j.skip(depth + 1) {
		}
		j.need(']')
	case c == '{':
		j.i++
		if j.eat('}') {
			return
		}
		for more := true; more; more = j.eat(',') {
			j.str()
			j.need(':')
			j.skip(depth + 1)
		}
		j.need('}')
	default:
		j.match("-")
		if !j.match("0") && j.digits() == "" || j.match(".") && j.digits() == "" {
			j.fail()
		}
		if j.match("e") || j.match("E") {
			if !j.match("+") {
				j.match("-")
			}
			if j.digits() == "" {
				j.fail()
			}
		}
	}
}
func (j *judge) read(t *shape) string {
	integer := func(bits int) int64 {
		n := j.integer(bits)
		if t.ranged && (n < t.min || n > t.max) {
			j.fail()
		}
		return n
	}
	switch {
	case t.opt != nil:
		if j.ws(); j.match("null") {
			return "null"
		}
		return j.read(t.opt)
	case t.elem != nil:
		j.need('[')
		out, n := "[", 0
		if j.eat(']') {
			return "[]"
		}
		for more := true; more; more = j.eat(',') {
			if n++; n > t.cap {
				j.fail()
			}
			if n > 1 {
				out += ","
			}
			out += j.read(t.elem)
		}
		j.need(']')
		return out + "]"
	case t.name == "i64":
		return fmt.Sprintf(`"%d"`, integer(64))
	case t.name == "id":
		n := integer(64)
		if n < 0 {
			j.fail()
		}
		return fmt.Sprintf(`"%d"`, n)
	case t.name == "i32":
		return fmt.Sprint(integer(32))
	case t.name == "bool":
		j.ws()
		if j.match("true") {
			return "true"
		}
		if !j.match("false") {
			j.fail()
		}
		return "false"
	case t.name == "str":
		s := j.str()
		if t.cap > 0 && utf8.RuneCountInString(s) > t.cap {
			j.fail()
		}
		return canonical(s)
	}
	got := map[string]string{}
	j.need('{')
	if !j.eat('}') {
		for more := true; more; more = j.eat(',') {
			key := j.str()
			j.need(':')
			known := false
			for _, f := range t.fields {
				if f.name == key {
					if _, twice := got[key]; twice {
						j.fail()
					}
					known = true
					got[key] = j.read(f.typ)
				}
			}
			if !known {
				j.skip(0)
			}
		}
		j.need('}')
	}
	out := "{"
	for i, f := range t.fields {
		v, ok := got[f.name]
		if !ok {
			if f.typ.opt == nil {
				j.fail()
			}
			v = "null"
		}
		if i > 0 {
			out += ","
		}
		out += `"` + f.name + `":` + v
	}
	return out + "}"
}

func judgeJSON(t *shape, body string) (out string, ok bool) {
	j := &judge{b: body}
	defer func() {
		if e := recover(); e != nil {
			if _, is := e.(broken); !is {
				panic(e)
			}
			out, ok = "", false
		}
	}()
	out = j.read(t)
	j.ws()
	return out, j.i == len(body)
}

func (g *shaper) mutate(in string) string {
	b := []byte(in)
	for range 1 + g.rng.IntN(2) {
		at := g.rng.IntN(len(b) + 1)
		c := `"{}[]:,\ 0123456789.-eEtfnu` + "\x00\x80\xff\xe3"
		x := c[g.rng.IntN(len(c))]
		switch g.rng.IntN(5) {
		case 0:
			b = b[:at]
		case 1:
			b = append(b[:at], append([]byte{x}, b[at:]...)...)
		case 2:
			if at < len(b) {
				b = append(b[:at], b[at+1:]...)
			}
		case 3:
			if at < len(b) {
				b[at] = x
			}
		case 4: // 一部を繰り返す
			end := min(len(b), at+1+g.rng.IntN(12))
			b = append(b[:end], append([]byte{}, b[at:]...)...)
		}
		if len(b) == 0 {
			return " "
		}
	}
	return string(b)
}

// TestRandomJSON は、でたらめな型の API に、でたらめな JSON と、それを少し壊したものを送る。
// 受け付けるかどうかと返事が、素直に書いた見本と同じになることを確かめる。
func TestRandomJSON(t *testing.T) {
	t.Parallel()
	needDocker(t)
	seed := rand.Uint64()
	if text := os.Getenv("SEED"); text != "" {
		fmt.Sscan(text, &seed)
	}
	g := &shaper{rng: rand.New(rand.NewPCG(seed, 1))}
	var types []*shape
	for range 16 {
		types = append(types, g.record(3))
	}
	for i, s := range types {
		fmt.Fprintf(&g.out, "api /e%d (v: %s) -> { v: %s } { return { v } }\n", i, s, s)
	}
	s := startServer(t, g.out.String())
	good, bad := 0, 0
	for i := range 6000 {
		k := g.rng.IntN(len(types))
		typ := &shape{fields: []shapeField{{"v", types[k]}}}
		in, want := g.value(typ)
		ok := true
		if i%2 == 1 {
			in = g.mutate(in)
			want, ok = judgeJSON(typ, in)
		} else if got, fine := judgeJSON(typ, in); !fine || got != want {
			t.Fatalf("種 %d: 見本が間違っています: %q\n%q\n%q", seed, in, got, want)
		}
		if len(in) > 60000 {
			continue
		}
		status, got := 200, want
		if ok {
			good++
		} else {
			bad++
			status, got = 400, `{"error":"BadRequest"}`
		}
		resp, err := http.Post(fmt.Sprintf("http://%s/e%d", s.addr, k), "application/json", strings.NewReader(in))
		if err != nil {
			t.Fatalf("種 %d: %v\n%q", seed, err, in)
		}
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != status || string(out) != got {
			t.Fatalf("種 %d、型 %s\n%.1500s\n%q\ngot %d %q\nwant %d %q", seed, types[k], g.out.String(), in, resp.StatusCode, out, status, got)
		}
	}
	t.Logf("種 %d: 正しい %d 件、不正な %d 件", seed, good, bad)
}
