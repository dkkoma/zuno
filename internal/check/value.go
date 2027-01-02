package check

import (
	"strings"

	"zuno/internal/syntax"
)

// このファイルは「値の複製」と「時刻の計算」を受け持つ。
//
// 構造体とリストは、変数には場所 (ポインタ) だけが入っている。そのまま写すと、
//
//	let mut b = a
//	b.x = 1        // a.x まで変わってしまう
//
// となるので、写すときは中身を複製する。ただし、複製には時間がかかる。そこで、
// プログラムのどこでも変更されない型は、共有していても区別がつかないので、複製しない。
// 変更される型が全部分かるのは検査の最後なので、いったん複製すると印を付けておき、
// 最後にいらない印を外す。
//
// i64? のような、値がないかもしれない型の箱は、中身を書き換える方法がないので、
// いつも共有してよい。箱に入れるときと、取り出して変更するときに複製する。

type values struct {
	clones    []*syntax.Expr  // 複製の印を付けた場所
	mutated   map[string]bool // 中身を変更することがある型
	returning syntax.Expr     // 検査中の return の値
	borrowing bool            // 値をその場で使い終えるか
}

func aggregate(t *syntax.Type) bool { return t != nil && (t.Struct != nil || t.Elem != nil) }

// isRow は、データベースの行か。
func (c *checker) isRow(t *syntax.Type) bool {
	table := c.tables[t.Name]
	return table != nil && !table.Master
}

// place は、既にある値を指す式かを調べる。local は、その大元の変数。
func place(x syntax.Expr) (local *syntax.Local, ok bool) {
	for {
		switch t := x.(type) {
		case *syntax.Name:
			return t.Local, true
		case *syntax.Select:
			x = t.X
		case *syntax.Index:
			x = t.X
		case *syntax.Call:
			if t.Name != syntax.CallElseFail && t.Name != syntax.CallOr {
				return nil, t.Shared
			}
			x = t.Args[0] // 箱の中身。.or の 2 つ目の引数は、複製してある
		default:
			return nil, false
		}
	}
}

// keep は、値を変数に入れるときに、必要なら複製する。owned は、中身を独り占めできるか。
func (c *checker) keep(x *syntax.Expr, mut bool) (owned bool, err error) {
	typ := (*x).ExprType()
	if c.fn.Sys || !aggregate(typ) {
		return false, nil
	}
	local, shared := place(*x)
	if call, ok := (*x).(*syntax.Call); ok && mut && call.Table != nil && !strings.HasPrefix(call.Name, "rt_lock_") {
		if call.Table.Master {
			return false, syntax.Errorf(call.Pos, "master のデータは変更できません")
		}
		return false, syntax.Errorf(call.Pos, "get と list で読んだ行は、変更しても保存されません。変更するなら lock か lock_all で読みます")
	}
	if !shared {
		return true, nil
	}
	if mut && c.isRow(typ) {
		return false, syntax.Errorf((*x).Position(), "行の写しは、変更しても保存されません。lock した変数のほうを変更します")
	}
	if mut && typ.Elem != nil && c.isRow(typ.Elem) {
		return false, syntax.Errorf((*x).Position(), "行のリストの写しは、変更しても保存されません。lock_all した変数のほうを変更します")
	}
	// 元が変更できない変数なら、変更しない変数同士で共有しても困らない。
	if mut || local != nil && local.Mut {
		c.clone(x)
		return true, nil
	}
	return false, nil
}

// clone は、既にある値を別の場所にも入れるときに、複製の印を付ける。
func (c *checker) clone(x *syntax.Expr) {
	if c.fn.Sys || c.borrowing || !aggregate((*x).ExprType()) {
		return
	}
	if _, ok := place(*x); !ok {
		return
	}
	if n, ok := (*x).(*syntax.Name); ok && n.Local != nil && n.Local.Direct {
		return // 中身は JSON の文字で、変更されることはない
	}
	if n, ok := (*x).(*syntax.Name); ok && c.returning != nil && n.Local.Owned && uses(c.returning, n.Name) == 1 {
		return // この変数はもう使われないので、そのまま渡してよい
	}
	*x = &syntax.Clone{Typed: syntax.Typed{Pos: (*x).Position(), Type: (*x).ExprType()}, X: *x}
	c.clones = append(c.clones, x)
}

