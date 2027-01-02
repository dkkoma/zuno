// Package check は、文法としては正しいが意味が通らないプログラムを見つける。
// 同時に、式の型と、名前が何を指すかを構文木に書き込む。
package check

import (
	"math"
	"strconv"
	"strings"

	"zuno/internal/syntax"
)

type builtin struct {
	params []*syntax.Type
	result *syntax.Type
}

// sysBuiltins は、ランタイムだけが使える低水準の関数。
// 場所 (ポインタ) は i64 で表す。間違えるとメモリを壊すので、アプリには見せない。
var sysBuiltins = map[string]builtin{
	"syscall": {ints(7), syntax.Int},
	"load8":   {ints(1), syntax.Int},
	"load16":  {ints(1), syntax.Int},
	"load32":  {ints(1), syntax.Int},
	"load64":  {ints(1), syntax.Int},
	"store8":  {ints(2), syntax.Void},
	"store16": {ints(2), syntax.Void},
	"store32": {ints(2), syntax.Void},
	"store64": {ints(2), syntax.Void},
	"copy":    {ints(3), syntax.Void}, // 先, 元, 長さ
	"alloc":   {ints(1), syntax.Int},

	// あふれを調べない計算。ハッシュや、複数の値を 1 つの整数に詰めた計算に使う。
	"wrap_mul":    {ints(2), syntax.Int},
	"wrap_add":    {ints(2), syntax.Int},
	"wrap_sub":    {ints(2), syntax.Int},
	"shift_right": {ints(2), syntax.Int}, // 幅は定数だけ
	"shift_left":  {ints(2), syntax.Int}, // 下から 0 を入れる。幅は 0 から 63
	"swap32":      {ints(1), syntax.Int}, // 下の 4 バイトの順番を逆にする
	"high_bit":    {ints(1), syntax.Int}, // 一番上の 1 の位置。0 を渡してはいけない
	"low_bit":     {ints(1), syntax.Int}, // 一番下の 1 の位置。0 を渡してはいけない

	// SIMD で 16 バイトずつ調べるもの。見つけた場所を返す。
	"scan_json":  {ints(1), syntax.Int}, // 文字列の中で特別な文字か、ASCII 以外
	"scan_name":  {ints(1), syntax.Int}, // 空白、制御文字、コロン
	"scan_path":  {ints(1), syntax.Int}, // 空白、制御文字、?
	"scan_line":  {ints(1), syntax.Int}, // 制御文字
	"copy_plain": {ints(3), syntax.Int}, // JSON で変換のいらない分だけコピーし、長さを返す

	"call_clock": {ints(3), syntax.Int},  // 関数の番地, 時計の種類, 結果の場所。OS が用意した関数 (vDSO) を呼ぶ
	"hex":        {ints(3), syntax.Void}, // 先, 元, 元の長さ。16 進の小文字にする。長さ 8 なら、先と元が同じでもよい

	"cpu_has_sha": {nil, syntax.Bool},     // CPU に SHA-256 専用の命令があるか
	"swap_words":  {ints(2), syntax.Void}, // 先, 元。4 バイトの整数 8 個の、バイトの順番を逆にする
	"unbase64":    {ints(2), syntax.Bool}, // 先, 元。base64 の 64 文字を 48 バイトに戻す。使えない文字があれば true
	"sha_block":   {ints(3), syntax.Void}, // SHA-256 に 64 バイトを混ぜ込む。状態, データ, 定数

	"make_str": {ints(2), syntax.Str}, // 場所, 長さ
	"str_ptr":  {[]*syntax.Type{syntax.Str}, syntax.Int},

	"switch_stack": {ints(2), syntax.Void},                    // 今の rsp の退避先, 新しい rsp
	"worker_entry": {nil, syntax.Int},                         // rt_worker_main の番地
	"fail_with":    {[]*syntax.Type{syntax.Str}, syntax.Void}, // 名前を実行時に決める throw
	"try_call":     {ints(1), syntax.Bool},                    // rt_call(i) を呼ぶ。失敗したら true
	"throw":        {[]*syntax.Type{syntax.Str}, syntax.Void},
	"panic":        {[]*syntax.Type{syntax.Str}, syntax.Void},
}

