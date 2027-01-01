package syntax

import (
	"math"
	"strconv"
	"strings"
)

// 組み込み関数として扱う構文。名前に使えない文字を入れて、関数の名前と重ならないようにする。
const (
	CallElseFail = "else fail" // 値を取り出す。なければ失敗する
	CallOr       = ".or"       // 値を取り出す。なければ、2 つ目の引数を使う
)

type parser struct {
	toks   []token
	i      int
	sys    bool
	calls  map[string]bool
	table  bool // table の項目を読んでいるか
	master bool // master の項目を読んでいるか
	limits bool // 外から届く値の型を読んでいるか。str(20) や i32(0..) と書ける
}

// Parse はソースコードを構文木に変換する。sys はランタイムのコードかどうか。
func Parse(name, src string, sys bool) (*File, error) {
	toks, err := lex(name, src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks, sys: sys, calls: map[string]bool{}}
	file := &File{Calls: p.calls}
	for p.cur().kind != tokEOF {
		if err := p.topLevel(file); err != nil {
			return nil, err
		}
	}
	return file, nil
}

func (p *parser) cur() token { return p.toks[p.i] }

// accept は、次のトークンが kind のときだけ読み進める。
func (p *parser) accept(kind tokenKind) bool {
	if p.cur().kind != kind {
		return false
	}
	p.i++
	return true
}

// expect は、次のトークンが kind であることを確かめて読み進める。
func (p *parser) expect(kinds ...tokenKind) (tok token, err error) {
	for _, kind := range kinds {
		tok = p.cur()
		if !p.accept(kind) {
			return tok, Errorf(tok.pos, "%s が必要ですが、%s があります", kind, tok.kind)
		}
	}
	return tok, nil
}

// list は、カンマか改行で区切られた並びを、close まで読む。
func (p *parser) list(close tokenKind, item func() error) error {
	for first := true; !p.accept(close); first = false {
		if !first && !p.accept(",") && !p.cur().afterLine {
			return Errorf(p.cur().pos, "%s か %s が必要ですが、%s があります", tokenKind(","), close, p.cur().kind)
		}
		if p.accept(close) { // 最後の余分なカンマ
			return nil
		}
		if err := item(); err != nil {
			return err
		}
	}
	return nil
}

// newName は、定義する名前を読む。
func (p *parser) newName() (token, error) {
	tok, err := p.expect(tokIdent)
	if err == nil && !p.sys && strings.HasPrefix(strings.ToLower(tok.text), "rt_") {
		err = Errorf(tok.pos, "rt_ で始まる名前は、ランタイム用なので使えません")
	}
	return tok, err
}

func (p *parser) topLevel(file *File) error {
	tok := p.cur()
	p.i++
	// event や table は、項目や変数の名前にも使えるように、キーワードにはしない。
	if tok.kind == tokIdent && (tok.text == "event" || tok.text == "table" || tok.text == "master" || tok.text == "config") {
		tok.kind = tokenKind(tok.text)
	}
	switch tok.kind {
	case "fn":
		name, err := p.newName()
		if err != nil {
			return err
		}
		fn := &Func{Pos: name.pos, Name: name.text, Sys: p.sys}
		if fn.Params, fn.Result, err = p.signature(); err != nil {
			return err
		}
		fn.Body, err = p.block()
		file.Funcs = append(file.Funcs, fn)
		return err

	case "api":
		api := &API{Pos: tok.pos, Sys: p.sys}
		for p.accept("/") {
			part, err := p.expect(tokIdent)
			if err != nil {
				return err
			}
			api.Path += "/" + part.text
		}
		if api.Path == "" {
			return Errorf(p.cur().pos, "api の後には /path が必要です")
		}
		var err error
		p.limits = true
		api.Params, api.Result, err = p.signature()
		p.limits = false
		if err != nil {
			return err
		}
		if auth := p.cur(); auth.kind == tokIdent && auth.text == "auth" {
			p.i++
			name, err := p.newName()
			if err != nil {
				return err
			}
			api.Auth = &Field{Pos: name.pos, Name: name.text, Expr: &TypeExpr{Pos: name.pos, Name: "i64"}}
		}
		if once := p.cur(); once.kind == tokIdent && once.text == "idempotent" {
			p.i++
			if api.Auth == nil {
				return Errorf(once.pos, "idempotent には auth も必要です。誰の再送かを見分けるためです")
			}
			api.Once = true
		}
		api.Body, err = p.block()
		file.APIs = append(file.APIs, api)
		return err

	case "config":
		if file.Config != nil {
			return Errorf(tok.pos, "config は 1 つだけ書けます")
		}
		file.Config = &Config{Pos: tok.pos}
		return p.config(file.Config)

	case "struct", "event", "table", "master":
		name, err := p.newName()
		if err != nil {
			return err
		}
		if _, err := p.expect("{"); err != nil {
			return err
		}
		p.table, p.master, p.limits = tok.kind == "table", tok.kind == "master", tok.kind != "event"
		fields, err := p.fields("}")
		p.table, p.master, p.limits = false, false, false
		s := &Struct{Pos: name.pos, Name: name.text, Fields: fields}
		file.Structs = append(file.Structs, s)
		if (tok.kind == "table" || tok.kind == "master") && err == nil {
			table := &Table{Struct: s, Master: tok.kind == "master"}
			file.Tables = append(file.Tables, table)
			err = table.check()
		}
		if tok.kind == "event" {
			file.Events = append(file.Events, s)
		}
		return err

	case "const":
		name, err := p.newName()
		if err != nil {
			return err
		}
		if _, err := p.expect("="); err != nil {
			return err
		}
		value, err := p.unary()
		if err != nil {
			return err
		}
		lit, ok := value.(*IntLit)
		if !ok {
			return Errorf(value.Position(), "const に書けるのは整数だけです")
		}
		file.Consts = append(file.Consts, &Const{Pos: name.pos, Name: name.text, Value: lit.Value})
		return nil

	case "global":
		if !p.sys {
			return Errorf(tok.pos, "global はランタイム専用です")
		}
		name, err := p.expect(tokIdent)
		if err != nil {
			return err
		}
		if _, err := p.expect(":"); err != nil {
			return err
		}
		typ, err := p.typeExpr()
		file.Globals = append(file.Globals, &Global{Pos: name.pos, Name: name.text, Expr: typ})
		return err
	}
	return Errorf(tok.pos, "fn、api、struct、table、master、event、config、const のどれかが必要ですが、%s があります", tok.kind)
}

