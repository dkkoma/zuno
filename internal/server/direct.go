package server

import (
	"fmt"

	"zuno/internal/syntax"
)

// このファイルは、読んだ行をそのまま返すだけの api を見つけ、行を構造体に組み立てずに済ませる。
//
//	let items: [PlayerItem; ..100] = PlayerItem.list(player_id)
//	return { items }
//
// 普通に作ると、MySQL から届いた文字の "120" を数の 120 に直し、返すときにまた文字に戻す。
// table と api の両方が言語の中にあるので、items が計算に使われないことは、コンパイルのときに分かる。
// そこで、行が届いたその場で JSON の文字にしておき、応答にはそれを写す。
//
// JSON にした行は、型は PlayerItem のままだが、中身は「長さ (8 バイト)、文字」の並びになる。
// 項目を取り出すと壊れるので、return { } にそのまま置かれるだけの変数にしか使わない。

// direct は、api の中の読み取りのうち、JSON のまま返せるものに印を付け、結果のどの項目に入るかを返す。
func (g *generator) direct(api *syntax.API) map[string]bool {
	if api.Result == nil {
		return nil
	}
	result := api.Result.Fields
	if s := g.structs[api.Result.Name]; s != nil {
		result = s.Fields
	}

	// 1. 候補: get や list の結果を入れた、変更しない変数。同じ名前の変数がいくつかあれば、全部がそうであるときだけ。
	lets := map[string][]*syntax.Call{}
	bad := map[string]bool{}
	var returns []*syntax.Return
	var walk func(stmts []syntax.Stmt)
	walk = func(stmts []syntax.Stmt) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *syntax.Let:
				if call, ok := s.Value.(*syntax.Call); ok && !s.Mut && g.plainRead(call) != nil {
					lets[s.Name] = append(lets[s.Name], call)
				} else {
					bad[s.Name] = true
				}
			case *syntax.If:
				walk(s.Then)
				walk(s.Else)
			case *syntax.For:
				bad[s.Name] = true
				walk(s.Body)
			case *syntax.While:
				walk(s.Body)
			case *syntax.Return:
				returns = append(returns, s)
			}
		}
	}
	walk(api.Body)
	for name := range bad {
		delete(lets, name)
	}

	// 2. return { } の項目に直接置く以外の使い方をする変数を外す。
	uses := map[string]int{}
	syntax.EachExpr(api.Body, func(x syntax.Expr) {
		if n, ok := x.(*syntax.Name); ok {
			uses[n.Name]++
		}
	})
	returned := map[string]bool{}
	placed := map[string][]string{} // 結果の項目 -> 置かれる変数。変数でなければ空の名前
	for _, r := range returns {
		record, ok := r.Value.(*syntax.Record)
		if !ok {
			return nil
		}
		for i, v := range record.Values {
			name := ""
			if n, ok := v.(*syntax.Name); ok {
				name = n.Name
				uses[name]--
				returned[name] = true
			}
			placed[record.Names[i]] = append(placed[record.Names[i]], name)
		}
	}
	for name := range lets {
		if uses[name] > 0 || !returned[name] { // 1 回も使わないなら、行があるかだけを見ている
			delete(lets, name)
		}
	}

	// 3. return が何か所もあるときは、どこでも同じ項目が JSON になるようにそろえる。
	fields := map[string]bool{}
	for again := true; again; {
		again = false
		fields = map[string]bool{}
		for _, f := range result {
			all := len(placed[f.Name]) > 0
			for _, name := range placed[f.Name] {
				all = all && lets[name] != nil
				for _, call := range lets[name] {
					all = all && rowsOf(f.Expr, g.plainRead(call))
				}
			}
			fields[f.Name] = all
			for _, name := range placed[f.Name] {
				if !all && lets[name] != nil {
					delete(lets, name)
					again = true
				}
			}
		}
	}
	for _, calls := range lets {
		for _, call := range calls {
			call.Form = syntax.FormDirect
		}
	}
	return fields
}

// plainRead は、call が行を確保せずに読む操作なら、そのテーブルを返す。
func (g *generator) plainRead(call *syntax.Call) *syntax.Table {
	if !call.Method {
		return nil
	}
	n, ok := call.Args[0].(*syntax.Name)
	if !ok {
		return nil
	}
	for _, t := range g.file.Tables {
		if t.Name == n.Name && !t.Master {
			if q := t.Query(call.Name, len(call.Args)-1); q != nil && q.Func != "" && !q.Lock() {
				return t
			}
		}
	}
	return nil
}

// rowsOf は、型 e が、テーブル t の行か、そのリストか。
func rowsOf(e *syntax.TypeExpr, t *syntax.Table) bool {
	if e.Elem != nil && !e.Opt {
		e = e.Elem
	}
	return !e.Opt && e.Elem == nil && e.Name == t.Name
}

