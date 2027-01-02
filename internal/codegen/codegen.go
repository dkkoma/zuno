// Package codegen は、検査済みの構文木をアセンブリに変換する。
//
// CPU と OS に依存する部分は、このパッケージと internal/runtime に閉じ込める。
//
// 約束事:
//   - 式の結果は rax に入れる。str だけは rax (場所) と rdx (長さ) の 2 つ。
//   - 引数は argRegs で渡す。入りきらない関数では、全部をスタックに積む。
//   - よく使う変数は rbx, r12 から r15 に置く。残りはスタックに置く。
//   - rax, rcx, rdx は、一時的な計算に自由に使う。
package codegen

import (
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"strings"

	"zuno/internal/syntax"
)

type gen struct {
	data   strings.Builder
	funcs  []compiled
	labels int
	reads  map[string]*regs  // 関数の名前 -> 引数を受け取るレジスタ
	strs   map[string]string // 文字列 -> データの名前
	shapes map[string]string // 構造体やリストの型 -> 形の説明の名前

	// 関数ごとに作り直すもの
	fnSys     bool
	locs      map[*syntax.Local][]string // 変数の置き場所
	traps     []trap
	trapLabel map[string]string
	ret       string
	line      int
	loops     []loop
	temps     map[syntax.Expr]*syntax.Local // 作りかけの構造体やリストを指す変数
	locals    []*syntax.Local
	inlined   bool // 埋め込んだ関数の中か
	code      []*ins
	epilogue  func()
	decide    *branch // 埋め込んだ関数の return で、値を作らずに直接飛ぶ先
}

// compiled は、アセンブリにし終えた関数。
type compiled struct {
	name string
	code []*ins
}

// trap は、実行時エラーのときに飛ぶ先。
type trap struct{ label, msg string }

type loop struct{ start, end string }

// branch は、条件が when なら label へ飛ぶこと。
type branch struct {
	label string
	when  bool
}

// LinuxAMD64 は、検査済みの構文木から Linux x86-64 用のアセンブリを作る。
func LinuxAMD64(file *syntax.File) (string, error) {
	g := &gen{strs: map[string]string{}, shapes: map[string]string{}}
	l := &lowerer{state: map[*syntax.Func]int{}, size: map[*syntax.Func]int{}}
	g.reads = map[string]*regs{}
	for _, fn := range file.Funcs {
		l.lower(fn)
		words := 0
		for _, p := range fn.ParamLocals {
			words += p.Type.Words()
		}
		var list regs
		if words <= len(argRegs) {
			list = set(argRegs[:words]...)
		}
		g.reads["zn_"+fn.Name] = &list
	}
	for _, fn := range file.Funcs {
		g.fn(fn)
	}
	if err := g.enoughStack(file.Funcs); err != nil {
		return "", err
	}
	var bss strings.Builder
	for _, v := range file.Globals {
		fmt.Fprintf(&bss, "g_%s: .zero %d\n", v.Name, v.Type.Words()*8)
	}
	waits := waiting(g.funcs)
	var text strings.Builder
	if len(file.APIs) == 0 {
		text.WriteString(noTry)
	} else if waits["zn_rt_call"] {
		text.WriteString(strings.Replace(try, "RETURN_FROM_TRY", jumpBack, 1))
	} else {
		text.WriteString(strings.Replace(try, "RETURN_FROM_TRY", "  ret", 1))
	}
	for _, f := range g.funcs {
		fmt.Fprintf(&text, "\n%s:\n", f.name)
		for _, x := range f.code {
			if x.op == "ret" && waits[f.name] {
				text.WriteString(jumpBack + "\n")
			} else {
				text.WriteString(x.String() + "\n")
			}
		}
	}
	return startup + text.String() +
		"\n.section .rodata\n" + g.data.String() +
		".zero 32\n" + // 短い文字列を写すとき、24 バイトまとめて読むことがある (rt_raw_text)
		"\n.section .bss\n.balign 8\n" + bss.String() +
		"\n.section .note.GNU-stack,\"\",@progbits\n", nil // スタック上のコード実行を禁止する
}

// appStack は、アプリの関数が使ってよいスタックの大きさ。1 つのリクエストの作業場所は
// 256 KiB (worker.zn の RT_W_STACK_SIZE) で、そのうち 64 KiB をランタイムのために残す。
const appStack = 190 << 10

// enoughStack は、アプリの関数を一番深く呼んでも、スタックが足りることを確かめる。
// 再帰がないので、関数の並びは必ず終わり、実行時に深さを調べなくてよい。
func (g *gen) enoughStack(funcs []*syntax.Func) error {
	code := map[string][]*ins{}
	for _, f := range g.funcs {
		code[f.name] = f.code
	}
	app := map[string]bool{}
	for _, fn := range funcs {
		app["zn_"+fn.Name] = !fn.Sys
	}
	known := map[string]int{}
	var need func(name string) int
	need = func(name string) int {
		if n, ok := known[name]; ok {
			return n
		}
		own, deepest := 8, 0 // 8 は、戻り先の分
		for _, x := range code[name] {
			switch {
			case x.op == "push":
				own += 8
			case x.op == "sub" && x.args[0] == "rsp":
				n, _ := strconv.Atoi(x.args[1])
				own += n
			case (x.op == "call" || x.op == "jmp") && app[x.args[0]]:
				deepest = max(deepest, need(x.args[0]))
			}
		}
		known[name] = own + deepest
		return own + deepest
	}
	for _, fn := range funcs {
		if n := need("zn_" + fn.Name); !fn.Sys && n > appStack {
			return syntax.Errorf(fn.Pos, "関数の呼び出しが深すぎます。変数などの置き場所が %d KiB 必要ですが、%d KiB までです", n>>10, appStack>>10)
		}
	}
	return nil
}

// jumpBack は、ret と同じ所へ、普通のジャンプで戻る。
//
// CPU は call のたびに戻り先を内部に積み、ret のときに 1 つ取り出して、先回りして進む。
// スタックを取り替えるとこの対応がずれ、その後の ret が、重なっている関数の数だけ外れ続ける。
// 普通のジャンプは、それまでの道のりから行き先を予測する別の仕組みを使うので、ずれない。
const jumpBack = "  pop rcx\n  jmp rcx"