// signature は「(引数) -> 型」を読む。
func (p *parser) signature() (params []*Field, result *TypeExpr, err error) {
	if _, err = p.expect("("); err != nil {
		return
	}
	if params, err = p.fields(")"); err != nil {
		return
	}
	if p.accept("->") {
		result, err = p.typeExpr()
	}
	return
}

// fields は「名前: 型」の並びを読む。
func (p *parser) fields(close tokenKind) ([]*Field, error) {
	var fields []*Field
	err := p.list(close, func() error {
		mut := close == ")" && p.accept("mut")
		name, err := p.expect(tokIdent)
		if err != nil {
			return err
		}
		if _, err := p.expect(":"); err != nil {
			return err
		}
		typ, err := p.typeExpr()
		field := &Field{Pos: name.pos, Name: name.text, Mut: mut, Expr: typ}
		if key := p.cur(); (p.table || p.master) && err == nil && key.kind == tokIdent && key.text == "key" && !key.afterLine {
			p.i++
			field.Key = true
		} else if p.table && err == nil && key.kind == tokIdent && (key.text == "index" || key.text == "unique") && !key.afterLine {
			p.i++
			field.Index, field.Unique = true, key.text == "unique"
		}
		if ref := p.cur(); close == "}" && !p.table && err == nil && ref.kind == tokIdent && ref.text == "ref" && !ref.afterLine {
			p.i++
			target, err := p.expect(tokIdent)
			if err != nil {
				return err
			}
			field.Ref = &TypeExpr{Pos: target.pos, Name: target.text}
		}
		fields = append(fields, field)
		return err
	})
	return fields, err
}

// typeExpr は型を読む。後ろに ? を付けると、値がないことがある型になる。
func (p *parser) typeExpr() (*TypeExpr, error) {
	typ, err := p.plainType()
	if err != nil {
		return nil, err
	}
	if mark := p.cur(); p.accept("?") {
		if typ.Elem != nil {
			return nil, Errorf(mark.pos, "リストに ? は付けられません。空のリストを使います")
		}
		typ.Opt = true
	}
	return typ, nil
}

