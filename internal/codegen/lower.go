package codegen

import (
	"math/big"
	"sort"

	"zuno/internal/syntax"
)

// このファイルは、アセンブリにする前の準備をする。
//
//  1. 小さな関数を、呼ぶ代わりに中身をその場に埋め込む (インライン展開)
//  2. 変数ごとに「いつからいつまで必要か」を調べ、レジスタを割り当てる

// inline は、埋め込んだ関数。引数を変数に入れてから、本体を実行する。
type inline struct {
	syntax.Typed
	name   string
	params []*syntax.Local
	args   []syntax.Expr
	body   []syntax.Stmt
}

// only は、本体が return 式 だけなら、その式を返す。
func (x *inline) only() syntax.Expr {
	if len(x.body) == 1 {
		if r, ok := x.body[0].(*syntax.Return); ok {
			return r.Value
		}
	}
	return nil
}

// inlineSize は、埋め込む関数の大きさの上限。構文木の節の数で数える。
const inlineSize = 40

// lowerer は、関数を、呼ばれる側から順に準備する。
type lowerer struct {
	state map[*syntax.Func]int // 1: 準備中、2: 済み
	size  map[*syntax.Func]int
	fn    *syntax.Func // 準備中の関数
}

func (l *lowerer) lower(fn *syntax.Func) {
	if l.state[fn] != 0 {
		return
	}
	l.state[fn] = 1
	before := l.fn
	// 先に、呼んでいる関数を準備する。自分に戻ってくる呼び出しは、埋め込まない。
	walk(fn.Body, func(x syntax.Expr) {
		if call, ok := x.(*syntax.Call); ok && call.Func != nil {
			l.lower(call.Func)
		}
	})
	l.fn = fn
	fn.Body = (&copier{l: l}).stmts(fn.Body)
	size := 0
	walk(fn.Body, func(syntax.Expr) { size++ })
	l.size[fn] = size + len(fn.Body)
	l.fn = before
	l.state[fn] = 2
}

// worth は、埋め込む価値があるか。
func (l *lowerer) worth(fn *syntax.Func) bool {
	return fn != nil && l.state[fn] == 2 && l.size[fn] <= inlineSize
}

// walk は、文の並びに含まれる全ての式に visit を呼ぶ。
func walk(stmts []syntax.Stmt, visit func(syntax.Expr)) {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *syntax.CallStmt:
			walkExpr(s.Call, visit)
		case *syntax.Let:
			walkExpr(s.Value, visit)
		case *syntax.Assign:
			walkExpr(s.Target, visit)
			walkExpr(s.Value, visit)
		case *syntax.If:
			walkExpr(s.Cond, visit)
			walk(s.Then, visit)
			walk(s.Else, visit)
		case *syntax.While:
			walkExpr(s.Cond, visit)
			walk(s.Body, visit)
			walk(s.Next, visit)
		case *syntax.Return:
			if s.Value != nil {
				walkExpr(s.Value, visit)
			}
		}
	}
}

func children(x syntax.Expr) []syntax.Expr {
	switch x := x.(type) {
	case *syntax.Unary:
		return []syntax.Expr{x.X}
	case *syntax.Binary:
		return []syntax.Expr{x.X, x.Y}
	case *syntax.Call:
		return x.Args
	case *syntax.Select:
		return []syntax.Expr{x.X}
	case *syntax.Index:
		return []syntax.Expr{x.X, x.I}
	case *syntax.Record:
		return x.Values
	case *syntax.ListLit:
		return x.Elems
	case *syntax.Clone:
		return []syntax.Expr{x.X}
	case *syntax.Narrow:
		return []syntax.Expr{x.X}
	}
	return nil
}

func walkExpr(x syntax.Expr, visit func(syntax.Expr)) {
	visit(x)
	if in, ok := x.(*inline); ok {
		for _, a := range in.args {
			walkExpr(a, visit)
		}
		walk(in.body, visit)
		return
	}
	for _, c := range children(x) {
		walkExpr(c, visit)
	}
}

// copier は、構文木を写しながら、変数を置き換え、関数を埋め込む。
type copier struct {
	l      *lowerer
	locals map[*syntax.Local]syntax.Expr // 埋め込む関数の変数 -> この関数での式
	fresh  bool                          // 中の変数を、新しく作り直すか
}