// uses は、式の中に変数 name が何回出てくるかを数える。
func uses(x syntax.Expr, name string) int {
	n := 0
	switch x := x.(type) {
	case *syntax.Name:
		if x.Name == name {
			return 1
		}
	case *syntax.Unary:
		return uses(x.X, name)
	case *syntax.Binary:
		return uses(x.X, name) + uses(x.Y, name)
	case *syntax.Call:
		for _, arg := range x.Args {
			n += uses(arg, name)
		}
	case *syntax.Select:
		return uses(x.X, name)
	case *syntax.Index:
		return uses(x.X, name) + uses(x.I, name)
	case *syntax.Record:
		for _, v := range x.Values {
			n += uses(v, name)
		}
	case *syntax.ListLit:
		for _, v := range x.Elems {
			n += uses(v, name)
		}
	case *syntax.Narrow:
		return uses(x.X, name)
	case *syntax.Clone:
		return uses(x.X, name)
	}
	return n
}

// changed は、代入によって中身が変わる型を覚える。
func (c *checker) changed(target syntax.Expr) {
	switch t := target.(type) {
	case *syntax.Select:
		c.changedType(t.X.ExprType())
	case *syntax.Index:
		c.changedType(t.X.ExprType())
	}
}

func (c *checker) changedType(t *syntax.Type) {
	if c.fn.Sys {
		return
	}
	if c.mutated == nil {
		c.mutated = map[string]bool{}
	}
	c.mutated[t.Name] = true
}

// dropClones は、中身が変わることのない型の、複製の印を外す。
func (c *checker) dropClones() {
	known := map[string]bool{}
	var changes func(t *syntax.Type) bool
	changes = func(t *syntax.Type) bool {
		if !aggregate(t) {
			return false
		}
		if v, ok := known[t.Name]; ok {
			return v
		}
		v := c.mutated[t.Name]
		if t.Elem != nil {
			v = v || changes(t.Elem)
		} else {
			for _, f := range t.Struct.Fields {
				v = v || changes(f.Type)
			}
		}
		known[t.Name] = v
		return v
	}
	for _, x := range c.clones {
		if clone := (*x).(*syntax.Clone); !changes(clone.Type) {
			*x = clone.X
		}
	}
}

// ---- 時刻 ----

// isTime は Instant か GameDay か。orInt なら整数も含める。
func isTime(t *syntax.Type, orInt bool) bool {
	return t == syntax.Instant || t == syntax.GameDay || orInt && t == syntax.Int
}

// timeBinary は、左が時刻か日付の計算を検査する。
//
//	時刻 ± 秒数 = 時刻、時刻 - 時刻 = 秒数。日付では、秒数の代わりに日数。
//
// 時刻の中身はミリ秒なので、秒との変換をここで加える。
func (c *checker) timeBinary(x *syntax.Binary, left *syntax.Type) error {
	typed := func(t *syntax.Type) syntax.Typed { return syntax.Typed{Pos: x.Pos, Type: t} }
	scale := func(op string, value syntax.Expr) syntax.Expr {
		if left == syntax.GameDay {
			return value
		}
		return &syntax.Binary{Typed: typed(syntax.Int), Op: op, X: value, Y: &syntax.IntLit{Typed: typed(syntax.Int), Value: 1000}}
	}
	switch x.Op {
	case "==", "!=", "<", "<=", ">", ">=":
		return c.want(&x.Y, left)
	case "+", "-":
		right, err := c.expr(&x.Y, nil)
		if err != nil {
			return err
		}
		if x.Op == "-" && right == left {
			x.Type = syntax.Int
			if left == syntax.Instant {
				x.X, x.Op, x.Y = &syntax.Binary{Typed: typed(syntax.Int), Op: "-", X: x.X, Y: x.Y}, "/", &syntax.IntLit{Typed: typed(syntax.Int), Value: 1000}
			}
			return nil
		}
		if right == syntax.Int || right == syntax.I32 {
			x.Type = left
			x.Y = scale("*", x.Y)
			return nil
		}
		return syntax.Errorf(x.Pos, "%s %s %s という計算はありません", left, x.Op, right)
	}
	return syntax.Errorf(x.Pos, "%s に %s は使えません。できるのは + と - と比較です", left, x.Op)
}