// waiting は、途中でスタックを取り替えるかもしれない関数を探す。これらは ret の代わりに jumpBack で戻る。
// 呼ぶ側も必ずここに入るので、ret を使う関数の途中で、対応がずれることはない。
func waiting(funcs []compiled) map[string]bool {
	callers := map[string][]string{"zn_rt_call": {"rt_try"}} // rt_try だけはアセンブリで書いてある
	for _, f := range funcs {
		for _, x := range f.code {
			if x.op == "call" || x.op == "jmp" {
				callers[x.args[0]] = append(callers[x.args[0]], f.name)
			}
		}
	}
	found := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		for _, caller := range callers[name] {
			if !found[caller] {
				found[caller] = true
				visit(caller)
			}
		}
	}
	visit("rt_switch_stack")
	return found
}

// ---- 出力の部品 ----

func (g *gen) op(format string, args ...any) {
	x := parse(fmt.Sprintf(format, args...))
	if x.op == "call" || x.op == "jmp" {
		x.callee = g.reads[x.args[0]]
	}
	g.code = append(g.code, x)
}

func (g *gen) label() string {
	g.labels++
	return fmt.Sprintf(".L%d", g.labels)
}

// place は、飛び先の名前を今の場所に置く。
func (g *gen) place(label string) {
	g.code = append(g.code, &ins{label: label})
}

// trap は、実行時エラーの飛び先を作る。本体は関数の最後にまとめて置く。
func (g *gen) trap(pos syntax.Pos, msg string) string {
	msg = fmt.Sprintf("%s:%d:%d: 実行時エラー: %s\n", pos.File, pos.Line, pos.Col, msg)
	if g.trapLabel[msg] == "" {
		g.trapLabel[msg] = g.label()
		g.traps = append(g.traps, trap{g.trapLabel[msg], msg})
	}
	return g.trapLabel[msg]
}

// str は文字列をデータとして置き、その名前を返す。
func (g *gen) str(s string) string {
	if g.strs[s] == "" {
		g.strs[s] = fmt.Sprintf("str_%d", len(g.strs))
		bytes := make([]string, len(s))
		for i := range len(s) {
			bytes[i] = fmt.Sprint(s[i])
		}
		fmt.Fprintf(&g.data, "%s: .byte %s\n", g.strs[s], strings.Join(append(bytes, "0"), ","))
	}
	return g.strs[s]
}

// shape は、値を複製する rt_clone に渡す、型の形の説明を置き、その名前を返す。
func (g *gen) shape(t *syntax.Type) string {
	if name := g.shapes[t.Name]; name != "" {
		return name
	}
	name := fmt.Sprintf("shape_%d", len(g.shapes))
	g.shapes[t.Name] = name
	var words []string
	if t.Elem != nil {
		inner := "0"
		if t.Elem.Struct != nil || t.Elem.Elem != nil {
			inner = g.shape(t.Elem)
		}
		words = []string{"1", fmt.Sprint(t.Elem.Words() * 8), fmt.Sprint(t.Cap), inner}
	} else {
		words = []string{"0", fmt.Sprint(t.Struct.Size), ""}
		n := 0
		for _, f := range t.Struct.Fields {
			if f.Type.Struct != nil || f.Type.Elem != nil {
				words = append(words, fmt.Sprint(f.Offset), g.shape(f.Type))
				n++
			}
		}
		words[2] = fmt.Sprint(n)
	}
	fmt.Fprintf(&g.data, ".balign 8\n%s: .quad %s\n", name, strings.Join(words, ","))
	return name
}

// ---- 関数と変数の置き場所 ----

var (
	// saved は、使う関数が元の値を退避して戻すレジスタ。
	saved = []string{"rbx", "r12", "r13", "r14", "r15"}
	// argRegs は、引数を渡すレジスタ。str は 2 つ使う。
	argRegs = []string{"rdi", "rsi", "r8", "r9", "r10", "r11"}
)

func isReg(loc string) bool { return !strings.Contains(loc, "[") }

func (g *gen) fn(fn *syntax.Func) {
	g.fnSys = fn.Sys
	g.locs = map[*syntax.Local][]string{}
	g.traps, g.trapLabel = nil, map[string]string{}
	g.ret = g.label()
	g.line = 0
	g.code = nil

	params := 0
	for _, l := range fn.ParamLocals {
		params += l.Type.Words()
	}
	inRegs := params <= len(argRegs)
	g.allocate(fn, params)
	all := append([]*syntax.Local{}, fn.ParamLocals...)
	for _, l := range g.locals {
		if !slices.Contains(fn.ParamLocals, l) {
			all = append(all, l)
		}
	}
	var used []string // 元の値を退避する必要があるもの
	for _, reg := range saved {
		for _, loc := range g.locs {
			if slices.Contains(loc, reg) {
				used = append(used, reg)
				break
			}
		}
	}

	// 残りはスタックに置く。
	stack := len(used) * 8
	word := 0
	var loads []string
	for _, l := range all {
		isParam := word < params
		home := len(g.locs[l]) > 0
		for i := range l.Type.Words() {
			if !home && (!isParam || inRegs) {
				stack += 8
				g.locs[l] = append(g.locs[l], fmt.Sprintf("qword ptr [rbp - %d]", stack))
			}
			if isParam && inRegs {
				if g.locs[l][i] != argRegs[word] {
					loads = append(loads, fmt.Sprintf("mov %s, %s", g.locs[l][i], argRegs[word]))
				}
			} else if isParam {
				from := fmt.Sprintf("qword ptr [rbp + %d]", 8+(params-word)*8)
				if home {
					loads = append(loads, fmt.Sprintf("mov %s, %s", g.locs[l][i], from))
				} else {
					g.locs[l] = append(g.locs[l], from)
				}
			}
			word++
		}
	}

	// 出入りのための命令には印を付けておく。最適化の後で、いらなくなったものを消す。
	mark := func(role int, format string, args ...any) {
		g.op(format, args...)
		g.code[len(g.code)-1].role = role
	}
	frame := stack > 0 || !inRegs // スタックを使わないなら、rbp の準備もいらない
	if frame {
		mark(roleFrame, "push rbp")
		mark(roleFrame, "mov rbp, rsp")
	}
	if stack > 0 {
		mark(roleFrame, "sub rsp, %d", stack)
	}
	for i, reg := range used {
		mark(roleSave, "mov [rbp - %d], %s", (i+1)*8, reg)
	}
	for _, load := range loads {
		g.op("%s", load)
	}
	g.epilogue = func() {
		for i, reg := range used {
			mark(roleRestore, "mov %s, [rbp - %d]", reg, (i+1)*8)
		}
		if frame {
			mark(roleFrame, "leave")
		}
	}
	g.block(fn.Body)
	g.place(g.ret)
	g.epilogue()
	g.op("ret")

	for _, t := range g.traps {
		g.place(t.label)
		g.op("lea rsi, [rip + %s]  # %q", g.str(t.msg), t.msg)
		g.op("mov edx, %d", len(t.msg))
		g.op("jmp rt_panic")
	}
	g.funcs = append(g.funcs, compiled{"zn_" + fn.Name, frameless(optimize(g.code))}) // zn_ を付けて、アセンブリ側の名前との衝突を防ぐ
}