func (p *parser) plainType() (*TypeExpr, error) {
	tok := p.cur()
	p.i++
	typ := &TypeExpr{Pos: tok.pos}
	var err error
	switch tok.kind {
	case tokIdent:
		typ.Name = tok.text
		if p.limits && (typ.Name == "i32" || typ.Name == "i64") && p.accept("(") {
			return typ, p.numberRange(typ)
		}
		if p.limits && typ.Name == "str" && p.accept("(") { // str(40)
			size, err := p.expect(tokInt)
			if err != nil {
				return nil, err
			}
			typ.Cap, err = strconv.ParseInt(size.text, 0, 64)
			if err != nil || typ.Cap < 1 || typ.Cap > 16000 {
				return nil, Errorf(size.pos, "文字数の上限は 1 から 16000 までです")
			}
			_, err = p.expect(")")
			return typ, err
		}
		return typ, nil
	case "{":
		typ.Fields, err = p.fields("}")
		return typ, err
	case "[":
		if typ.Elem, err = p.typeExpr(); err != nil {
			return nil, err
		}
		if _, err = p.expect(";", ".."); err != nil {
			return nil, err
		}
		size, err := p.expect(tokInt)
		if err != nil {
			return nil, err
		}
		typ.Cap, err = strconv.ParseInt(size.text, 0, 64)
		if err != nil || typ.Cap < 1 || typ.Cap > 1<<16 {
			return nil, Errorf(size.pos, "リストの上限は 1 から 65536 までです")
		}
		_, err = p.expect("]")
		return typ, err
	}
	return nil, Errorf(tok.pos, "型が必要ですが、%s があります", tok.kind)
}

// numberRange は、i32(0..) や i32(1..10) の ( より後を読む。
func (p *parser) numberRange(typ *TypeExpr) error {
	typ.Range, typ.Min, typ.Max = true, math.MinInt64, math.MaxInt64
	if typ.Name == "i32" {
		typ.Min, typ.Max = math.MinInt32, math.MaxInt32
	}
	pos := p.cur().pos
	low, high := typ.Min, typ.Max
	side := func(to *int64, end tokenKind) error {
		if p.accept(end) {
			return nil
		}
		x, err := p.unary()
		if err != nil {
			return err
		}
		lit, ok := x.(*IntLit)
		if !ok {
			return Errorf(x.Position(), "範囲は 0..100 や 1.. のように、整数で書きます")
		}
		*to = lit.Value
		_, err = p.expect(end)
		return err
	}
	if err := side(&typ.Min, ".."); err != nil {
		return err
	}
	if err := side(&typ.Max, ")"); err != nil {
		return err
	}
	if typ.Min < low || typ.Max > high || typ.Min > typ.Max {
		return Errorf(pos, "%s の範囲として正しくありません", typ.Name)
	}
	return nil
}

// block は「{ 文... }」を読む。
func (p *parser) block() ([]Stmt, error) {
	if _, err := p.expect("{"); err != nil {
		return nil, err
	}
	var stmts []Stmt
	for !p.accept("}") {
		if len(stmts) > 0 && !p.cur().afterLine {
			return nil, Errorf(p.cur().pos, "文と文の間には改行が必要です")
		}
		stmt, err := p.stmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, stmt)
	}
	return stmts, nil
}

func (p *parser) stmt() (Stmt, error) {
	tok := p.cur()
	if tok.kind == tokIdent {
		if next := p.toks[p.i+1]; tok.text == "log" && next.kind == tokIdent && !next.afterLine {
			return p.logStmt()
		}
		return p.simpleStmt()
	}
	p.i++
	switch tok.kind {
	case "let":
		return p.let()
	case "if":
		return p.ifStmt(tok.pos)
	case "break":
		return &Break{tok.pos}, nil
	case "continue":
		return &Continue{tok.pos}, nil
	case "fail":
		name, err := p.expect(tokIdent)
		return &Fail{Pos: tok.pos, Name: name.text}, err
	case "for":
		return p.forStmt(tok.pos)
	case "while":
		if !p.sys {
			return nil, Errorf(tok.pos, "while は使えません。for 名前 in リスト か、for 番号 in 0..回数 と書きます")
		}
		cond, err := p.expr()
		if err != nil {
			return nil, err
		}
		body, err := p.block()
		return &While{Pos: tok.pos, Cond: cond, Body: body}, err
	case "return":
		ret := &Return{Pos: tok.pos}
		if p.cur().kind == "}" || p.cur().afterLine {
			return ret, nil
		}
		var err error
		ret.Value, err = p.expr()
		return ret, err
	case "require":
		// require 条件 else fail 名前 は、if !条件 { fail 名前 } と同じ。
		cond, err := p.expr()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect("else", "fail"); err != nil {
			return nil, err
		}
		name, err := p.expect(tokIdent)
		return &If{
			Pos:  tok.pos,
			Cond: &Unary{Typed: Typed{Pos: cond.Position()}, Op: "!", X: cond},
			Then: []Stmt{&Fail{Pos: tok.pos, Name: name.text}},
		}, err
	}
	return nil, Errorf(tok.pos, "文が必要ですが、%s があります", tok.kind)
}

