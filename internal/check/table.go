package check

import (
	"fmt"
	"strings"

	"zuno/internal/syntax"
)

// MasterRows は、master 1 つに入る行の上限。
const MasterRows = 1 << 16

// tableCall は Player.lock(id) のようなテーブルの操作を検査し、
// internal/server が生成した関数の呼び出しに置き換える。
func (c *checker) tableCall(x *syntax.Call, table *syntax.Table, hint *syntax.Type) error {
	method, args := x.Name, x.Args[1:]
	row := c.types[table.Name]
	x.Table, x.Method = table, false
	x.Type = syntax.Void

	count := func(least, most int) error {
		if len(args) < least || len(args) > most {
			return syntax.Errorf(x.Pos, "%s.%s の引数は %s 個ですが、%d 個渡されています", table.Name, method, span(least, most), len(args))
		}
		return nil
	}
	keys := func() error {
		for i := range args {
			if err := c.want(&args[i], table.Fields[i].Type); err != nil {
				return err
			}
		}
		return nil
	}
	str := func(s string) syntax.Expr {
		return &syntax.StringLit{Typed: syntax.Typed{Pos: x.Pos, Type: syntax.Str}, Value: s}
	}
	name := "rt_" + method + "_" + table.Name

	if table.Master {
		// ファイルから読んだデータは、全部のリクエストで共有する。
		x.Shared = true
		all := &syntax.Type{Name: fmt.Sprintf("[%s; ..%d]", table.Name, MasterRows), Elem: row, Cap: MasterRows}
		switch method {
		case "get":
		case "list":
			if err := count(1, table.Keys); err != nil {
				return err
			}
			if err := keys(); err != nil {
				return err
			}
			x.Type = all
			name = fmt.Sprintf("%s_%d", name, len(args))
		case "all":
			if err := count(0, 0); err != nil {
				return err
			}
			x.Type = all
		default:
			return syntax.Errorf(x.Pos, "master に %s という操作はありません。get、list、all が使えます", method)
		}
		if method != "get" {
			if x.Else != "" {
				return syntax.Errorf(x.Pos, "%s に else fail は付けられません。行がなければ空のリストになります", method)
			}
			x.Name, x.Args, x.Func = name, args, c.funcs[name]
			if x.Func == nil {
				return syntax.Errorf(x.Pos, "master は、api のあるプログラムでだけ使えます")
			}
			return nil
		}
	}

	if query := table.Query(method, len(args)); query != nil {
		if err := count(query.Least, query.Most); err != nil {
			return err
		}
		name = query.Func
		if query.In != nil {
			if err := c.readAll(x, table, query, args, hint); err != nil {
				return err
			}
			typed := syntax.Typed{Pos: x.Pos, Type: x.Type}
			return c.tableFunc(x, name, append(args, &syntax.Call{Typed: typed, Name: "uninit"},
				&syntax.IntLit{Typed: syntax.Typed{Pos: x.Pos, Type: syntax.Int}, Value: x.Type.Cap}))
		}
		for i, f := range query.Args() {
			typ := f.Type
			if typ.Opt != nil { // 値のない行は引けない
				typ = typ.Opt
			}
			if err := c.want(&args[i], typ); err != nil {
				return err
			}
		}
		if !query.One() {
			if x.Else != "" {
				return syntax.Errorf(x.Pos, "%s に else fail は付けられません。行がなければ空のリストになります", method)
			}
			if hint == nil || hint.Elem != row {
				return syntax.Errorf(x.Pos, "読む行数の上限が必要です。let 名前: [%s; ..上限] = %s.%s(…) のように書きます", table.Name, table.Name, method)
			}
			x.Type = hint
			typed := syntax.Typed{Pos: x.Pos, Type: hint}
			args = append(args, &syntax.Call{Typed: typed, Name: "uninit"},
				&syntax.IntLit{Typed: syntax.Typed{Pos: x.Pos, Type: syntax.Int}, Value: hint.Cap})
			return c.tableFunc(x, name, args)
		}
		if x.Else == "" {
			return syntax.Errorf(x.Pos, "行がないときのために、let 名前 = %s.%s(…) else fail 名前 と書きます", table.Name, method)
		}
		x.Type = row
		return c.tableFunc(x, name, append(args, str(x.Else)))
	}

	switch method {
	case "delete", "delete_all":
		least, most := table.Keys, table.Keys
		if method == "delete_all" {
			least, most = 1, table.Keys-1
			if most == 0 {
				return syntax.Errorf(x.Pos, "%s の key は 1 つなので、delete を使います", table.Name)
			}
		}
		if err := count(least, most); err != nil {
			return err
		}
		if x.Else != "" {
			return syntax.Errorf(x.Pos, "%s に else fail は付けられません。行がなければ何もしません", method)
		}
		if err := keys(); err != nil {
			return err
		}
		name = fmt.Sprintf("rt_delete_%s_%d", table.Name, len(args))

	case "lock_or":
		if err := count(1, 1); err != nil {
			return err
		}
		if err := c.want(&args[0], row); err != nil {
			return err
		}
		x.Type = row
		if x.Else == "" { // unique の項目が、他の行と同じだったとき
			x.Else = "Duplicate"
		}
		args = append(args, str(x.Else))

	case "insert", "add":
		if err := count(1, 1); err != nil {
			return err
		}
		if method == "add" {
			if len(table.Fields) == table.Keys {
				return syntax.Errorf(x.Pos, "%s には、add で足せる項目がありません", table.Name)
			}
			for _, f := range table.Fields[table.Keys:] {
				if f.Type != syntax.Int && f.Type != syntax.I32 {
					return syntax.Errorf(x.Pos, "add が使えるのは、key 以外が全て整数のテーブルだけです。%s は %s です", f.Name, f.Type)
				}
			}
		}
		if err := c.want(&args[0], row); err != nil {
			return err
		}
		args = append(args, str(x.Else))

	default:
		if kind, by, ok := strings.Cut(method, "_by_"); ok {
			want := "index"
			if kind == "get" || kind == "lock" {
				want = "unique"
			}
			return syntax.Errorf(x.Pos, "%s は使えません。%s に、%s を付けた %s という項目が必要です", method, table.Name, want, by)
		}
		return syntax.Errorf(x.Pos, "テーブルに %s という操作はありません。get、lock、list、first、last、get_all、lock_all、lock_or、insert、add、delete などが使えます", method)
	}
	return c.tableFunc(x, name, args)
}