// ---- 文 ----

func (g *gen) block(stmts []syntax.Stmt) {
	for _, stmt := range stmts {
		g.stmt(stmt)
	}
}

func (g *gen) stmt(stmt syntax.Stmt) {
	if line := stmt.Position().Line; line != g.line {
		g.line = line
		g.code = append(g.code, &ins{comment: fmt.Sprintf("  # %d 行目", line)})
	}
	switch s := stmt.(type) {
	case *syntax.CallStmt:
		g.expr(s.Call)
	case *syntax.Let:
		g.setLocal(s.Local, s.Value)
	case *syntax.Assign:
		g.assign(s)
	case *syntax.If:
		otherwise, end := g.label(), g.label()
		g.jump(s.Cond, otherwise, false)
		g.block(s.Then)
		if len(s.Else) > 0 {
			g.op("jmp %s", end)
		}
		g.place(otherwise)
		g.block(s.Else)
		g.place(end)
	case *syntax.While:
		// 条件は入る前に 1 度調べ、その後は 1 周の最後で調べる。1 周ごとの jmp が 1 つ減る。
		l := loop{g.label(), g.label()}
		top := g.label()
		g.loops = append(g.loops, l)
		g.jump(s.Cond, l.end, false)
		g.place(top)
		g.block(s.Body)
		g.place(l.start)
		g.block(s.Next)
		g.jump(s.Cond, top, true)
		g.place(l.end)
		g.loops = g.loops[:len(g.loops)-1]
	case *syntax.Break:
		g.op("jmp %s", g.loops[len(g.loops)-1].end)
	case *syntax.Continue:
		g.op("jmp %s", g.loops[len(g.loops)-1].start)
	case *syntax.Return:
		// ランタイムでは、return f(x) を「戻ってこないジャンプ」にする (末尾呼び出し)。
		if call, ok := s.Value.(*syntax.Call); ok && g.fnSys && !g.inlined && call.Func != nil && argWords(call.Args) <= len(argRegs) {
			g.args(argRegs, call.Args)
			g.epilogue()
			g.op("jmp zn_%s", call.Name)
			return
		}
		if b := g.decide; b != nil { // if の条件に埋め込んだ関数。true や false を作らず、行き先へ直接飛ぶ
			g.jump(s.Value, b.label, b.when)
		} else if s.Value != nil {
			g.expr(s.Value)
		}
		g.op("jmp %s", g.ret)
	case *syntax.Fail:
		g.throwName(s.Name)
	default:
		panic("codegen: 未対応の文")
	}
}

func (g *gen) throwName(name string) {
	g.op("lea rax, [rip + %s]  # %q", g.str(name), name)
	g.op("mov [rip + g_rt_fail_name], rax")
	g.op("mov qword ptr [rip + g_rt_fail_name + 8], %d", len(name))
	g.op("jmp rt_throw")
}

func (g *gen) setLocal(l *syntax.Local, value syntax.Expr) {
	loc := g.locs[l]
	if src, ok := g.simple(value); ok && isReg(loc[0]) {
		if src == "0" {
			g.op("xor %s, %s", low32(loc[0]), low32(loc[0]))
		} else if src != loc[0] {
			g.op("mov %s, %s  # %s", loc[0], src, l.Name)
		}
		return
	}
	// i = i + 1 の形は、レジスタの上で直接計算する。
	if x, ok := value.(*syntax.Binary); ok && isReg(loc[0]) && l.Type == syntax.Int && (x.Op == "+" || x.Op == "-") {
		left, _ := g.simple(x.X)
		if right, ok := g.simple(x.Y); ok && left == loc[0] {
			g.op("%s %s, %s  # %s", arith[x.Op], left, right, l.Name)
			g.op("jo %s", g.trap(x.Pos, overflow))
			return
		}
	}
	g.expr(value)
	g.op("mov %s, rax  # %s", loc[0], l.Name)
	if len(loc) == 2 {
		g.op("mov %s, rdx", loc[1])
	}
}

func (g *gen) assign(s *syntax.Assign) {
	wide := s.Target.ExprType().Words() == 2
	switch t := s.Target.(type) {
	case *syntax.Name:
		if t.Local != nil {
			g.setLocal(t.Local, s.Value)
			return
		}
		g.expr(s.Value)
		g.op("mov [rip + g_%s], rax", t.Name)
		if wide {
			g.op("mov [rip + g_%s + 8], rdx", t.Name)
		}
		return

	case *syntax.Select:
		if base, ok := g.stable(t.X); ok {
			g.expr(s.Value)
			if !isReg(base) {
				g.op("mov rcx, %s", base)
				base = "rcx"
			}
			g.store(base, t.Field.Offset, wide)
			return
		}
		g.expr(t.X)
		g.op("push rax")
		g.expr(s.Value)
		g.op("pop rcx")
		g.store("rcx", t.Field.Offset, wide)

	case *syntax.Index:
		g.element(t) // 要素の場所が rcx に入る
		g.op("push rcx")
		g.expr(s.Value)
		g.op("pop rcx")
		g.store("rcx", 0, wide)
	}
}