// forStmt は for の後の「名前 in リスト { }」か「名前 in 0..10 { }」を読む。
func (p *parser) forStmt(pos Pos) (Stmt, error) {
	name, err := p.expect(tokIdent)
	if err != nil {
		return nil, err
	}
	if in := p.cur(); in.kind != tokIdent || in.text != "in" {
		return nil, Errorf(in.pos, "for %s の後には in が必要です", name.text)
	}
	p.i++
	s := &For{Pos: name.pos, Name: name.text}
	if s.X, err = p.expr(); err != nil {
		return nil, err
	}
	if p.accept("..") {
		s.From = s.X
		if s.X, err = p.expr(); err != nil {
			return nil, err
		}
	}
	s.Body, err = p.block()
	return s, err
}

// logStmt は log Name { ... } を読む。イベントを 1 つ書く関数の呼び出しとして持つ。
func (p *parser) logStmt() (Stmt, error) {
	pos := p.cur().pos
	p.i++
	name := p.cur()
	p.i++
	if p.cur().kind != "{" {
		return nil, Errorf(p.cur().pos, "log %s の後には { が必要です", name.text)
	}
	value, err := p.atom()
	call := &Call{Typed: Typed{Pos: name.pos}, Name: name.text, Args: []Expr{value}, Event: true}
	return &CallStmt{Pos: pos, Call: call}, err
}

// simpleStmt は、関数呼び出しか代入を読む。
func (p *parser) simpleStmt() (Stmt, error) {
	pos := p.cur().pos
	x, err := p.primary()
	if err != nil {
		return nil, err
	}
	if p.accept("=") {
		value, err := p.expr()
		return &Assign{Pos: pos, Target: x, Value: value}, err
	}
	if _, ok := x.(*Call); !ok {
		return nil, Errorf(p.cur().pos, "= か関数呼び出しが必要ですが、%s があります", p.cur().kind)
	}
	return &CallStmt{Pos: pos, Call: x}, p.elseFail(x)
}

// elseFail は、テーブルの操作に続く else fail Name を読む。
func (p *parser) elseFail(x Expr) error {
	pos := p.cur().pos
	if !p.accept("else") {
		return nil
	}
	call, ok := x.(*Call)
	if !ok || !call.Method {
		return Errorf(pos, "else fail を付けられるのは、テーブルの操作だけです")
	}
	if _, err := p.expect("fail"); err != nil {
		return err
	}
	name, err := p.expect(tokIdent)
	call.Else = name.text
	return err
}

// let は「let 名前: 型 = 式」の let より後を読む。
func (p *parser) let() (Stmt, error) {
	stmt := &Let{Mut: p.accept("mut")}
	name, err := p.expect(tokIdent)
	if err != nil {
		return nil, err
	}
	stmt.Pos, stmt.Name = name.pos, name.text
	if p.accept(":") {
		if stmt.Expr, err = p.typeExpr(); err != nil {
			return nil, err
		}
	}
	if _, err := p.expect("="); err != nil {
		return nil, err
	}
	if stmt.Value, err = p.expr(); err != nil {
		return nil, err
	}
	if call, ok := stmt.Value.(*Call); ok && call.Method && call.Name != "or" {
		return stmt, p.elseFail(stmt.Value)
	}
	// let v = x else fail 名前。x に値がなければ失敗する。
	if pos := p.cur().pos; p.accept("else") {
		if _, err := p.expect("fail"); err != nil {
			return nil, err
		}
		name, err := p.expect(tokIdent)
		stmt.Value = &Call{Typed: Typed{Pos: pos}, Name: CallElseFail, Args: []Expr{stmt.Value}, Else: name.text}
		return stmt, err
	}
	return stmt, nil
}

// ifStmt は「if 式 { } else { }」の if より後を読む。
func (p *parser) ifStmt(pos Pos) (Stmt, error) {
	cond, err := p.expr()
	if err != nil {
		return nil, err
	}
	stmt := &If{Pos: pos, Cond: cond}
	if stmt.Then, err = p.block(); err != nil {
		return nil, err
	}
	if !p.accept("else") {
		return stmt, nil
	}
	if elseIf := p.cur(); p.accept("if") {
		nested, err := p.ifStmt(elseIf.pos)
		stmt.Else = []Stmt{nested}
		return stmt, err
	}
	stmt.Else, err = p.block()
	return stmt, err
}

// precedence は演算子の優先順位。大きいほど先に計算する。
var precedence = map[tokenKind]int{
	"||": 1,
	"&&": 2,
	"==": 3, "!=": 3, "<": 3, "<=": 3, ">": 3, ">=": 3,
	"+": 4, "-": 4, "|": 4, "^": 4,
	"*": 5, "/": 5, "%": 5, "&": 5, "<<": 5, ">>": 5,
}

