package syntax

import (
	"fmt"
	"strings"
)

// check は、テーブルの形を確かめ、キーの数を数える。
func (t *Table) check() error {
	for i, f := range t.Fields {
		if f.Key {
			if t.Keys != i {
				return Errorf(f.Pos, "key は先頭の項目から続けて付けます")
			}
			t.Keys++
		}
		if f.Key && f.Expr.Opt {
			return Errorf(f.Expr.Pos, "key に ? は付けられません")
		}
		if t.Master {
			if f.Key && f.Expr.Name != "i64" && f.Expr.Name != "i32" && f.Expr.Name != "str" {
				return Errorf(f.Expr.Pos, "master の key に使えるのは i64、i32、str だけです")
			}
			continue
		}
		switch {
		case f.Expr.Name == "str" && f.Expr.Cap == 0:
			return Errorf(f.Expr.Pos, "テーブルの文字列には str(40) のように文字数の上限が必要です")
		case f.Expr.Name == "str" && (f.Key || f.Index) && f.Expr.Cap > 255:
			return Errorf(f.Expr.Pos, "key や index にする文字列は 255 文字までです")
		}
		switch f.Expr.Name {
		case "i64", "i32", "id", "bool", "str", "Instant", "GameDay":
		default:
			return Errorf(f.Expr.Pos, "テーブルの項目に使えるのは i64、i32、id、bool、str(文字数)、Instant、GameDay だけです")
		}
		if len(f.Name) > 64 {
			return Errorf(f.Pos, "MySQL では、項目の名前は 64 文字までです")
		}
	}
	if t.Keys == 0 {
		return Errorf(t.Pos, "%s には、行を見分ける key が必要です。id: id key のように書きます", map[bool]string{true: "master", false: "table"}[t.Master])
	}
	if len(t.Name) > 64 {
		return Errorf(t.Pos, "MySQL では、テーブルの名前は 64 文字までです")
	}
	return nil
}

// Query は、テーブルの行を読む操作 1 つ分。
//
//	get(key) lock(key)            1 行
//	list(key の前半)              全部の行。リストの上限を超えたらエラー
//	get_all(key の前半, 最後の key のリスト) lock_all(…)   ある行だけを、key の順に
//	first(key の前半) last(…)     key の小さいほうから、大きいほうから、上限の数まで
//	first_after(…, k) last_before(…, k)   その続き
//	get_by_device(値) など        index か unique を付けた項目で引く
type Query struct {
	Kind  string   // get、lock、get_all、lock_all、list、first、last
	Same  []*Field // 引数と等しい項目
	In    *Field   // 最後の引数のリストに入っている項目。なければ nil
	Next  *Field   // 続きを読むときに、最後の引数と比べる項目。なければ nil
	Func  string   // 生成する関数の名前
	Least int      // 引数の数の範囲
	Most  int
}

// One は、1 行だけを読むか。
func (q *Query) One() bool { return q.Kind == "get" || q.Kind == "lock" }

// Lock は、行を確保するか。
func (q *Query) Lock() bool { return q.Kind == "lock" || q.Kind == "lock_all" }

// Args は、引数と同じ順の項目。
func (q *Query) Args() []*Field {
	for _, last := range []*Field{q.In, q.Next} {
		if last != nil {
			return append(append([]*Field{}, q.Same...), last)
		}
	}
	return q.Same
}

// Query は、method が行を読む操作なら、引数が n 個のときの中身を返す。違えば nil。
func (t *Table) Query(method string, n int) *Query {
	q := &Query{Kind: method}
	if kind, by, ok := strings.Cut(method, "_by_"); ok {
		q.Kind, q.Least, q.Most = kind, 1, 1
		for _, f := range t.Fields {
			if f.Name == by && f.Index && (f.Unique == (kind == "get" || kind == "lock")) {
				q.Same = []*Field{f}
			}
		}
		if q.Same == nil {
			return nil
		}
		q.Func = "rt_" + method + "_" + t.Name
	}
	next := false
	if q.Same == nil {
		switch method {
		case "get", "lock", "get_all", "lock_all":
			q.Least, q.Most = t.Keys, t.Keys
		case "list":
			q.Least, q.Most = 1, t.Keys
		case "first", "last":
			q.Least, q.Most = 0, t.Keys-1
		case "first_after", "last_before":
			q.Kind, _, _ = strings.Cut(method, "_")
			q.Least, q.Most, next = 1, t.Keys, true
		default:
			return nil
		}
		if n < q.Least || n > q.Most {
			return q // 引数の数の間違いは、呼んだほうが知らせる
		}
		q.Same = t.Fields[:n]
		if next {
			q.Same, q.Next = t.Fields[:n-1], t.Fields[n-1]
		}
		q.Func = "rt_" + method + "_" + t.Name
		if method == "get_all" || method == "lock_all" {
			q.Same, q.In = t.Fields[:n-1], t.Fields[n-1]
		} else if !q.One() {
			q.Func += fmt.Sprintf("_%d", n)
		}
	}
	switch q.Kind {
	case "get", "lock", "get_all", "lock_all", "list", "first", "last":
		return q
	}
	return nil
}

// EachCall は、文の並びに含まれる全ての関数呼び出しに、実行する順に visit を呼ぶ。
func EachCall(stmts []Stmt, visit func(*Call)) {
	EachExpr(stmts, func(x Expr) {
		if call, ok := x.(*Call); ok {
			visit(call)
		}
	})
}

// EachExpr は、文の並びに含まれる全ての式に、中の式を先に、実行する順に visit を呼ぶ。
func EachExpr(stmts []Stmt, visit func(Expr)) {
	var expr func(x Expr)
	expr = func(x Expr) {
		switch x := x.(type) {
		case *Unary:
			expr(x.X)
		case *Binary:
			expr(x.X)
			expr(x.Y)
		case *Call:
			for _, arg := range x.Args {
				expr(arg)
			}
		case *Select:
			expr(x.X)
		case *Index:
			expr(x.X)
			expr(x.I)
		case *Record:
			for _, v := range x.Values {
				expr(v)
			}
		case *ListLit:
			for _, v := range x.Elems {
				expr(v)
			}
		case *Narrow:
			expr(x.X)
		case *Clone:
			expr(x.X)
		}
		visit(x)
	}
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *CallStmt:
			expr(s.Call)
		case *Let:
			expr(s.Value)
		case *Assign:
			expr(s.Target)
			expr(s.Value)
		case *If:
			expr(s.Cond)
			EachExpr(s.Then, visit)
			EachExpr(s.Else, visit)
		case *For:
			if s.From != nil {
				expr(s.From)
			}
			expr(s.X)
			EachExpr(s.Body, visit)
		case *While:
			expr(s.Cond)
			EachExpr(s.Body, visit)
			EachExpr(s.Next, visit)
		case *Return:
			if s.Value != nil {
				expr(s.Value)
			}
		}
	}
}