// store は、rax (と rdx) を [base + offset] に書く。
func (g *gen) store(base string, offset int, wide bool) {
	g.op("mov [%s + %d], rax", base, offset)
	if wide {
		g.op("mov [%s + %d], rdx", base, offset+8)
	}
}

// load は、[base + offset] を rax (と rdx) に読む。
func (g *gen) load(base string, offset int, wide bool) {
	if wide {
		g.op("mov rdx, [%s + %d]", base, offset+8)
	}
	g.op("mov rax, [%s + %d]", base, offset)
}

// ---- 条件による分岐 ----

// 比較の種類と、その逆、左右を入れ替えたもの。
var (
	condCode = map[string]string{"==": "e", "!=": "ne", "<": "l", "<=": "le", ">": "g", ">=": "ge"}
	inverse  = map[string]string{"==": "!=", "!=": "==", "<": ">=", ">=": "<", ">": "<=", "<=": ">"}
)

// jump は、条件 x が when と等しければ label へ飛ぶ。
func (g *gen) jump(x syntax.Expr, label string, when bool) {
	switch x := x.(type) {
	case *inline:
		if value := x.only(); value != nil {
			g.enter(x, func() { g.jump(value, label, when) })
			return
		}
		g.enter(x, func() { g.inlineBody(x, &branch{label, when}) })
		return
	case *syntax.BoolLit:
		if x.Value == when {
			g.op("jmp %s", label)
		}
		return
	case *syntax.Unary: // !
		g.jump(x.X, label, !when)
		return
	case *syntax.Binary:
		if x.Op == "&&" || x.Op == "||" {
			// && は左が偽なら、|| は左が真なら、右を計算せずに結果が決まる。
			decided := x.Op == "||"
			if when == decided {
				g.jump(x.X, label, when)
				g.jump(x.Y, label, when)
			} else {
				skip := g.label()
				g.jump(x.X, skip, decided)
				g.jump(x.Y, label, when)
				g.place(skip)
			}
			return
		}
		if !x.X.ExprType().Text() {
			g.compare(x)
			op := x.Op
			if !when {
				op = inverse[op]
			}
			g.op("j%s %s", condCode[op], label)
			return
		}
	}
	g.expr(x)
	g.op("test eax, eax")
	if when {
		g.op("jnz %s", label)
	} else {
		g.op("jz %s", label)
	}
}

// compare は左右を比べる。結果は CPU のフラグに残る。
func (g *gen) compare(x *syntax.Binary) {
	left := "rax"
	right, simple := g.simple(x.Y)
	if reg, ok := g.stable(x.X); ok && simple && isReg(reg) && !isNumber(reg) {
		left = reg // どちらも計算済みなので、そのまま比べる
	} else {
		right = g.operands(x)
	}
	if right == "0" && isReg(left) {
		g.op("test %s, %s", left, left)
		return
	}
	g.op("cmp %s, %s", left, right)
}

// ---- 式 ----

func isNumber(s string) bool { return s[0] == '-' || '0' <= s[0] && s[0] <= '9' }

// simple は、計算が要らない式なら、命令に直接書ける形を返す。
func (g *gen) simple(x syntax.Expr) (string, bool) {
	if n, ok := x.(*syntax.Name); ok && n.Global != nil && n.Type.Words() == 1 {
		return fmt.Sprintf("qword ptr [rip + g_%s]", n.Name), true
	}
	return g.stable(x)
}

// stable は simple のうち、他の式を計算しても値が変わらないもの。
func (g *gen) stable(x syntax.Expr) (string, bool) {
	switch x := x.(type) {
	case *syntax.IntLit:
		return fmt.Sprint(x.Value), x.Value == int64(int32(x.Value))
	case *syntax.BoolLit:
		if x.Value {
			return "1", true
		}
		return "0", true
	case *syntax.Name:
		if x.Const != nil {
			return fmt.Sprint(x.Const.Value), x.Const.Value == int64(int32(x.Const.Value))
		}
		if x.Local != nil && x.Type.Words() == 1 {
			return g.locs[x.Local][0], true
		}
	case *syntax.Select: // 文字列の変数の .len
		if n, ok := x.X.(*syntax.Name); ok && x.Field == nil && n.Local != nil && n.Type.Text() {
			return g.locs[n.Local][1], true
		}
	}
	return "", false
}

func low32(reg string) string {
	switch {
	case reg[1] >= '0' && reg[1] <= '9':
		return reg + "d"
	}
	return "e" + reg[1:]
}

func (g *gen) loadInt(v int64) {
	switch {
	case v == 0:
		g.op("xor eax, eax")
	case v > 0 && v <= math.MaxUint32:
		g.op("mov eax, %d", v)
	default:
		g.op("mov rax, %d", v)
	}
}