func ints(n int) []*syntax.Type {
	list := make([]*syntax.Type, n)
	for i := range list {
		list[i] = syntax.Int
	}
	return list
}

type checker struct {
	file    *syntax.File
	funcs   map[string]*syntax.Func
	types   map[string]*syntax.Type
	tables  map[string]*syntax.Table
	consts  map[string]*syntax.Const
	globals map[string]*syntax.Global

	fn     *syntax.Func
	scopes []map[string]*syntax.Local // 内側の { } ほど後ろ
	loops  int                        // 今いるループの深さ
	frozen []path                     // 今 for で回しているリスト。中では変更できない

	values
}

// File は構文木を検査し、最初に見つけた誤りを返す。なければ、api ごとの仕事の量の上限を返す。
func File(file *syntax.File) ([]Cost, error) {
	c := &checker{
		file:    file,
		funcs:   map[string]*syntax.Func{},
		types:   map[string]*syntax.Type{"i64": syntax.Int, "i32": syntax.I32, "bool": syntax.Bool, "str": syntax.Str, "id": syntax.ID, "Instant": syntax.Instant, "GameDay": syntax.GameDay},
		tables:  map[string]*syntax.Table{},
		consts:  map[string]*syntax.Const{},
		globals: map[string]*syntax.Global{},
	}
	if err := c.declare(); err != nil {
		return nil, err
	}
	for _, fn := range file.Funcs {
		if err := c.funcBody(fn); err != nil {
			return nil, err
		}
		if err := c.skipped(fn); err != nil {
			return nil, err
		}
	}
	if err := c.noRecursion(); err != nil {
		return nil, err
	}
	c.dropClones()
	for _, fn := range file.Funcs {
		fn.Body = c.batch(fn.Body)
	}
	return c.order()
}

// declare は、定義された名前を全て登録する。使う場所より後ろで定義してもよい。
func (c *checker) declare() error {
	for _, s := range c.file.Structs {
		if c.types[s.Name] != nil {
			return syntax.Errorf(s.Pos, "型 %s は既にあります", s.Name)
		}
		c.types[s.Name] = &syntax.Type{Name: s.Name, Struct: s}
	}
	for _, s := range c.file.Structs {
		seen := map[string]bool{}
		for _, f := range s.Fields {
			var err error
			if f.Type, err = c.resolve(f.Expr); err != nil {
				return err
			}
			if seen[f.Name] {
				return syntax.Errorf(f.Pos, "項目 %s が 2 回あります", f.Name)
			}
			seen[f.Name] = true
			f.Offset = s.Size
			s.Size += f.Type.Words() * 8
		}
	}
	for _, s := range c.file.Structs {
		if contains(c.types[s.Name], s, map[*syntax.Struct]bool{}) {
			return syntax.Errorf(s.Pos, "%s は自分自身を含んでいます。最大の大きさが決まらないため使えません", s.Name)
		}
	}
	for _, t := range c.file.Tables {
		c.tables[t.Name] = t
	}
	for _, k := range c.file.Consts {
		if c.consts[k.Name] != nil {
			return syntax.Errorf(k.Pos, "定数 %s は既にあります", k.Name)
		}
		c.consts[k.Name] = k
	}
	for _, g := range c.file.Globals {
		var err error
		if g.Type, err = c.resolve(g.Expr); err != nil {
			return err
		}
		c.globals[g.Name] = g
	}
	for _, fn := range c.file.Funcs {
		if _, ok := sysBuiltins[fn.Name]; ok || fn.Name == "print" {
			return syntax.Errorf(fn.Pos, "%s は組み込み関数なので定義できません", fn.Name)
		}
		if other := c.funcs[fn.Name]; other != nil {
			if fn.Sys && !other.Sys { // ランタイムは後から加わる
				return syntax.Errorf(other.Pos, "%s は組み込み関数なので定義できません", fn.Name)
			}
			return syntax.Errorf(fn.Pos, "関数 %s が 2 回定義されています", fn.Name)
		}
		c.funcs[fn.Name] = fn
		for _, p := range fn.Params {
			typ, err := c.resolve(p.Expr)
			if err != nil {
				return err
			}
			for _, other := range fn.ParamLocals {
				if other.Name == p.Name {
					return syntax.Errorf(p.Pos, "引数 %s が 2 回あります", p.Name)
				}
			}
			if c.consts[p.Name] != nil {
				return syntax.Errorf(p.Pos, "%s は定数の名前です", p.Name)
			}
			fn.ParamLocals = append(fn.ParamLocals, &syntax.Local{Name: p.Name, Type: typ, Mut: p.Mut})
		}
		fn.ResultType = syntax.Void
		if fn.Result != nil {
			var err error
			if fn.ResultType, err = c.resolve(fn.Result); err != nil {
				return err
			}
		}
	}
	main := c.funcs["main"]
	if main == nil {
		pos := syntax.Pos{Line: 1, Col: 1}
		if len(c.file.Funcs) > 0 {
			pos.File = c.file.Funcs[0].File
		}
		return syntax.Errorf(pos, "main 関数がありません")
	}
	if len(main.Params) > 0 || main.Result != nil {
		return syntax.Errorf(main.Pos, "main に引数や戻り値は付けられません")
	}
	return nil
}