// takeDirect は、届いた行を JSON にする関数を作る。ask のほうは、普通の読み取りと同じものを使う。
func (g *generator) takeDirect(t *syntax.Table, q *syntax.Query, known map[*syntax.Field]bool, params, args string) {
	sep := map[bool]string{true: ", "}[params != ""]
	name := q.Func[len("rt_"):]
	// 行を、rt_out から書く。before は、行の前に 1 文字を書く文。
	// known の項目は、どの行でも同じなので、先に文字にしておく。
	row := func(indent, before string) {
		texts := recordTexts(t.Fields)
		fixed := func(i int) (int, bool) {
			if t.Fields[i].Expr.Name == "str" {
				return 0, false
			}
			return g.fixed(t.Fields[i].Expr)
		}
		rest := roomFor(texts, fixed)
		g.p("%srt_room(%d)", indent, rest[0]+1)
		if before != "" {
			g.p("%s%s", indent, before)
			g.p("%srt_out = rt_out + 1", indent)
		}
		for i, text := range texts {
			g.text(indent, i, text)
			if i == len(t.Fields) {
				break
			}
			f := t.Fields[i]
			value := func(indent string) {
				switch {
				case known[f] && !q.One() && f.Expr.Name != "id":
					g.p("%srt_raw_text(t_%s)", indent, f.Name)
				case known[f]:
					g.p("%srt_raw_%s(k_%s)", indent, f.Expr.Name, f.Name)
				case f.Expr.Name == "str":
					g.p("%srt_put_str_then(rt_db_field(), %d)", indent, rest[i+1]+2)
				case f.Expr.Name == "i64" || f.Expr.Name == "i32" || f.Expr.Name == "id":
					g.p("%srt_db_raw_%s()", indent, f.Expr.Name)
				default:
					g.p("%srt_raw_%[2]s(rt_db_%[2]s())", indent, f.Expr.Name)
				}
			}
			if !f.Expr.Opt {
				value(indent)
				continue
			}
			g.p("%sif rt_db_null() {", indent)
			g.p("%s  rt_raw(\"null\")", indent)
			if f.Expr.Name == "str" {
				g.p("%s  rt_room(%d)", indent, rest[i+1])
			}
			g.p("%s} else {", indent)
			value(indent + "  ")
			g.p("%s}", indent)
		}
	}

	// 行は、メモリの空いている所に続けて書いていく。書いている間に、ほかの用途で確保されることはない。
	if q.One() {
		g.p("fn rt_direct_take_%s(%s%smissing: str) -> i64 {", name, params, sep)
		g.p("  rt_db_query()")
		g.p("  if !rt_db_row() { rt_db_missing(missing) }")
		g.p("  let out = rt_out")
		g.p("  let end = rt_out_end")
		g.p("  let p = rt_arena")
		g.p("  rt_out = p + 8")
		g.p("  rt_out_end = rt_arena_end")
		row("  ", "")
		g.p("  rt_text_end(p, rt_out)")
		g.p("  rt_out = out")
		g.p("  rt_out_end = end")
		g.p("  rt_db_last()")
		g.p("  return p")
		g.p("}")
		g.p("fn rt_direct_%s(%s%smissing: str) -> i64 {", name, params, sep)
		g.p("  rt_ask_%s(%s)", name, args)
		g.p("  return rt_direct_take_%s(%s%smissing)", name, args, sep)
		g.p("}")
		return
	}
	// dst は、構造体に組み立てるときにリストを置く場所。ここでは使わない。
	g.p("fn rt_direct_take_%s(%s%sdst: i64, limit: i64) -> i64 {", name, params, sep)
	g.p("  rt_db_query()")
	for _, f := range t.Fields {
		if known[f] && f.Expr.Name != "id" { // id は、もう文字になっている
			g.p("  let t_%s = rt_text_%s(k_%s)", f.Name, f.Expr.Name, f.Name)
		}
	}
	// 次の行を待つ間に、ほかのリクエストに替わっても、rt_out は戻ってくる (rt_pause)。
	g.p("  let out = rt_out")
	g.p("  let end = rt_out_end")
	g.p("  let p = rt_arena")
	g.p("  rt_out = p + 8")
	g.p("  rt_out_end = rt_arena_end")
	g.p("  let mut n = 0")
	g.p("  while rt_db_row() {")
	g.p("    if n == limit { panic(\"%s.%s の行数が、リストの上限を超えました\") }", t.Name, q.Kind)
	row("    ", "if n == 0 { store8(rt_out, '[') } else { store8(rt_out, ',') }")
	g.p("    n = n + 1")
	g.p("  }")
	g.p("  rt_room(%d)", scratch)
	g.p("  if n == 0 { rt_raw(\"[]\") } else { rt_raw(\"]\") }")
	g.p("  rt_text_end(p, rt_out)")
	g.p("  rt_out = out")
	g.p("  rt_out_end = end")
	g.p("  return p")
	g.p("}")
	g.p("fn rt_direct_%s(%s%sdst: i64, limit: i64) -> i64 {", name, params, sep)
	g.p("  rt_ask_%s(%s%slimit)", name, args, sep)
	g.p("  return rt_direct_take_%s(%s%sdst, limit)", name, args, sep)
	g.p("}")
}

// writeResult は、api の結果を書く呼び出しを返す。direct は、もう JSON になっている項目。
func (g *generator) writeResult(api int, t *syntax.TypeExpr, direct map[string]bool) string {
	any := false
	for _, yes := range direct {
		any = any || yes
	}
	if !any {
		return g.write(t, "r", false)
	}
	fields := g.structs[t.Name].Fields
	g.queue = append(g.queue, func() {
		g.p("fn rt_result_%d(v: %s) {", api, t)
		g.record(fields, direct, false)
		g.p("}")
	})
	return fmt.Sprintf("rt_result_%d(r)", api)
}