// expr は式を計算し、結果を rax (str なら rax と rdx) に入れる。bool は 0 か 1。
func (g *gen) expr(expr syntax.Expr) {
	switch x := expr.(type) {
	case *syntax.IntLit:
		g.loadInt(x.Value)
	case *syntax.BoolLit:
		if x.Value {
			g.loadInt(1)
		} else {
			g.loadInt(0)
		}
	case *syntax.StringLit:
		g.op("lea rax, [rip + %s]  # %q", g.str(x.Value), x.Value)
		g.op("mov edx, %d", len(x.Value))

	case *syntax.Name:
		switch {
		case x.Const != nil:
			g.loadInt(x.Const.Value)
		case x.Global != nil:
			g.op("mov rax, [rip + g_%s]", x.Name)
			if x.Type.Words() == 2 {
				g.op("mov rdx, [rip + g_%s + 8]", x.Name)
			}
		default:
			loc := g.locs[x.Local]
			g.op("mov rax, %s  # %s", loc[0], x.Name)
			if len(loc) == 2 {
				g.op("mov rdx, %s", loc[1])
			}
		}

	case *syntax.Unary:
		if x.Op == "!" {
			g.expr(x.X)
			g.op("xor eax, 1") // 0 と 1 を入れ替える
		} else {
			g.expr(x.X)
			g.op("neg rax")
			g.op("jo %s", g.trap(x.Pos, overflow))
		}

	case *syntax.Binary:
		g.binary(x)
	case *syntax.Call:
		g.call(x)
	case *inline:
		g.enter(x, func() {
			if value := x.only(); value != nil {
				g.expr(value)
				return
			}
			g.inlineBody(x, nil)
		})

	case *syntax.Select:
		if loc, ok := g.stable(x); ok {
			g.op("mov rax, %s", loc)
			return
		}
		base, ok := g.stable(x.X)
		if !ok || !isReg(base) {
			g.expr(x.X)
			base = "rax"
		}
		switch {
		case x.Field != nil:
			g.load(base, x.Field.Offset, x.Type.Words() == 2)
		case x.X.ExprType().Text():
			g.op("mov rax, rdx")
		default:
			g.op("mov rax, [%s]", base) // リストの先頭に要素数がある
		}

	case *syntax.Index:
		g.element(x)
		if x.X.ExprType().Text() {
			g.op("movzx eax, byte ptr [rcx]")
		} else {
			g.load("rcx", 0, x.Type.Words() == 2)
		}

	case *syntax.Record:
		g.alloc(x.Type.Struct.Size)
		made := g.keepTemp(x)
		for i, name := range x.Names {
			for _, f := range x.Type.Struct.Fields {
				if f.Name == name {
					g.expr(x.Values[i])
					g.store(made(), f.Offset, f.Type.Words() == 2)
				}
			}
		}
		g.op("mov rax, %s", g.locs[g.temps[x]][0])

	case *syntax.ListLit:
		g.allocList(x.Type)
		g.op("mov qword ptr [rax], %d", len(x.Elems))
		if len(x.Elems) == 0 {
			return
		}
		made := g.keepTemp(x)
		words := x.Type.Elem.Words()
		for i, elem := range x.Elems {
			g.expr(elem)
			g.store(made(), 8+i*words*8, words == 2)
		}
		g.op("mov rax, %s", g.locs[g.temps[x]][0])

	case *syntax.Clone:
		g.expr(x.X)
		g.op("mov rdi, rax")
		g.op("lea rsi, [rip + %s]", g.shape(x.Type))
		g.op("call zn_rt_clone")

	case *syntax.Narrow:
		g.expr(x.X)
		g.op("movsxd rcx, eax") // 下の 32 ビットだけで元の値に戻るか
		g.op("cmp rcx, rax")
		g.op("jne %s", g.trap(x.Pos, "i32 の範囲を超えました"))

	default:
		panic("codegen: 未対応の式")
	}
}

// keepTemp は、rax にある作りかけの値の場所を、変数に覚える。返す関数は、その場所をレジスタで返す。
func (g *gen) keepTemp(x syntax.Expr) func() string {
	loc := g.locs[g.temps[x]][0]
	g.op("mov %s, rax", loc)
	return func() string {
		if isReg(loc) {
			return loc
		}
		g.op("mov rcx, %s", loc)
		return "rcx"
	}
}

// enter は、埋め込んだ関数の引数を用意して、body を作る。
func (g *gen) enter(x *inline, body func()) {
	g.code = append(g.code, &ins{comment: "  # " + x.name + " の中"})
	for i, p := range x.params {
		g.setLocal(p, x.args[i])
	}
	inlined, loops := g.inlined, g.loops
	g.inlined, g.loops = true, nil
	body()
	g.inlined, g.loops = inlined, loops
}

func (g *gen) alloc(size int) {
	g.op("mov eax, %d", size)
	g.op("call rt_alloc")
}

// allocList は、上限まで入る大きさを最初に確保する。形は [要素数][要素][要素]...
func (g *gen) allocList(t *syntax.Type) { g.alloc(8 + int(t.Cap)*t.Elem.Words()*8) }

// element は、x[i] の場所を rcx に入れる。範囲外なら実行時エラー。
func (g *gen) element(x *syntax.Index) {
	isStr := x.X.ExprType().Text()
	outside := ""
	if !x.Safe {
		outside = g.trap(x.Pos, "添字が範囲の外です")
	}

	if n, ok := x.X.(*syntax.Name); ok && n.Local != nil {
		loc := g.locs[n.Local]
		g.expr(x.I)
		g.op("mov rcx, %s", loc[0])
		if isStr {
			g.op("cmp rax, %s", loc[1])
		} else if !x.Safe {
			g.op("cmp rax, [rcx]")
		}
	} else {
		g.push(x.X)
		g.expr(x.I)
		if isStr {
			g.op("pop rdx")
			g.op("pop rcx")
			g.op("cmp rax, rdx")
		} else {
			g.op("pop rcx")
			if !x.Safe {
				g.op("cmp rax, [rcx]")
			}
		}
	}
	if !x.Safe {
		g.op("jae %s", outside) // 符号なしの比較なので、負の数も範囲外になる
	}
	switch {
	case isStr:
		g.op("add rcx, rax")
	case x.Type.Words() == 1:
		g.op("lea rcx, [rcx + rax*8 + 8]")
	default:
		g.op("shl rax, 4")
		g.op("lea rcx, [rcx + rax + 8]")
	}
}

const (
	overflow  = "計算結果が i64 の範囲を超えました"
	divByZero = "0 で割りました"
	badShift  = "シフトの幅は 0 から 63 までです"
)

var arith = map[string]string{"+": "add", "-": "sub", "*": "imul", "&": "and", "|": "or", "^": "xor"}

// operands は、左を rax に入れ、右を命令に書ける形で返す。
func (g *gen) operands(x *syntax.Binary) string {
	if right, ok := g.simple(x.Y); ok {
		g.expr(x.X)
		return right
	}
	if n, ok := x.Y.(*syntax.IntLit); ok { // 32 ビットに収まらない数
		g.expr(x.X)
		g.op("mov rcx, %d", n.Value)
		return "rcx"
	}
	if left, ok := g.stable(x.X); ok {
		g.expr(x.Y)
		g.op("mov rcx, rax")
		g.op("mov rax, %s", left)
		return "rcx"
	}
	g.expr(x.X)
	g.op("push rax") // 右を計算する間、左の結果を退避する
	g.expr(x.Y)
	g.op("mov rcx, rax")
	g.op("pop rax")
	return "rcx"
}