// contains は、型 t の中に構造体 s が含まれるかを調べる。
func contains(t *syntax.Type, s *syntax.Struct, seen map[*syntax.Struct]bool) bool {
	if t.Elem != nil {
		return t.Elem.Struct == s || contains(t.Elem, s, seen)
	}
	if t.Struct == nil || seen[t.Struct] {
		return false
	}
	seen[t.Struct] = true
	for _, f := range t.Struct.Fields {
		if f.Type.Struct == s || contains(f.Type, s, seen) {
			return true
		}
	}
	return false
}

// resolve は、書かれた型を実際の型に変える。
func (c *checker) resolve(t *syntax.TypeExpr) (*syntax.Type, error) {
	if t.Elem != nil {
		elem, err := c.resolve(t.Elem)
		if err != nil {
			return nil, err
		}
		return &syntax.Type{Name: t.String(), Elem: elem, Cap: t.Cap}, nil
	}
	if t.Name == "" {
		return nil, syntax.Errorf(t.Pos, "ここでは struct で名前を付けた型が必要です")
	}
	typ := c.types[t.Name]
	if typ == nil {
		return nil, syntax.Errorf(t.Pos, "型 %s はありません", t.Name)
	}
	if !t.Opt {
		return typ, nil
	}
	name := t.Name + "?"
	if c.types[name] == nil {
		box := &syntax.Struct{Name: name, Fields: []*syntax.Field{{Name: "value", Type: typ}}, Size: typ.Words() * 8}
		c.types[name] = &syntax.Type{Name: name, Opt: typ, Box: &syntax.Type{Name: name, Struct: box}}
	}
	return c.types[name], nil
}

func (c *checker) funcBody(fn *syntax.Func) error {
	c.fn = fn
	params := map[string]*syntax.Local{}
	for _, p := range fn.ParamLocals {
		params[p.Name] = p
	}
	c.scopes = []map[string]*syntax.Local{params}
	if err := c.block(&fn.Body); err != nil {
		return err
	}
	if fn.ResultType != syntax.Void && !terminates(fn.Body) {
		return syntax.Errorf(fn.Pos, "return しないまま終わる場合があります。%s を返す必要があります", fn.ResultType)
	}
	return nil
}

// terminates は、文の並びの最後まで処理が進むことがないかを調べる。
func terminates(stmts []syntax.Stmt) bool {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *syntax.Return, *syntax.Fail:
			return true
		case *syntax.CallStmt:
			if name := s.Call.(*syntax.Call).Name; name == "throw" || name == "panic" || name == "fail_with" {
				return true
			}
		case *syntax.If:
			if terminates(s.Then) && terminates(s.Else) {
				return true
			}
		case *syntax.While:
			if cond, ok := s.Cond.(*syntax.BoolLit); ok && cond.Value && !hasBreak(s.Body) {
				return true
			}
		}
	}
	return false
}

