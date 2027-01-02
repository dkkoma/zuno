package server

import (
	"fmt"

	"zuno/internal/syntax"
)

// このファイルは、読んだ行のうち、プログラムが使う項目を調べる。使わない項目は、MySQL に頼まない。
//
//	let device = Device.get(key) else fail UnknownDevice
//	return { token: issue_token(device.player_id, 1h) }    // 使うのは player_id だけ
//
// 変数を名前で区別する。1 つの関数の中に同じ名前の変数がいくつかあれば、使う項目を全部合わせる。
// 余分に読むことはあっても、足りないことはない。

// usage は、変数の使い方。
type usage struct {
	whole  bool            // 行を丸ごと使う
	fields map[string]bool // 取り出す項目
	loops  []string        // for 名前 in 変数 の名前。リストの行は、その名前でも使われる
}

// columns は、全ての読み取りについて、使う項目を調べて印を付ける。direct の後に呼ぶ。
func (g *generator) columns(file *syntax.File) {
	g.locked = map[string]uint64{}
	g.cuts = map[string]map[string]uint64{}
	var locks []*syntax.Call
	for _, fn := range file.Funcs {
		locks = append(locks, g.columnsIn(fn.Body)...)
	}
	for _, api := range file.APIs {
		locks = append(locks, g.columnsIn(api.Body)...)
	}
	for _, call := range locks {
		t := g.readTable(call)
		call.Skip = allFields(t) &^ g.locked[t.Name]
	}
}

// columnsIn は、関数 1 つ分を調べ、行を確保する操作を返す。その項目は、全部の関数を調べ終えると決まる。
func (g *generator) columnsIn(body []syntax.Stmt) (locks []*syntax.Call) {
	use := map[string]*usage{}
	at := func(name string) *usage {
		if use[name] == nil {
			use[name] = &usage{fields: map[string]bool{}}
		}
		return use[name]
	}
	kept := map[*syntax.Call]string{} // 結果を入れる変数
	var calls []*syntax.Call

	var expr func(x syntax.Expr)
	expr = func(x syntax.Expr) {
		switch x := x.(type) {
		case *syntax.Name:
			at(x.Name).whole = true
		case *syntax.Select:
			inner := x.X
			if i, ok := inner.(*syntax.Index); ok {
				if _, ok := i.X.(*syntax.Name); ok {
					expr(i.I)
					inner = i.X
				}
			}
			if n, ok := inner.(*syntax.Name); ok {
				at(n.Name).fields[x.Name] = true // リストの .len も入るが、同じ名前の項目を余分に読むだけ
				return
			}
			expr(inner)
		case *syntax.Unary:
			expr(x.X)
		case *syntax.Binary:
			expr(x.X)
			expr(x.Y)
		case *syntax.Call:
			if g.readTable(x) != nil {
				calls = append(calls, x)
			}
			for _, arg := range x.Args {
				expr(arg)
			}
		case *syntax.Index:
			expr(x.X)
			expr(x.I)
		case *syntax.Record:
			for _, v := range x.Values {
				expr(v)
			}
		case *syntax.ListLit:
			for _, v := range x.Elems {
				expr(v)
			}
		case *syntax.IntLit, *syntax.BoolLit, *syntax.StringLit, nil:
		default:
			panic(fmt.Sprintf("server: 使う項目を調べられない式 %T", x))
		}
	}
	var walk func(stmts []syntax.Stmt)
	walk = func(stmts []syntax.Stmt) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *syntax.CallStmt:
				expr(s.Call)
			case *syntax.Let:
				if call, ok := s.Value.(*syntax.Call); ok {
					kept[call] = s.Name
					at(s.Name)
				}
				expr(s.Value)
			case *syntax.Assign:
				expr(s.Target)
				expr(s.Value)
			case *syntax.If:
				expr(s.Cond)
				walk(s.Then)
				walk(s.Else)
			case *syntax.For:
				if s.From != nil {
					expr(s.From)
				}
				if n, ok := s.X.(*syntax.Name); ok && s.From == nil {
					at(n.Name).loops = append(at(n.Name).loops, s.Name)
				} else {
					expr(s.X)
				}
				walk(s.Body)
			case *syntax.While: // ランタイムと、その試験だけ
				expr(s.Cond)
				walk(s.Body)
				walk(s.Next)
			case *syntax.Return:
				if s.Value != nil {
					expr(s.Value)
				}
			case *syntax.Break, *syntax.Continue, *syntax.Fail:
			default:
				panic(fmt.Sprintf("server: 使う項目を調べられない文 %T", s))
			}
		}
	}
	walk(body)

	for _, call := range calls {
		if call.Form != "" {
			continue
		}
		t := g.readTable(call)
		all := allFields(t)
		mask := all
		if name, ok := kept[call]; ok && len(t.Fields) < 64 {
			mask = fieldsOf(t, use, name, map[string]bool{})
		}
		if q := t.Query(call.Name, len(call.Args)-1); q == nil || q.Lock() {
			// 確保した行は、同じ行をもう一度確保したときに使い回す。足りなくならないように、
			// プログラム全体で使う項目を合わせる。key は、保存する行を指すのに使う。
			locks = append(locks, call)
			g.locked[t.Name] |= mask | (uint64(1)<<t.Keys - 1)
		} else if mask != all && q.Func != "" {
			call.Form, call.Skip = fmt.Sprintf("cut%x_", mask), all&^mask
			if g.cuts[q.Func] == nil {
				g.cuts[q.Func] = map[string]uint64{}
			}
			g.cuts[q.Func][call.Form] = mask
		}
	}
	return locks
}

func allFields(t *syntax.Table) uint64 { return uint64(1)<<len(t.Fields) - 1 }

// readTable は、call が行を読む操作なら、そのテーブルを返す。
func (g *generator) readTable(call *syntax.Call) *syntax.Table {
	if !call.Method {
		return nil
	}
	n, ok := call.Args[0].(*syntax.Name)
	if !ok {
		return nil
	}
	for _, t := range g.file.Tables {
		if t.Name == n.Name && !t.Master && (call.Name == "lock_or" || t.Query(call.Name, len(call.Args)-1) != nil) {
			return t
		}
	}
	return nil
}

// fieldsOf は、変数 name に入った行の、使う項目をビットで返す。
func fieldsOf(t *syntax.Table, use map[string]*usage, name string, seen map[string]bool) (mask uint64) {
	u := use[name]
	if u == nil || seen[name] {
		return 0
	}
	seen[name] = true
	for i, f := range t.Fields {
		if u.whole || u.fields[f.Name] {
			mask |= 1 << i
		}
	}
	for _, loop := range u.loops {
		mask |= fieldsOf(t, use, loop, seen)
	}
	return mask
}
