package main

import (
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

// scribe は、でたらめなプログラムを作りながら、同じ計算を Go でも行う。
// あふれや 0 での割り算が起きる式は捨てるので、答えは必ず 1 つに決まる。
type scribe struct {
	rng   *rand.Rand
	out   strings.Builder
	vars  []variable // 構造体の項目やリストの要素も、1 つずつ変数として数える
	boxes []string   // 構造体の変数
	flat  int        // 1 以上なら、式の中で関数を呼ばない
	deep  int
	name  int
}

func (s *scribe) value(name string) int64 {
	for _, v := range s.vars {
		if v.name == name {
			return v.value
		}
	}
	panic(name)
}

type variable struct {
	name  string
	value int64
	mut   bool
}

func (s *scribe) line(format string, args ...any) {
	s.out.WriteString(strings.Repeat(" ", s.deep) + fmt.Sprintf(format, args...) + "\n")
}

func (s *scribe) number() int64 {
	switch s.rng.IntN(6) {
	case 0:
		return []int64{0, 1, -1, 2, 7, 8, 100, 255, 256, math.MaxInt32, math.MinInt32, math.MaxInt32 + 1, math.MaxInt64, math.MinInt64 + 1}[s.rng.IntN(14)]
	case 1:
		return int64(s.rng.Uint64()) >> s.rng.IntN(63)
	}
	return s.rng.Int64N(200) - 50
}

// expr は、式と、その答えを返す。
func (s *scribe) expr(depth int) (string, int64) {
	if depth == 0 || s.rng.IntN(5) == 0 {
		if len(s.vars) > 0 && s.rng.IntN(3) > 0 {
			v := s.vars[s.rng.IntN(len(s.vars))]
			return v.name, v.value
		}
		n := s.number()
		return fmt.Sprintf("(%d)", n), n
	}
	for {
		a, x := s.expr(depth - 1)
		b, y := s.expr(depth - 1)
		hi, lo := bits.Mul64(uint64(x), uint64(y))
		if x < 0 {
			hi -= uint64(y)
		}
		if y < 0 {
			hi -= uint64(x)
		}
		ops := 18
		if s.flat > 0 {
			ops = 10
		}
		switch op := s.rng.IntN(ops); {
		case op == 0 && (x+y > x) == (y > 0):
			return "(" + a + " + " + b + ")", x + y
		case op == 1 && (x-y < x) == (y > 0):
			return "(" + a + " - " + b + ")", x - y
		case op == 2 && hi == uint64(int64(lo)>>63):
			return "(" + a + " * " + b + ")", x * y
		case op == 3 && y != 0 && !(x == math.MinInt64 && y == -1):
			return "(" + a + " / " + b + ")", x / y
		case op == 4 && y != 0 && !(x == math.MinInt64 && y == -1):
			return "(" + a + " % " + b + ")", x % y
		case op == 5:
			return "(" + a + " & " + b + ")", x & y
		case op == 6:
			return "(" + a + " | " + b + ")", x | y
		case op == 7:
			return "(" + a + " ^ " + b + ")", x ^ y
		case op == 8 && y >= 0 && y < 64:
			return "(" + a + " << " + b + ")", x << y
		case op == 9 && y >= 0 && y < 64:
			return "(" + a + " >> " + b + ")", x >> y
		case op == 10:
			c, z := s.expr(0)
			name := []string{"mix", "pick", "deep"}[s.rng.IntN(3)]
			v := x ^ y&z
			if name == "pick" {
				if v = y; x < z {
					v = z
				}
			} else if name == "deep" && x^y&z > 10 {
				v = z
			}
			return fmt.Sprintf("%s(%s, %s, %s)", name, a, b, c), v
		case op == 11:
			return fmt.Sprintf("item([%s, %s, %s], %d)", a, b, a, s.rng.IntN(2)*2), x
		case op == 13 || op == 14: // 引数の多い、埋め込まれない呼び出し
			// 引数を呼び出しのない式にすると、途中の値を全部レジスタに置けて、割り当ての誤りが出やすい。
			v := [5]int64{x, y}
			text := [5]string{a, b}
			if op == 14 {
				s.flat++
			}
			for i := s.rng.IntN(3); i < 5; i++ {
				text[i], v[i] = s.expr(s.rng.IntN(4))
			}
			if op == 14 {
				s.flat--
			}
			n := s.rng.IntN(4)
			at := func(i int) int64 { return v[(i+n)%5] }
			return fmt.Sprintf("far(%s, %d)", strings.Join(text[:], ", "), n), at(0) ^ at(1)&at(2) ^ (at(3) | at(4))
		case op == 15 && len(s.boxes) > 0:
			b0 := s.boxes[s.rng.IntN(len(s.boxes))]
			return fmt.Sprintf("open(%s, %s, %s)", b, b0, a), y ^ s.value(b0+".a") ^ s.value(b0+".c")&x
		case op == 16 || op == 17: // 値がないかもしれないもの。なければ b
			c, z := s.expr(1)
			if x < z {
				return fmt.Sprintf("maybe(%s, %s).or(%s)", a, c, b), y
			}
			return fmt.Sprintf("maybe(%s, %s).or(%s)", a, c, b), x
		case op == 12 && x != math.MinInt64:
			return "(-" + a + ")", -x
		}
	}
}

func (s *scribe) cond() (string, bool) {
	a, x := s.expr(2)
	b, y := s.expr(2)
	op := s.rng.IntN(6)
	text := "(" + a + " " + []string{"==", "!=", "<", "<=", ">", ">="}[op] + " " + b + ")"
	value := []bool{x == y, x != y, x < y, x <= y, x > y, x >= y}[op]
	switch s.rng.IntN(6) {
	case 0:
		right, v := s.cond()
		return "(" + text + " && " + right + ")", value && v
	case 1:
		right, v := s.cond()
		return "(" + text + " || " + right + ")", value || v
	case 2:
		return "!" + text, !value
	}
	return text, value
}

// stmts は、文を n 個作る。run が false なら、実行されない側なので、変数の値は変えない。
func (s *scribe) stmts(n int, run bool) {
	count, boxes := len(s.vars), len(s.boxes)
	s.deep++
	for range n {
		switch k := s.rng.IntN(15); {
		case k < 4:
			s.name++
			text, v := s.expr(3)
			mut := s.rng.IntN(3) > 0
			name := fmt.Sprintf("v%d", s.name)
			s.line("let %s%s = %s", map[bool]string{true: "mut "}[mut], name, text)
			s.vars = append(s.vars, variable{name, v, mut})
		case k < 7:
			for range 8 {
				if len(s.vars) == 0 {
					break
				}
				i := s.rng.IntN(len(s.vars))
				if s.vars[i].mut {
					text, v := s.expr(3)
					s.line("%s = %s", s.vars[i].name, text)
					s.vars[i].value = v
					break
				}
			}
		case k == 10: // 構造体。i32 の項目は、i64 に広げて読むだけにする
			s.name++
			name := fmt.Sprintf("b%d", s.name)
			if len(s.boxes) > 0 && s.rng.IntN(3) == 0 { // 複製。片方を変えても、もう片方は変わらない
				from := s.boxes[s.rng.IntN(len(s.boxes))]
				s.line("let mut %s = %s", name, from)
				for _, f := range []string{"%s.a", "wide(%s.b)", "%s.c", "(%s.d.or(-7))"} {
					s.vars = append(s.vars, variable{fmt.Sprintf(f, name), s.value(fmt.Sprintf(f, from)), f[0] == '%'})
				}
			} else {
				a, x := s.expr(2)
				c, z := s.expr(2)
				y := int64(int32(s.number()))
				d, w := "none", int64(-7)
				if s.rng.IntN(2) == 0 {
					d, w = s.expr(1)
				}
				s.line("let mut %s: Box = { a: %s, b: %d, c: %s, d: %s }", name, a, y, c, d)
				s.vars = append(s.vars, variable{"(" + name + ".d.or(-7))", w, false})
				s.vars = append(s.vars, variable{name + ".a", x, true}, variable{"wide(" + name + ".b)", y, false}, variable{name + ".c", z, true})
			}
			s.boxes = append(s.boxes, name)
		case k == 12: // 値がないかもしれない変数
			s.name++
			name := fmt.Sprintf("o%d", s.name)
			a, x := s.expr(2)
			b, y := s.expr(2)
			s.line("let mut %s: i64? = %s", name, a)
			s.line("if %s == none { print(0 - 1) }", name) // ここには来ない
			s.line("if %s < 50 { %s = none } else if %s == 50 { %s = maybe(3, 2) }", b, name, b, name)
			other := x ^ 1 // 値があれば使われない
			if y < 50 {
				x = s.number()
				other = x
			} else if y == 50 {
				x, other = 3, 4
			}
			s.vars = append(s.vars, variable{fmt.Sprintf("%s.or(%d)", name, other), x, false})
		case k == 11: // リスト
			s.name++
			name := fmt.Sprintf("l%d", s.name)
			a, x := s.expr(2)
			b, y := s.expr(2)
			s.line("let mut %s: [i64; ..4] = [%s, %s]", name, a, b)
			s.vars = append(s.vars, variable{name + "[0]", x, true}, variable{name + "[1]", y, true})
		case k == 7 && s.deep < 5:
			text, v := s.cond()
			s.line("if %s {", text)
			kept := append([]variable{}, s.vars...)
			s.stmts(2, run && v)
			then := append([]variable{}, s.vars...)
			s.vars = append([]variable{}, kept...)
			s.line("} else {")
			s.stmts(2, run && !v)
			if v {
				s.vars = then
			}
			s.line("}")
		case k == 8 && s.deep < 4:
			// 合計を求めるループ。中の計算は、毎回同じ結果になる。
			s.name++
			sum, i := fmt.Sprintf("v%d", s.name), fmt.Sprintf("i%d", s.name)
			text, v := s.expr(2)
			v &= 0xffffff
			n := s.rng.Int64N(6)
			s.line("let mut %s = 0", sum)
			s.line("for %s in 1..%d {", i, n+3)
			s.line("  if %s == 2 { continue }", i)
			s.line("  if %s > %d { break }", i, n)
			s.line("  %s = %s + (%s & 16777215) * %s", sum, sum, text, i)
			s.line("}")
			total := n * (n + 1) / 2 * v
			if n >= 2 {
				total -= 2 * v
			}
			s.vars = append(s.vars, variable{sum, total, true})
		case k == 9 && s.deep < 4: // リストを回す
			s.name++
			sum := fmt.Sprintf("v%d", s.name)
			a, x := s.expr(2)
			b, y := s.expr(2)
			text, v := s.expr(2)
			s.line("let %ss: [i64; ..3] = [%s, %s, %s]", sum, a, b, a)
			s.line("let mut %s = 0", sum)
			s.line("for %sx in %ss { %s = %s ^ (%sx & %s) }", sum, sum, sum, sum, sum, text)
			s.vars = append(s.vars, variable{sum, x&v ^ y&v ^ x&v, true})
		default:
			text, v := s.expr(3)
			if run {
				s.out.WriteString(strings.Repeat(" ", s.deep) + "print(" + text + ") //=" + fmt.Sprint(v) + "\n")
			}
		}
	}
	s.deep--
	s.vars, s.boxes = s.vars[:count], s.boxes[:boxes]
}

// TestRandomPrograms は、コンパイラの最適化が計算の結果を変えないことを確かめる。
func TestRandomPrograms(t *testing.T) {
	t.Parallel()
	needDocker(t)
	seed := rand.Uint64()
	if text := os.Getenv("SEED"); text != "" { // 見つかった誤りを、もう一度起こす
		fmt.Sscan(text, &seed)
	}
	dir := t.TempDir()
	programs := map[string]string{}
	wants := map[string]string{}
	for i := range 60 {
		s := &scribe{rng: rand.New(rand.NewPCG(seed, uint64(i)))}
		s.line("fn mix(a: i64, b: i64, c: i64) -> i64 { return a ^ (b & c) }")
		s.line("fn pick(a: i64, b: i64, c: i64) -> i64 {\n if a < c { return c }\n return b\n}")
		s.line("fn deep(a: i64, b: i64, c: i64) -> i64 {\n let x = mix(a, b, c)\n if x > 10 { return pick(b, c, c) }\n return x\n}")
		s.line("fn item(list: [i64; ..3], i: i64) -> i64 { return list[i] }")
		// 大きくして、埋め込まれないようにする。中身は決して実行されない。
		const big = "\n if a == 1234567890123 && b == -987654321 && c == 5 {\n  print(a * b + c * 3 - a / 7 + b * 9 + (a ^ b) + (c & a) + (b | c) + a * 5 + b * 6 + c * 7 + a * 8)\n }"
		for i, name := range []string{"far", "far2", "far1", "far0"} { // 引数を 1 つずつずらしながら呼んでいく
			next := "0"
			if i < 3 {
				next = []string{"far2", "far1", "far0"}[i] + "(b, c, d, e, a, n - 1)"
			}
			s.line("%s", "fn "+name+"(a: i64, b: i64, c: i64, d: i64, e: i64, n: i64) -> i64 {"+big+"\n if n > 0 { return "+next+" }\n return a ^ (b & c) ^ (d | e)\n}")
		}
		s.line("fn maybe(a: i64, c: i64) -> i64? {\n if a < c { return none }\n return a\n}")
		s.line("fn wide(x: i64) -> i64 { return x }")
		s.line("struct Box { a: i64, b: i32, c: i64, d: i64? }")
		s.line("fn open(x: i64, box: Box, y: i64) -> i64 {\n let a = x\n let b = y\n let c = box.a" + big + "\n if box.b == 2000000000 && x > 5 { return far(5, box.c, y, 1, 2, 3) }\n return x ^ box.a ^ (box.c & y)\n}")
		for f := range 12 { // 変数の数を変え、レジスタに入りきらない場合も試す
			s.line("fn f%d() {", f)
			s.stmts(6+f*2, true)
			s.line("}")
		}
		s.line("fn main() {")
		for f := range 12 {
			s.line("f%d()", f)
		}
		s.line("}")
		src := s.out.String()
		for _, line := range strings.Split(src, "\n") {
			if _, v, ok := strings.Cut(line, "//="); ok {
				wants[fmt.Sprint(i)] += v + "\n"
			}
		}
		prog, err := compileSource("random.zn", src, false)
		if err != nil {
			t.Fatalf("種 %d の %d 番: %v\n%s", seed, i, err, src)
		}
		programs[filepath.Join(dir, fmt.Sprint(i))] = prog.asm
		os.WriteFile(filepath.Join(dir, fmt.Sprint(i, ".zn")), []byte(src), 0o644)
	}
	if err := toolchain.LinkAll(programs); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("docker", "run", "--rm", "--network=none", "-v", dir+":/p", "zuno-tools:1", "sh", "-c",
		"cd /p; for i in $(seq 0 59); do ./$i > $i.out 2> $i.err; done; true").CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	total := 0
	for i := range 60 {
		name := fmt.Sprint(i)
		got := string(must(os.ReadFile(filepath.Join(dir, name+".out"))))
		total += strings.Count(wants[name], "\n")
		if got == wants[name] {
			continue
		}
		a, b := strings.Split(got, "\n"), strings.Split(wants[name], "\n")
		n := 0
		for n < len(a) && n < len(b) && a[n] == b[n] {
			n++
		}
		src := string(must(os.ReadFile(filepath.Join(dir, name+".zn"))))
		at := 0
		for _, line := range strings.Split(src, "\n") {
			if strings.Contains(line, "//=") {
				if at == n {
					t.Errorf("種 %d の %d 番、%d 個目が違います: got %q\n%s\n%s", seed, i, n, a[min(n, len(a)-1)], line, must(os.ReadFile(filepath.Join(dir, name+".err"))))
				}
				at++
			}
		}
	}
	t.Logf("種 %d、%d 個の計算", seed, total)
}