// hasBreak は、このループを抜ける break があるかを調べる。内側のループの break は数えない。
func hasBreak(stmts []syntax.Stmt) bool {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *syntax.Break:
			return true
		case *syntax.If:
			if hasBreak(s.Then) || hasBreak(s.Else) {
				return true
			}
		}
	}
	return false
}

// block は { } の中を検査する。中で作った変数は、抜けると見えなくなる。
func (c *checker) block(stmts *[]syntax.Stmt) error {
	c.scopes = append(c.scopes, map[string]*syntax.Local{})
	var out []syntax.Stmt
	for _, stmt := range *stmts {
		if loop, ok := stmt.(*syntax.For); ok {
			list, err := c.forLoop(loop)
			if err != nil {
				return err
			}
			out = append(out, list...)
			continue
		}
		if err := c.stmt(stmt); err != nil {
			return err
		}
		out = append(out, stmt)
	}
	*stmts = out
	c.scopes = c.scopes[:len(c.scopes)-1]
	return nil
}

func (c *checker) lookup(name string) *syntax.Local {
	for _, scope := range c.scopes {
		if local := scope[name]; local != nil {
			return local
		}
	}
	return nil
}

func (c *checker) stmt(stmt syntax.Stmt) error {
	switch s := stmt.(type) {
	case *syntax.CallStmt:
		_, err := c.expr(&s.Call, nil)
		return err

	case *syntax.Let:
		var typ *syntax.Type
		var err error
		if s.Expr != nil {
			if typ, err = c.resolve(s.Expr); err == nil {
				err = c.want(&s.Value, typ)
			}
		} else {
			typ, err = c.expr(&s.Value, nil)
		}
		if err != nil {
			return err
		}
		if typ == syntax.Void {
			return syntax.Errorf(s.Value.Position(), "値を返さない関数です")
		}
		if c.lookup(s.Name) != nil || c.consts[s.Name] != nil {
			return syntax.Errorf(s.Pos, "変数 %s は既にあります", s.Name)
		}
		owned, err := c.keep(&s.Value, s.Mut)
		if err != nil {
			return err
		}
		s.Local = &syntax.Local{Name: s.Name, Type: typ, Mut: s.Mut, Owned: owned}
		if call, ok := s.Value.(*syntax.Call); ok {
			s.Local.Direct = call.Form == syntax.FormDirect
		}
		c.fn.Locals = append(c.fn.Locals, s.Local)
		c.scopes[len(c.scopes)-1][s.Name] = s.Local
		return nil

	case *syntax.Assign:
		if _, err := c.expr(&s.Target, nil); err != nil {
			return err
		}
		if err := c.mutable(s.Target); err != nil {
			return err
		}
		if t, ok := s.Target.(*syntax.Select); ok && t.Field.Key && !c.fn.Sys {
			return syntax.Errorf(t.Pos, "key の項目 %s は変更できません", t.Name)
		}
		c.changed(s.Target)
		if err := c.want(&s.Value, s.Target.ExprType()); err != nil {
			return err
		}
		_, err := c.keep(&s.Value, true)
		return err

	case *syntax.If:
		if err := c.want(&s.Cond, syntax.Bool); err != nil {
			return err
		}
		if err := c.block(&s.Then); err != nil {
			return err
		}
		return c.block(&s.Else)

	case *syntax.While:
		c.loops++
		defer func() { c.loops-- }()
		if err := c.want(&s.Cond, syntax.Bool); err != nil {
			return err
		}
		return c.block(&s.Body)

	case *syntax.Break, *syntax.Continue:
		if c.loops == 0 {
			return syntax.Errorf(stmt.Position(), "break と continue は for の中だけで使えます")
		}
		return nil

	case *syntax.Return:
		if s.Value == nil {
			if c.fn.ResultType != syntax.Void {
				return syntax.Errorf(s.Pos, "%s を返す必要があります", c.fn.ResultType)
			}
			return nil
		}
		if c.fn.ResultType == syntax.Void {
			return syntax.Errorf(s.Value.Position(), "この関数は値を返せません。-> で戻り値の型を書きます")
		}
		c.returning = s.Value
		defer func() { c.returning = nil }()
		if err := c.want(&s.Value, c.fn.ResultType); err != nil {
			return err
		}
		if !c.isRow(s.Value.ExprType()) { // lock した行は、関数から返しても同じ行のまま
			c.clone(&s.Value)
		}
		return nil

	case *syntax.Fail:
		if len(c.file.APIs) == 0 {
			return syntax.Errorf(s.Pos, "fail は api のあるプログラムでだけ使えます")
		}
		return nil
	}
	panic("check: 未対応の文")
}