// readAll は get_all と lock_all の引数と、結果の型を決める。
//
//	let items = PlayerItem.lock_all(player_id, item_ids)   item_ids が [i32; ..5] なら、items は [PlayerItem; ..5]
func (c *checker) readAll(x *syntax.Call, table *syntax.Table, query *syntax.Query, args []syntax.Expr, hint *syntax.Type) error {
	for i, f := range query.Same {
		if err := c.want(&args[i], f.Type); err != nil {
			return err
		}
	}
	last := &args[len(args)-1]
	want := &syntax.Type{Name: fmt.Sprintf("[%s]", query.In.Type), Elem: query.In.Type}
	if lit, ok := (*last).(*syntax.ListLit); ok {
		want.Cap = int64(len(lit.Elems))
	}
	got, err := c.expr(last, want)
	if err != nil {
		return err
	}
	if got.Elem == nil || !syntax.Same(got.Elem, query.In.Type) {
		return syntax.Errorf((*last).Position(), "%s のリストが必要ですが、%s です", query.In.Type, got)
	}
	if x.Else != "" {
		return syntax.Errorf(x.Pos, "%s に else fail は付けられません。なかった行は、結果に入りません", query.Kind)
	}
	row := c.types[table.Name]
	x.Type = &syntax.Type{Name: fmt.Sprintf("[%s; ..%d]", row, got.Cap), Elem: row, Cap: got.Cap}
	if hint != nil && hint.Elem == row {
		if hint.Cap < got.Cap {
			return syntax.Errorf(x.Pos, "リストの上限が足りません。引数のリストと同じ %d 以上にします", got.Cap)
		}
		x.Type = hint
	}
	return nil
}

// tableFunc は、呼び出しの相手を、生成した関数 name に決める。
func (c *checker) tableFunc(x *syntax.Call, name string, args []syntax.Expr) error {
	x.Name, x.Args = name, args
	if x.Func = c.target(x); x.Func == nil {
		return syntax.Errorf(x.Pos, "table と master は、api のあるプログラムでだけ使えます")
	}
	return nil
}

// target は、テーブルの操作 x が呼ぶ関数。JSON のまま返す読み取りは、名前が rt_direct_ で始まる。
func (c *checker) target(x *syntax.Call) *syntax.Func {
	if x.Direct {
		return c.funcs[strings.Replace(x.Name, "rt_", "rt_direct_", 1)]
	}
	return c.funcs[x.Name]
}

func span(least, most int) string {
	if least == most {
		return fmt.Sprint(least)
	}
	return fmt.Sprintf("%d から %d", least, most)
}