func (c *copier) local(old *syntax.Local) *syntax.Local {
	if !c.fresh || old == nil {
		return old
	}
	if x, ok := c.locals[old]; ok {
		return x.(*syntax.Name).Local
	}
	made := *old
	c.locals[old] = &syntax.Name{Typed: syntax.Typed{Type: old.Type}, Name: old.Name, Local: &made}
	c.l.fn.Locals = append(c.l.fn.Locals, &made)
	return &made
}

func (c *copier) stmts(list []syntax.Stmt) []syntax.Stmt {
	out := make([]syntax.Stmt, 0, len(list))
	for _, stmt := range list {
		switch s := stmt.(type) {
		case *syntax.CallStmt:
			stmt = &syntax.CallStmt{Pos: s.Pos, Call: c.expr(s.Call)}
		case *syntax.Let:
			value := c.expr(s.Value)
			stmt = &syntax.Let{Pos: s.Pos, Name: s.Name, Mut: s.Mut, Value: value, Local: c.local(s.Local)}
		case *syntax.Assign:
			stmt = &syntax.Assign{Pos: s.Pos, Target: c.expr(s.Target), Value: c.expr(s.Value)}
		case *syntax.If:
			stmt = &syntax.If{Pos: s.Pos, Cond: c.expr(s.Cond), Then: c.stmts(s.Then), Else: c.stmts(s.Else)}
		case *syntax.While:
			stmt = &syntax.While{Pos: s.Pos, Cond: c.expr(s.Cond), Body: c.stmts(s.Body), Next: c.stmts(s.Next)}
		case *syntax.Return:
			r := &syntax.Return{Pos: s.Pos}
			if s.Value != nil {
				r.Value = c.expr(s.Value)
			}
			stmt = r
		}
		out = append(out, stmt)
	}
	return out
}

func (c *copier) exprs(list []syntax.Expr) []syntax.Expr {
	out := make([]syntax.Expr, len(list))
	for i, x := range list {
		out[i] = c.expr(x)
	}
	return out
}

func (c *copier) expr(x syntax.Expr) syntax.Expr {
	switch x := x.(type) {
	case *syntax.Name:
		if x.Local == nil || !c.fresh {
			return x
		}
		if to, ok := c.locals[x.Local]; ok {
			return to
		}
		return &syntax.Name{Typed: x.Typed, Name: x.Name, Local: c.local(x.Local)}
	case *syntax.Unary:
		return &syntax.Unary{Typed: x.Typed, Op: x.Op, X: c.expr(x.X)}
	case *syntax.Binary:
		return fold(&syntax.Binary{Typed: x.Typed, Op: x.Op, X: c.expr(x.X), Y: c.expr(x.Y)})
	case *syntax.Select:
		return &syntax.Select{Typed: x.Typed, X: c.expr(x.X), Name: x.Name, Field: x.Field}
	case *syntax.Index:
		return &syntax.Index{Typed: x.Typed, X: c.expr(x.X), I: c.expr(x.I), Safe: x.Safe}
	case *syntax.Record:
		return &syntax.Record{Typed: x.Typed, Names: x.Names, Values: c.exprs(x.Values)}
	case *syntax.ListLit:
		return &syntax.ListLit{Typed: x.Typed, Elems: c.exprs(x.Elems)}
	case *syntax.Clone:
		return &syntax.Clone{Typed: x.Typed, X: c.expr(x.X)}
	case *syntax.Narrow:
		return &syntax.Narrow{Typed: x.Typed, X: c.expr(x.X)}
	case *inline:
		made := &inline{Typed: x.Typed, name: x.name, args: c.exprs(x.args)}
		for _, p := range x.params {
			made.params = append(made.params, c.local(p))
		}
		made.body = c.stmts(x.body)
		return made
	case *syntax.Call:
		call := *x
		call.Args = c.exprs(x.Args)
		if _, literal := putLiteral(&call); literal {
			return &call
		}
		if c.fresh || x.Func == nil || !c.l.worth(x.Func) { // 写している中身は、もう展開してある
			return &call
		}
		return c.embed(&call)
	}
	return x // 定数など、変わらないもの
}