// mutable は、変更してよいものかを確かめる。a.b[i] なら a を調べる。
func (c *checker) mutable(target syntax.Expr) error {
	if err := c.notFrozen(target); err != nil {
		return err
	}
	for x := target; ; {
		switch t := x.(type) {
		case *syntax.Record, *syntax.ListLit, *syntax.Call:
			if x != target {
				return nil // その場で作った値
			}
		case *syntax.Select:
			if t.Field == nil {
				return syntax.Errorf(t.Pos, ".len は変更できません")
			}
			x = t.X
			continue
		case *syntax.Index:
			if t.X.ExprType() == syntax.Str {
				return syntax.Errorf(t.Pos, "文字列の中身は変更できません")
			}
			x = t.X
			continue
		case *syntax.Name:
			if t.Global != nil || t.Local != nil && t.Local.Mut {
				return nil
			}
			if t.Const != nil {
				return syntax.Errorf(t.Pos, "定数 %s は変更できません", t.Name)
			}
			return syntax.Errorf(t.Pos, "変数 %s は変更できません。変更するなら mut を付けます", t.Name)
		}
		return syntax.Errorf(target.Position(), "ここには代入できません")
	}
}

// want は、式の型が typ であることを確かめる。i32 と i64 の変換もここで行う。
func (c *checker) want(x *syntax.Expr, typ *syntax.Type) error {
	if typ.Opt != nil {
		return c.wantOptional(x, typ)
	}
	got, err := c.expr(x, typ)
	if err != nil {
		return err
	}
	return c.convert(x, got, typ)
}

// wantOptional は、typ が i64? のような型のとき。値があれば、箱に入れる。
func (c *checker) wantOptional(x *syntax.Expr, typ *syntax.Type) error {
	pos := (*x).Position()
	if c.isNone(*x) {
		*x = &syntax.IntLit{Typed: syntax.Typed{Pos: pos, Type: typ}}
		return nil
	}
	got, err := c.expr(x, typ.Opt)
	if err != nil || got == typ {
		return err
	}
	if err := c.convert(x, got, typ.Opt); err != nil {
		return err
	}
	box := &syntax.Record{Typed: syntax.Typed{Pos: pos, Type: typ.Box}, Names: []string{"value"}, Values: []syntax.Expr{*x}}
	c.clone(&box.Values[0])
	*x = box
	return nil
}

// isNone は、値がないことを表す none か。
func (c *checker) isNone(x syntax.Expr) bool {
	n, ok := x.(*syntax.Name)
	return ok && n.Name == "none" && c.lookup("none") == nil
}

// convert は、型 got の式を、typ が必要な場所で使えるようにする。
func (c *checker) convert(x *syntax.Expr, got, typ *syntax.Type) error {
	if syntax.Same(got, typ) || got == syntax.I32 && typ == syntax.Int {
		return nil // i32 は必ず i64 に収まる
	}
	if c.fn.Sys && isTime(got, true) && isTime(typ, true) {
		return nil // ランタイムは、時刻を整数として計算する
	}
	if c.fn.Sys && got.Text() && typ.Text() {
		return nil // id の中身を作るのは、ランタイムだけ
	}
	if typ == syntax.ID && got == syntax.Int {
		if n, ok := constant(*x); ok {
			if n < 0 {
				return syntax.Errorf((*x).Position(), "id は 0 以上です")
			}
			*x = &syntax.StringLit{Typed: syntax.Typed{Pos: (*x).Position(), Type: syntax.ID}, Value: strconv.FormatInt(n, 10)}
			return nil
		}
	}
	if typ == syntax.ID && (got == syntax.Int || got == syntax.I32) {
		return syntax.Errorf((*x).Position(), "id が必要ですが、%s です。計算した数は id にできません。元の型を id にします", got)
	}
	if got == syntax.ID && (typ == syntax.Int || typ == syntax.I32) {
		return syntax.Errorf((*x).Position(), "%s が必要ですが、id です。id は計算できません。ID を入れる項目や引数なら、型を id にします", typ)
	}
	if got == syntax.Int && typ == syntax.I32 {
		if lit, ok := (*x).(*syntax.IntLit); ok {
			if lit.Value < math.MinInt32 || lit.Value > math.MaxInt32 {
				return syntax.Errorf(lit.Pos, "%d は i32 の範囲を超えています", lit.Value)
			}
			return nil
		}
		*x = &syntax.Narrow{Typed: syntax.Typed{Pos: (*x).Position(), Type: syntax.I32}, X: *x}
		return nil
	}
	if got.Opt == typ {
		return syntax.Errorf((*x).Position(), "%s が必要ですが、値がないかもしれない %s です。x.or(値) か、let v = x else fail 名前 で取り出します", typ, got)
	}
	return syntax.Errorf((*x).Position(), "%s が必要ですが、%s です", typ, got)
}