func (g *gen) binary(x *syntax.Binary) {
	switch x.Op {
	case "&&", "||":
		no, end := g.label(), g.label()
		g.jump(x, no, false)
		g.op("mov eax, 1")
		g.op("jmp %s", end)
		g.place(no)
		g.op("xor eax, eax")
		g.place(end)

	case "==", "!=", "<", "<=", ">", ">=":
		if x.X.ExprType().Text() {
			g.callFn("rt_str_eq", x.X, x.Y)
			if x.Op == "!=" {
				g.op("xor eax, 1")
			}
			return
		}
		g.compare(x)
		g.op("set%s al", condCode[x.Op])
		g.op("movzx eax, al")

	case "+", "-", "*", "&", "|", "^":
		if x.Type == syntax.Str {
			g.callFn("rt_concat", x.X, x.Y)
			return
		}
		right := g.operands(x)
		if x.Op == "*" && isNumber(right) {
			g.op("imul rax, rax, %s", right)
		} else {
			g.op("%s rax, %s", arith[x.Op], right)
		}
		if strings.Contains("+-*", x.Op) {
			g.op("jo %s", g.trap(x.Pos, overflow)) // あふれたら飛ぶ
		}

	case "<<", ">>":
		right := g.operands(x)
		if n, ok := x.Y.(*syntax.IntLit); ok && 0 <= n.Value && n.Value <= 63 {
			g.op("%s rax, %s", shift[x.Op], right)
			return
		}
		if right != "rcx" {
			g.op("mov rcx, %s", right)
		}
		g.op("cmp rcx, 63")
		g.op("ja %s", g.trap(x.Pos, badShift))
		g.op("%s rax, cl", shift[x.Op])

	case "/", "%":
		g.divide(x)
	}
}

var shift = map[string]string{"<<": "shl", ">>": "sar"}

// divide は割り算をする。
//
// idiv は、0 で割るときと「最小値 / -1」のときに CPU の例外で止まる。
// そのため、先に 0 と -1 を調べる。
func (g *gen) divide(x *syntax.Binary) {
	if d, ok := constant(x.Y); ok && 1 < d && d <= math.MaxInt32 {
		g.expr(x.X)
		g.divideBy(d, x.Op == "%")
		return
	}
	right := g.operands(x)
	if right != "rcx" {
		g.op("mov rcx, %s", right)
	}
	normal, end := g.label(), g.label()
	g.op("test rcx, rcx")
	g.op("jz %s", g.trap(x.Pos, divByZero))
	g.op("cmp rcx, -1")
	g.op("jne %s", normal)
	if x.Op == "/" {
		g.op("neg rax")
		g.op("jo %s", g.trap(x.Pos, overflow))
	} else {
		g.op("xor eax, eax")
	}
	g.op("jmp %s", end)
	g.place(normal)
	g.op("cqo") // rax の符号を rdx に広げる
	g.op("idiv rcx")
	if x.Op == "%" {
		g.op("mov rax, rdx") // 余りは rdx に入る
	}
	g.place(end)
}

func constant(x syntax.Expr) (int64, bool) {
	switch x := x.(type) {
	case *syntax.IntLit:
		return x.Value, true
	case *syntax.Name:
		if x.Const != nil {
			return x.Const.Value, true
		}
	}
	return 0, false
}

// divideBy は、rax を決まった数 d (2 以上) で割る。
//
// 割り算命令はとても遅いので、「1/d に近い数を掛けて、上の桁だけを取る」
// 計算に置き換える。たとえば 10 で割る代わりに、0.1 を掛けるのと同じ考え方。
func (g *gen) divideBy(d int64, remainder bool) {
	g.op("mov rcx, rax") // 元の数
	if shift := bits.TrailingZeros64(uint64(d)); d == 1<<shift {
		// 2 の累乗ならシフトで済む。負の数は、0 の方向へ丸めるために補正する。
		g.op("lea rdx, [rcx + %d]", d-1)
		g.op("test rcx, rcx")
		g.op("cmovs rax, rdx")
		g.op("sar rax, %d", shift)
	} else {
		m, shift := reciprocal(d)
		g.op("mov rdx, %d", m)
		g.op("imul rdx") // 128 ビットの積。上の 64 ビットが rdx に入る
		if m < 0 {
			g.op("add rdx, rcx")
		}
		if shift > 0 {
			g.op("sar rdx, %d", shift)
		}
		g.op("mov rax, rcx") // 負の数なら 1 を足して、0 の方向へ丸める
		g.op("shr rax, 63")
		g.op("add rax, rdx")
	}
	if remainder { // 余り = 元の数 - 商 * d
		g.op("imul rax, rax, %d", d)
		g.op("sub rcx, rax")
		g.op("mov rax, rcx")
	}
}

// reciprocal は、x / d を (x * m) >> (64 + shift) で正しく求められる m と shift を返す。
//
// 2^(64+shift) / d を切り上げた数を使うと、誤差が d * 2^shift 以下に収まる限り、
// 64 ビットのどんな x でも答えが変わらない (Granlund と Montgomery の方法)。
func reciprocal(d int64) (m int64, shift int) {
	shift = bits.Len64(uint64(d-1)) - 1 // 2^shift < d <= 2^(shift+1)
	// m = 2^(64+shift) / d + 1
	q, _ := bits.Div64(uint64(1)<<shift, 0, uint64(d))
	return int64(q + 1), shift
}

// ---- 関数呼び出し ----

// push は、式の値をスタックに積む。
func (g *gen) push(x syntax.Expr) {
	if loc, ok := g.simple(x); ok {
		g.op("push %s", loc)
		return
	}
	g.expr(x)
	g.op("push rax")
	if x.ExprType().Words() == 2 {
		g.op("push rdx")
	}
}

func argWords(args []syntax.Expr) int {
	n := 0
	for _, arg := range args {
		n += arg.ExprType().Words()
	}
	return n
}