// fold は、定数どうしの計算を先に済ませる。あふれる計算は、実行時エラーにするため、そのまま残す。
func fold(x *syntax.Binary) syntax.Expr {
	a, ok := constant(x.X)
	b, ok2 := constant(x.Y)
	if !ok || !ok2 {
		return x
	}
	p, q := big.NewInt(a), big.NewInt(b)
	switch x.Op {
	case "+":
		p.Add(p, q)
	case "-":
		p.Sub(p, q)
	case "*":
		p.Mul(p, q)
	case "&":
		p.And(p, q)
	case "|":
		p.Or(p, q)
	default:
		return x
	}
	if !p.IsInt64() {
		return x
	}
	return &syntax.IntLit{Typed: x.Typed, Value: p.Int64()}
}

// embed は、呼び出しを、関数の本体の写しに置き換える。
func (c *copier) embed(call *syntax.Call) syntax.Expr {
	in := &inline{Typed: call.Typed, name: call.Name}
	inner := &copier{l: c.l, locals: map[*syntax.Local]syntax.Expr{}, fresh: true}
	for i, p := range call.Func.ParamLocals {
		switch arg := call.Args[i].(type) {
		case *syntax.Name:
			// 変数や定数は、写さずにそのまま使える。グローバル変数は、途中で変わるかもしれない。
			if arg.Global == nil && !p.Mut {
				inner.locals[p] = arg
				continue
			}
		case *syntax.IntLit, *syntax.BoolLit, *syntax.StringLit:
			if !p.Mut {
				inner.locals[p] = arg
				continue
			}
		}
		in.params = append(in.params, inner.local(p))
		in.args = append(in.args, call.Args[i])
	}
	in.body = inner.stmts(call.Func.Body)
	return in
}

// ---- レジスタの割り当て ----

// span は、変数が必要な期間。
type span struct{ from, to int }

func (a span) overlaps(b span) bool { return a.from <= b.to && b.from <= a.to }

// timeline は、関数の中を実行の順にたどり、変数の期間を調べる。
type timeline struct {
	now   int
	spans map[*syntax.Local]*span
	order []*syntax.Local
	calls []int // 関数を呼び、引数用のレジスタが壊れる時点
	loops int
	temps map[syntax.Expr]*syntax.Local // 作りかけの構造体やリストを指す変数
}

func (t *timeline) touch(l *syntax.Local) {
	s := t.spans[l]
	if s == nil {
		s = &span{t.now, t.now}
		t.spans[l] = s
		t.order = append(t.order, l)
	}
	s.to = max(s.to, t.now)
	l.Weight += 1 << min(3*t.loops, 12)
}

// again は、式を最後まで計算した時点でも、中の変数がまだ必要だとする。
// 右を計算した後で左の変数を読む、といった順番の違いを吸収するため。
func (t *timeline) again(list []syntax.Expr) {
	t.now++
	for _, x := range list {
		walkExpr(x, func(x syntax.Expr) {
			if n, ok := x.(*syntax.Name); ok && n.Local != nil {
				t.spans[n.Local].to = max(t.spans[n.Local].to, t.now)
			}
			if l := t.temps[x]; l != nil {
				t.spans[l].to = max(t.spans[l].to, t.now)
			}
		})
	}
}

func (t *timeline) call() {
	t.now++
	t.calls = append(t.calls, t.now)
	t.now++
}

// quiet は、引数用のレジスタを壊さない組み込み関数。
var quiet = map[string]bool{
	"load8": true, "load16": true, "load32": true, "load64": true, "store8": true, "store16": true, "store32": true, "store64": true,
	"wrap_mul": true, "wrap_add": true, "wrap_sub": true, "shift_right": true, "shift_left": true, "swap32": true, "high_bit": true, "low_bit": true,
	"make_str": true, "str_ptr": true, "at": true, "address": true, "throw": true, "panic": true, "fail_with": true,
	"alloc": true, "uninit": true, "worker_entry": true, syntax.CallElseFail: true, syntax.CallOr: true,
}