// constant は、直接書いた数か定数なら、その値を返す。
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

// expr は式の型を決めて、構文木に書き込む。
// hint は期待される型。{ } や [ ] の型を決めるのに使う。なければ nil。
func (c *checker) expr(expr *syntax.Expr, hint *syntax.Type) (*syntax.Type, error) {
	switch x := (*expr).(type) {
	case *syntax.IntLit:
		x.Type = syntax.Int
	case *syntax.BoolLit:
		x.Type = syntax.Bool
	case *syntax.StringLit:
		x.Type = syntax.Str

	case *syntax.Name:
		if x.Local = c.lookup(x.Name); x.Local != nil {
			x.Type = x.Local.Type
			x.Local.Weight += 1 << min(3*c.loops, 12)
		} else if x.Const = c.consts[x.Name]; x.Const != nil {
			x.Type = syntax.Int
		} else if x.Global = c.globals[x.Name]; x.Global != nil && c.fn.Sys {
			x.Type = x.Global.Type
		} else if x.Name == "none" {
			return nil, syntax.Errorf(x.Pos, "none の型が決まりません。let 名前: i64? = none のように書きます")
		} else {
			return nil, syntax.Errorf(x.Pos, "変数 %s はありません", x.Name)
		}

	case *syntax.Unary:
		x.Type = syntax.Int
		if x.Op == "!" {
			x.Type = syntax.Bool
		}
		if err := c.want(&x.X, x.Type); err != nil {
			return nil, err
		}

	case *syntax.Binary:
		err := c.binary(x)
		return x.Type, err

	case *syntax.Call:
		err := c.call(x, hint)
		return x.Type, err

	case *syntax.Select:
		typ, err := c.expr(&x.X, nil)
		if err != nil {
			return nil, err
		}
		if x.Name == "len" && (typ == syntax.Str || typ.Elem != nil) {
			x.Type = syntax.Int
			break
		}
		if typ.Struct != nil {
			for _, f := range typ.Struct.Fields {
				if f.Name == x.Name {
					x.Field, x.Type = f, f.Type
				}
			}
		}
		if x.Field == nil {
			return nil, syntax.Errorf(x.Pos, "%s に %s という項目はありません", typ, x.Name)
		}

	case *syntax.Index:
		typ, err := c.expr(&x.X, nil)
		if err != nil {
			return nil, err
		}
		switch {
		case typ == syntax.Str:
			x.Type = syntax.Int // 1 バイトを整数として読む
		case typ.Elem != nil:
			x.Type = typ.Elem
		default:
			return nil, syntax.Errorf(x.Pos, "%s に [ ] は使えません", typ)
		}
		if err := c.want(&x.I, syntax.Int); err != nil {
			return nil, err
		}

	case *syntax.Record:
		if hint == nil || hint.Struct == nil {
			return nil, syntax.Errorf(x.Pos, "{ } の型が決まりません。let 名前: 型 = のように書きます")
		}
		x.Type = hint
		if err := c.record(x); err != nil {
			return nil, err
		}

	case *syntax.ListLit:
		if hint == nil || hint.Elem == nil {
			return nil, syntax.Errorf(x.Pos, "[ ] の型が決まりません。let 名前: [型; ..上限] = のように書きます")
		}
		x.Type = hint
		if int64(len(x.Elems)) > hint.Cap {
			return nil, syntax.Errorf(x.Pos, "要素が %d 個ありますが、上限は %d 個です", len(x.Elems), hint.Cap)
		}
		for i := range x.Elems {
			if err := c.want(&x.Elems[i], hint.Elem); err != nil {
				return nil, err
			}
			c.clone(&x.Elems[i])
		}
	}
	return (*expr).ExprType(), nil
}