func (p *parser) expr() (Expr, error) { return p.binary(1) }

// binary は、優先順位が min 以上の演算子でつながった式を読む。
//
// 1 + 2 * 3 では、+ の右側を「+ より強い演算子だけ」で読むので、
// 2 * 3 が先にまとまって 1 + (2 * 3) になる。
func (p *parser) binary(min int) (Expr, error) {
	x, err := p.unary()
	if err != nil {
		return nil, err
	}
	for {
		op := p.cur()
		prec := precedence[op.kind] // 演算子でなければ 0
		if prec < min {
			return x, nil
		}
		p.i++
		y, err := p.binary(prec + 1)
		if err != nil {
			return nil, err
		}
		x = &Binary{Typed: Typed{Pos: op.pos}, Op: string(op.kind), X: x, Y: y}
	}
}

func (p *parser) unary() (Expr, error) {
	op := p.cur()
	if op.kind != "-" && op.kind != "!" {
		return p.primary()
	}
	p.i++
	if op.kind == "-" && p.cur().kind == tokInt {
		// 最小値 -9223372036854775808 を書けるように、符号ごと 1 つの整数として読む。
		return p.intLit(op.pos, "-")
	}
	x, err := p.unary()
	return &Unary{Typed: Typed{Pos: op.pos}, Op: string(op.kind), X: x}, err
}

func (p *parser) intLit(pos Pos, sign string) (Expr, error) {
	text := sign + p.cur().text
	p.i++
	base := 10
	if strings.Contains(text, "0x") {
		base = 0
	}
	value, err := strconv.ParseInt(text, base, 64)
	if err != nil {
		return nil, Errorf(pos, "%s は i64 の範囲を超えています", text)
	}
	return &IntLit{Typed: Typed{Pos: pos}, Value: value}, nil
}

// primary は、演算子を含まない一番小さな式と、それに続く .name や [i] を読む。
func (p *parser) primary() (Expr, error) {
	x, err := p.atom()
	for err == nil {
		tok := p.cur()
		switch {
		case p.accept("."):
			var name token
			if name, err = p.expect(tokIdent); err != nil {
				return nil, err
			}
			if p.accept("(") {
				call := &Call{Typed: Typed{Pos: name.pos}, Name: name.text, Args: []Expr{x}, Method: true}
				err = p.args(call)
				x = call
			} else {
				x = &Select{Typed: Typed{Pos: name.pos}, X: x, Name: name.text}
			}
		case p.accept("["):
			index := &Index{Typed: Typed{Pos: tok.pos}, X: x}
			if index.I, err = p.expr(); err != nil {
				return nil, err
			}
			_, err = p.expect("]")
			x = index
		default:
			return x, nil
		}
	}
	return nil, err
}

func (p *parser) args(call *Call) error {
	return p.list(")", func() error {
		arg, err := p.expr()
		call.Args = append(call.Args, arg)
		return err
	})
}

func (p *parser) atom() (Expr, error) {
	tok := p.cur()
	if tok.kind == tokInt {
		return p.intLit(tok.pos, "")
	}
	p.i++
	typed := Typed{Pos: tok.pos}
	switch tok.kind {
	case "true", "false":
		return &BoolLit{Typed: typed, Value: tok.kind == "true"}, nil
	case tokString:
		return &StringLit{Typed: typed, Value: tok.text}, nil
	case tokIdent:
		if p.accept("(") {
			p.calls[tok.text] = true
			call := &Call{Typed: typed, Name: tok.text}
			return call, p.args(call)
		}
		return &Name{Typed: typed, Name: tok.text}, nil
	case "(":
		x, err := p.expr()
		if err != nil {
			return nil, err
		}
		_, err = p.expect(")")
		return x, err
	case "[":
		list := &ListLit{Typed: typed}
		return list, p.list("]", func() error {
			x, err := p.expr()
			list.Elems = append(list.Elems, x)
			return err
		})
	case "{":
		rec := &Record{Typed: typed}
		return rec, p.list("}", func() error {
			name, err := p.expect(tokIdent)
			if err != nil {
				return err
			}
			// { gems } は { gems: gems } の省略形。
			var value Expr = &Name{Typed: Typed{Pos: name.pos}, Name: name.text}
			if p.accept(":") {
				value, err = p.expr()
			}
			rec.Names = append(rec.Names, name.text)
			rec.Values = append(rec.Values, value)
			return err
		})
	}
	return nil, Errorf(tok.pos, "式が必要ですが、%s があります", tok.kind)
}