func (t *timeline) expr(x syntax.Expr) {
	t.now++
	switch x := x.(type) {
	case *syntax.Name:
		if x.Local != nil {
			t.touch(x.Local)
		}
	case *inline:
		for i, a := range x.args {
			t.expr(a)
			t.now++
			t.touch(x.params[i])
		}
		t.stmts(x.body)
	case *syntax.Call:
		for _, a := range x.Args {
			t.expr(a)
		}
		t.again(x.Args)
		if _, literal := putLiteral(x); !literal && (x.Func != nil || !quiet[x.Name]) {
			t.call()
		}
	case *syntax.Record, *syntax.ListLit:
		if t.temps[x] == nil {
			t.temps[x] = &syntax.Local{Name: "作りかけ", Type: syntax.Int}
		}
		t.touch(t.temps[x])
		for _, v := range children(x) {
			t.expr(v)
			t.now++
			t.touch(t.temps[x])
		}
		t.again(children(x))
		t.touch(t.temps[x])
	default:
		list := children(x)
		for _, c := range list {
			t.expr(c)
		}
		t.again(list)
		if _, ok := x.(*syntax.Clone); ok {
			t.call()
		}
		if b, ok := x.(*syntax.Binary); ok && b.X.ExprType() == syntax.Str {
			t.call()
		}
	}
}

func (t *timeline) stmts(list []syntax.Stmt) {
	for _, stmt := range list {
		t.now++
		switch s := stmt.(type) {
		case *syntax.CallStmt:
			t.expr(s.Call)
		case *syntax.Let:
			t.expr(s.Value)
			t.now++
			t.touch(s.Local)
		case *syntax.Assign:
			t.expr(s.Target)
			t.expr(s.Value)
			t.again([]syntax.Expr{s.Target, s.Value})
		case *syntax.If:
			t.expr(s.Cond)
			t.stmts(s.Then)
			t.stmts(s.Else)
		case *syntax.While:
			start := t.now
			t.loops++
			t.expr(s.Cond) // 条件は、入る前と、1 周の最後の 2 か所に置かれる
			t.stmts(s.Body)
			t.stmts(s.Next)
			t.expr(s.Cond)
			t.loops--
			t.now++
			// ループの前からある変数は、次の周でも使うので、最後まで必要。
			for _, l := range t.order {
				if sp := t.spans[l]; sp.from <= start && sp.to > start {
					sp.to = t.now
				}
			}
		case *syntax.Return:
			if s.Value != nil {
				t.expr(s.Value)
			}
		}
	}
}

// allocate は、変数の置き場所をレジスタに決める。入りきらないものは決めない。
func (g *gen) allocate(fn *syntax.Func, params int) {
	for _, l := range append(append([]*syntax.Local{}, fn.ParamLocals...), fn.Locals...) {
		l.Weight = 0
	}
	t := &timeline{spans: map[*syntax.Local]*span{}, temps: map[syntax.Expr]*syntax.Local{}}
	arrival := map[*syntax.Local][]string{} // 引数が届くレジスタ
	word := 0
	for _, l := range fn.ParamLocals {
		t.spans[l] = &span{0, 0}
		t.order = append(t.order, l)
		if n := l.Type.Words(); params <= len(argRegs) {
			arrival[l] = argRegs[word : word+n : word+n]
			word += n
		}
	}
	t.stmts(fn.Body)
	g.temps = t.temps
	g.locals = t.order

	busy := map[string][]span{}
	free := func(reg string, s span) bool {
		for _, b := range busy[reg] {
			if b.overlaps(s) {
				return false
			}
		}
		return true
	}
	order := append([]*syntax.Local{}, t.order...)
	sort.SliceStable(order, func(i, j int) bool { return order[i].Weight > order[j].Weight })
	for _, l := range order {
		s, n := *t.spans[l], l.Type.Words()
		if n == 0 {
			continue
		}
		calm := true // 期間の中で、関数を呼ばないか
		for _, c := range t.calls {
			calm = calm && !(s.from < c && c < s.to)
		}
		var choices []string
		own, isParam := arrival[l]
		if calm && isParam {
			ok := true
			for _, reg := range own {
				ok = ok && free(reg, s)
			}
			if ok {
				choices = own
			}
		}
		if choices == nil {
			var list []string
			if calm && !(isParam || s.from == 0) {
				for i := len(argRegs) - 1; i >= 0; i-- {
					list = append(list, argRegs[i])
				}
			}
			if l.Weight >= 2 {
				list = append(list, saved...)
			}
			for _, reg := range list {
				if len(choices) < n && free(reg, s) {
					choices = append(choices, reg)
				}
			}
			if len(choices) < n {
				continue
			}
		}
		for _, reg := range choices {
			busy[reg] = append(busy[reg], s)
		}
		g.locs[l] = choices[:n:n]
	}
}