func (c *checker) record(x *syntax.Record) error {
	st := x.Type.Struct
	given := map[string]bool{}
	for i, name := range x.Names {
		var field *syntax.Field
		for _, f := range st.Fields {
			if f.Name == name {
				field = f
			}
		}
		if field == nil {
			return syntax.Errorf(x.Values[i].Position(), "%s に %s という項目はありません", st.Name, name)
		}
		if given[name] {
			return syntax.Errorf(x.Values[i].Position(), "項目 %s が 2 回あります", name)
		}
		given[name] = true
		if err := c.want(&x.Values[i], field.Type); err != nil {
			return err
		}
		c.clone(&x.Values[i])
	}
	for _, f := range st.Fields {
		if !given[f.Name] {
			return syntax.Errorf(x.Pos, "項目 %s がありません", f.Name)
		}
	}
	return nil
}

func (c *checker) binary(x *syntax.Binary) error {
	operand := syntax.Int
	x.Type = syntax.Bool
	if x.Op == "&&" || x.Op == "||" {
		if err := c.want(&x.X, syntax.Bool); err != nil {
			return err
		}
		return c.want(&x.Y, syntax.Bool)
	}
	left, err := c.expr(&x.X, nil)
	if err != nil {
		return err
	}
	if left.Opt != nil {
		if x.Op != "==" && x.Op != "!=" || !c.isNone(x.Y) {
			return syntax.Errorf(x.Pos, "%s を比べられるのは none だけです。値を比べるなら、x.or(値) か、let v = x else fail 名前 で取り出します", left)
		}
		x.Y = &syntax.IntLit{Typed: syntax.Typed{Pos: x.Y.Position(), Type: left}}
		return nil
	}
	if isTime(left, false) {
		return c.timeBinary(x, left)
	}
	if left == syntax.ID {
		if x.Op != "==" && x.Op != "!=" {
			return syntax.Errorf(x.Pos, "id に %s は使えません。できるのは == と != だけです", x.Op)
		}
		return c.want(&x.Y, left)
	}
	switch x.Op {
	case "==", "!=", "+":
		// 左の型に合わせる。文字列は比較と連結ができる。
		if left == syntax.Str || left == syntax.Bool && x.Op != "+" {
			operand = left
		} else if left != syntax.Int && left != syntax.I32 {
			return syntax.Errorf(x.Pos, "%s に %s は使えません", left, x.Op)
		}
		if x.Op == "+" {
			x.Type = operand
		}
		return c.want(&x.Y, operand)
	case "<", "<=", ">", ">=":
	default:
		x.Type = syntax.Int
	}
	if left != syntax.Int && left != syntax.I32 {
		return syntax.Errorf(x.X.Position(), "%s が必要ですが、%s です", operand, left)
	}
	return c.want(&x.Y, operand)
}