// args は、引数を計算して regs に入れる。
func (g *gen) args(regs []string, args []syntax.Expr) {
	where := make([][]string, len(args))
	last := -1 // 計算が必要な最後の引数
	for i, arg := range args {
		n := arg.ExprType().Words()
		where[i], regs = regs[:n], regs[n:]
		if !g.ready(arg) {
			last = i
		}
	}
	// 計算が必要なものを先に済ませる。最後のもの以外は、スタックに退避しておく。
	for i, arg := range args {
		if g.ready(arg) {
			continue
		}
		if i == last {
			g.expr(arg)
			for k, reg := range where[i] {
				g.op("mov %s, %s", reg, []string{"rax", "rdx"}[k])
			}
		} else {
			g.push(arg)
		}
	}
	for i := len(args) - 1; i >= 0; i-- {
		if g.ready(args[i]) || i == last {
			continue
		}
		for k := len(where[i]) - 1; k >= 0; k-- {
			g.op("pop %s", where[i][k])
		}
	}
	for i, arg := range args {
		if !g.ready(arg) {
			continue
		}
		switch x := arg.(type) {
		case *syntax.StringLit:
			g.op("lea %s, [rip + %s]  # %q", where[i][0], g.str(x.Value), x.Value)
			g.op("mov %s, %d", low32(where[i][1]), len(x.Value))
		case *syntax.Name:
			if x.Const != nil {
				g.op("mov %s, %d", where[i][0], x.Const.Value)
				continue
			}
			for k, loc := range g.locs[x.Local] {
				g.op("mov %s, %s", where[i][k], loc)
			}
		default:
			loc, _ := g.stable(arg)
			g.op("mov %s, %s", where[i][0], loc)
		}
	}
}

// ready は、最後にレジスタへ入れるだけで済む引数か。
// 引数用のレジスタに置いた変数は、他の引数を入れるときに上書きされる恐れがあるので、先に済ませる。
func (g *gen) ready(x syntax.Expr) bool {
	switch x := x.(type) {
	case *syntax.StringLit:
		return true
	case *syntax.Name:
		if x.Global != nil {
			return false
		}
		if x.Local != nil {
			return !slices.ContainsFunc(g.locs[x.Local], func(loc string) bool { return slices.Contains(argRegs, loc) })
		}
		return true
	case *syntax.Select:
		if n, ok := x.X.(*syntax.Name); ok && n.Local != nil && !g.ready(n) {
			return false
		}
	}
	_, ok := g.stable(x)
	return ok
}

// inlineBody は、埋め込んだ関数の本体を出力する。return は、本体の終わりへのジャンプになる。
func (g *gen) inlineBody(x *inline, decide *branch) {
	ret, before := g.ret, g.decide
	g.ret, g.decide = g.label(), decide
	g.block(x.body)
	g.place(g.ret)
	g.ret, g.decide = ret, before
}

func (g *gen) callFn(name string, args ...syntax.Expr) {
	if argWords(args) <= len(argRegs) {
		g.args(argRegs, args)
		g.op("call zn_%s", name)
		return
	}
	for _, arg := range args {
		g.push(arg)
	}
	g.op("call zn_%s", name)
	g.op("add rsp, %d", argWords(args)*8)
}

func (g *gen) call(x *syntax.Call) {
	if text, ok := putLiteral(x); ok {
		g.putLiteral(x.Pos, text, x.Name == "rt_put")
		return
	}
	if x.Func != nil {
		g.callFn(x.Func.Name, x.Args...)
		return
	}
	switch x.Name {
	case "print":
		switch x.Args[0].ExprType() {
		case syntax.Str, syntax.ID:
			g.callFn("rt_print_str", x.Args[0])
		case syntax.Bool:
			g.callFn("rt_print_bool", x.Args[0])
		case syntax.Instant:
			g.callFn("rt_print_Instant", x.Args[0])
		case syntax.GameDay:
			g.callFn("rt_print_GameDay", x.Args[0])
		default:
			g.callFn("rt_print_i64", x.Args[0])
		}

	case "push": // リストの末尾に加える
		list := x.Args[0].ExprType()
		if base, ok := g.stable(x.Args[0]); ok {
			g.expr(x.Args[1])
			g.op("mov rcx, %s", base)
		} else {
			g.expr(x.Args[0])
			g.op("push rax")
			g.expr(x.Args[1])
			g.op("pop rcx")
		}
		g.op("mov r8, [rcx]")
		g.op("cmp r8, %d", list.Cap)
		g.op("jae %s", g.trap(x.Pos, fmt.Sprintf("リストの上限 %d 個を超えました", list.Cap)))
		g.op("inc qword ptr [rcx]")
		if list.Elem.Words() == 2 {
			g.op("shl r8, 4")
			g.op("mov [rcx + r8 + 8], rax")
			g.op("mov [rcx + r8 + 16], rdx")
		} else {
			g.op("mov [rcx + r8*8 + 8], rax")
		}

	case "syscall":
		for _, arg := range x.Args {
			g.push(arg)
		}
		for _, reg := range []string{"r9", "r8", "r10", "rdx", "rsi", "rdi", "rax"} {
			g.op("pop %s", reg)
		}
		g.op("syscall")

	case "wrap_mul", "wrap_add", "wrap_sub": // あふれた分は捨てる
		right := g.operands(&syntax.Binary{X: x.Args[0], Y: x.Args[1]})
		g.op("%s rax, %s", map[string]string{"wrap_mul": "imul", "wrap_add": "add", "wrap_sub": "sub"}[x.Name], right)
	case "shift_right": // 上から 0 を入れる
		g.expr(x.Args[0])
		n, _ := constant(x.Args[1])
		g.op("shr rax, %d", n&63)
	case "shift_left": // 上にあふれた分は捨てる
		g.push(x.Args[0])
		g.expr(x.Args[1])
		g.op("mov rcx, rax")
		g.op("pop rax")
		g.op("shl rax, cl")
	case "swap32":
		g.expr(x.Args[0])
		g.op("bswap eax")
	case "cpu_has_sha":
		g.op("call rt_cpu_has_sha")
	case "high_bit", "low_bit":
		g.expr(x.Args[0])
		g.op("%s rax, rax", map[string]string{"high_bit": "bsr", "low_bit": "bsf"}[x.Name])
	case "load16":
		g.op("movzx eax, word ptr %s", g.address(x.Args[0]))
	case "load8":
		g.op("movzx eax, byte ptr %s", g.address(x.Args[0]))
	case "load32":
		g.op("mov eax, %s", g.address(x.Args[0]))
	case "load64":
		g.op("mov rax, %s", g.address(x.Args[0]))

	case "store8", "store16", "store32", "store64":
		reg := map[string]string{"store8": "cl", "store16": "cx", "store32": "ecx", "store64": "rcx"}[x.Name]
		if value, ok := g.simple(x.Args[1]); ok {
			addr := g.address(x.Args[0])
			g.op("mov rcx, %s", value)
			g.op("mov %s, %s", addr, reg)
			return
		}
		g.expr(x.Args[1])
		g.op("push rax")
		addr := g.address(x.Args[0])
		g.op("pop rcx")
		g.op("mov %s, %s", addr, reg)

	case "copy":
		g.args([]string{"rdi", "rsi", "rdx"}, x.Args)
		g.op("call rt_copy")
	case "call_clock", "copy_plain", "scan_json", "scan_name", "scan_path", "scan_line", "hex", "sha_block", "swap_words", "unbase64":
		g.args(argRegs, x.Args)
		g.op("call rt_%s", x.Name)

	case "alloc":
		g.expr(x.Args[0])
		g.op("call rt_alloc")
	case "make_str":
		g.push(x.Args[0])
		g.expr(x.Args[1])
		g.op("mov rdx, rax")
		g.op("pop rax")
	case "str_ptr", "at", "address":
		g.expr(x.Args[0]) // 場所はもう rax にある
	case "uninit":
		if x.Type.Elem != nil {
			g.allocList(x.Type)
			g.op("mov qword ptr [rax], 0")
		} else {
			g.alloc(x.Type.Struct.Size)
		}
	case "try_call":
		g.expr(x.Args[0])
		g.op("call rt_try")
	case "fail_with":
		g.expr(x.Args[0])
		g.op("mov [rip + g_rt_fail_name], rax")
		g.op("mov [rip + g_rt_fail_name + 8], rdx")
		g.op("jmp rt_throw")
	case "switch_stack":
		g.args(argRegs, x.Args)
		g.op("call rt_switch_stack")
	case "worker_entry":
		g.op("lea rax, [rip + zn_rt_worker_main]")
	case "throw":
		g.throwName(x.Args[0].(*syntax.StringLit).Value)
	case syntax.CallElseFail:
		g.expr(x.Args[0])
		some := g.label()
		g.op("test rax, rax")
		g.op("jnz %s", some)
		g.throwName(x.Else)
		g.place(some)
		g.load("rax", 0, x.Type.Words() == 2)
	case syntax.CallOr:
		g.expr(x.Args[0])
		none, end := g.label(), g.label()
		g.op("test rax, rax")
		g.op("jz %s", none)
		g.load("rax", 0, x.Type.Words() == 2)
		g.op("jmp %s", end)
		g.place(none)
		g.expr(x.Args[1])
		g.place(end)
	case "panic":
		g.op("jmp %s", g.trap(x.Pos, x.Args[0].(*syntax.StringLit).Value))
	default:
		panic("codegen: 未対応の組み込み関数: " + x.Name)
	}
}