func (c *checker) call(x *syntax.Call, hint *syntax.Type) error {
	count := func(want int) error {
		got := len(x.Args)
		if x.Method {
			want, got = want-1, got-1
		}
		if got != want {
			return syntax.Errorf(x.Pos, "%s の引数は %d 個ですが、%d 個渡されています", x.Name, want, got)
		}
		return nil
	}

	if x.Method {
		if n, ok := x.Args[0].(*syntax.Name); ok && c.lookup(n.Name) == nil && c.tables[n.Name] != nil {
			return c.tableCall(x, c.tables[n.Name], hint)
		}
		if x.Else != "" {
			return syntax.Errorf(x.Pos, "else fail を付けられるのは、テーブルの操作だけです")
		}
		typ, err := c.expr(&x.Args[0], nil)
		if err != nil {
			return err
		}
		if x.Name == "or" && typ.Opt != nil {
			if err := count(2); err != nil {
				return err
			}
			if err := c.want(&x.Args[1], typ.Opt); err != nil {
				return err
			}
			c.clone(&x.Args[1])
			x.Name, x.Method, x.Type = syntax.CallOr, false, typ.Opt
			return nil
		}
		if x.Name != "push" || typ.Elem == nil {
			return syntax.Errorf(x.Pos, "%s に %s() はありません", typ, x.Name)
		}
		if err := count(2); err != nil {
			return err
		}
		x.Type = syntax.Void
		if err := c.mutable(x.Args[0]); err != nil {
			return err
		}
		c.changedType(typ)
		if err := c.want(&x.Args[1], typ.Elem); err != nil {
			return err
		}
		c.clone(&x.Args[1])
		return nil
	}

	if x.Name == syntax.CallElseFail {
		typ, err := c.expr(&x.Args[0], nil)
		if err != nil {
			return err
		}
		if typ.Opt == nil {
			return syntax.Errorf(x.Pos, "%s にはいつも値があるので、else fail は付けられません", typ)
		}
		if len(c.file.APIs) == 0 {
			return syntax.Errorf(x.Pos, "fail は api のあるプログラムでだけ使えます")
		}
		x.Type = typ.Opt
		return nil
	}

	if x.Name == "print" { // どの基本型でも受け取る
		if err := count(1); err != nil {
			return err
		}
		x.Type = syntax.Void
		typ, err := c.expr(&x.Args[0], nil)
		if err == nil && (typ.Struct != nil || typ.Elem != nil || typ.Opt != nil || typ == syntax.Void) {
			err = syntax.Errorf(x.Args[0].Position(), "%s は print できません", typ)
		}
		return err
	}

	if c.fn.Sys {
		switch x.Name {
		case "uninit": // 中身を決めずに場所だけ確保する
			x.Type = hint
			return count(0)
		case "address": // 構造体やリストの場所
			x.Type = syntax.Int
			if err := count(1); err != nil {
				return err
			}
			_, err := c.expr(&x.Args[0], nil)
			return err
		case "at": // 場所を構造体とみなす
			x.Type = hint
			if err := count(1); err != nil {
				return err
			}
			return c.want(&x.Args[0], syntax.Int)
		}
		if b, ok := sysBuiltins[x.Name]; ok {
			x.Type = b.result
			if err := count(len(b.params)); err != nil {
				return err
			}
			for i := range x.Args {
				if err := c.want(&x.Args[i], b.params[i]); err != nil {
					return err
				}
			}
			return nil
		}
	}

	if x.Event {
		fn := c.funcs["rt_event_"+x.Name]
		if fn == nil {
			return syntax.Errorf(x.Pos, "event %s はありません。log は、api のあるプログラムで、宣言した event だけを書けます", x.Name)
		}
		x.Func, x.Name, x.Type = fn, fn.Name, syntax.Void
		c.borrowing = true // すぐに書き出すので、複製はいらない
		defer func() { c.borrowing = false }()
		return c.want(&x.Args[0], fn.ParamLocals[0].Type)
	}

	x.Func = c.funcs[x.Name]
	if x.Func == nil || !c.fn.Sys && strings.HasPrefix(x.Name, "rt_") {
		return syntax.Errorf(x.Pos, "関数 %s は定義されていません", x.Name)
	}
	x.Type = x.Func.ResultType
	if err := count(len(x.Func.Params)); err != nil {
		return err
	}
	for i := range x.Args {
		param := x.Func.ParamLocals[i]
		if err := c.want(&x.Args[i], param.Type); err != nil {
			return err
		}
		// 構造体とリストは場所だけを渡すので、呼んだ先での変更が元にも及ぶ。
		if param.Mut && !c.fn.Sys && (param.Type.Struct != nil || param.Type.Elem != nil) {
			if err := c.mutable(x.Args[i]); err != nil {
				return err
			}
		}
	}
	return nil
}