// putLiteral は、決まった文字列を書く呼び出しか。
func putLiteral(x *syntax.Call) (string, bool) {
	if x.Name != "rt_put" && x.Name != "rt_raw" || x.Func == nil {
		return "", false
	}
	lit, ok := x.Args[0].(*syntax.StringLit)
	if !ok || len(lit.Value) == 0 || len(lit.Value) > 64 {
		return "", false
	}
	return lit.Value, true
}

// putLiteral は、決まった文字列をレスポンスやログに書く。関数を呼ばず、16 バイトか 8 バイトずつ直接書く。
// rax と rcx しか使わない。最後は余分に書くことがあるが、バッファの後ろには余白がある。
func (g *gen) putLiteral(pos syntax.Pos, text string, check bool) {
	n := len(text)
	g.op("mov rax, [rip + g_rt_out]")
	if check {
		g.op("mov rcx, [rip + g_rt_out_end]")
		g.op("sub rcx, rax")
		g.op("cmp rcx, %d", n)
		g.op("jl %s", g.trap(pos, "レスポンスかログの大きさの上限を超えました"))
	}
	if n <= 16 {
		for off := 0; off < n; off += 8 {
			var word uint64
			for k, c := range []byte(text[off:min(off+8, n)]) {
				word |= uint64(c) << (8 * k)
			}
			if n-off <= 4 {
				g.op("mov dword ptr [rax + %d], %d", off, int32(word))
			} else {
				g.op("mov rcx, %d", int64(word))
				g.op("mov [rax + %d], rcx", off)
			}
		}
	} else {
		name := g.str(text)
		for off := 0; off < n; off += 16 {
			at := min(off, n-16) // 端数は、前と重ねて書く
			g.op("movdqu xmm0, [rip + %s + %d]  # %q", name, at, text)
			g.op("movdqu [rax + %d], xmm0", at)
		}
	}
	g.op("add rax, %d", n)
	g.op("mov [rip + g_rt_out], rax")
}

// address は、場所を表す式を [ ] の形で返す。足し算は CPU の番地計算に任せる。
func (g *gen) address(x syntax.Expr) string {
	if b, ok := x.(*syntax.Binary); ok && b.Op == "+" {
		right, simple := g.stable(b.Y)
		left, stable := g.stable(b.X)
		if simple && isReg(right) {
			if stable && isReg(left) && !isNumber(left) {
				return fmt.Sprintf("[%s + %s]", left, right)
			}
			if isImm32(right) { // (p + i) + 8 のように、さらに中にも足し算があるかもしれない
				return strings.TrimSuffix(g.address(b.X), "]") + " + " + right + "]"
			}
			g.expr(b.X)
			return fmt.Sprintf("[rax + %s]", right)
		}
		if stable && isReg(left) && !isNumber(left) {
			if m, ok := b.Y.(*syntax.Binary); ok && m.Op == "*" {
				if k, ok := constant(m.Y); ok && (k == 2 || k == 4 || k == 8) { // 要素の大きさの掛け算も、番地計算でできる
					g.expr(m.X)
					return fmt.Sprintf("[%s + rax*%d]", left, k)
				}
			}
			g.expr(b.Y)
			return fmt.Sprintf("[%s + rax]", left)
		}
	}
	if reg, ok := g.stable(x); ok && isReg(reg) && !isNumber(reg) {
		return "[" + reg + "]"
	}
	g.expr(x)
	return "[rax]"
}
