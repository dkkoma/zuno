package server

import (
	"fmt"
	"strings"

	"zuno/internal/syntax"
)

// masters は、マスターデータを読み、調べ、引く関数を作る。
func (g *generator) masters() error {
	var list []*syntax.Table
	byName := map[string]*syntax.Table{}
	for _, t := range g.file.Tables {
		if t.Master {
			list = append(list, t)
			byName[t.Name] = t
			for _, f := range t.Fields {
				g.nameRecords(f.Expr)
			}
			if err := g.known(&syntax.TypeExpr{Pos: t.Pos, Name: t.Name}); err != nil {
				return err
			}
		}
	}
	for _, s := range g.file.Structs {
		for _, f := range s.Fields {
			if f.Ref == nil {
				continue
			}
			target := byName[f.Ref.Name]
			if target == nil || target.Keys != 1 {
				return syntax.Errorf(f.Ref.Pos, "ref の後には、key が 1 つの master の名前を書きます")
			}
			if want := target.Fields[0].Expr.Name; f.Expr.Name != want {
				return syntax.Errorf(f.Expr.Pos, "%s の key は %s なので、型を合わせます", target.Name, want)
			}
		}
	}

	g.p("fn rt_uses_master() -> bool { return %v }", len(list) > 0)

	// { "Item": [ ... ], "Banner": [ ... ] } を読む。
	g.p("fn rt_master_parse(p: i64) {")
	if len(list) > 0 {
		g.p("  let mut seen = 0")
		g.p("  rt_json_expect('{')")
		g.p("  while true {")
		g.p("    if rt_json_accept('}') { break }")
		g.p("    if seen != 0 { rt_json_expect(',') }")
		g.p("    let name = rt_json_str()")
		g.p("    rt_master_table = \"\"")
		g.p("    rt_json_expect(':')")
		g.p("    let mut n = 0")
		for i, t := range list {
			g.p("    %sif name == %q {", map[bool]string{true: "} else "}[i > 0], t.Name)
			g.p("      rt_master_table = name")
			g.p("      if seen & %d != 0 { rt_master_fail(\"2 回あります\") }", int64(1)<<i)
			g.p("      seen = seen | %d", int64(1)<<i)
			g.p("      rt_json_expect('[')")
			g.p("      if !rt_json_accept(']') {")
			g.p("        while true {")
			g.p("          rt_master_add(n, rt_address_%s(%s))", t.Name, g.read(&syntax.TypeExpr{Name: t.Name}))
			g.p("          n = n + 1")
			g.p("          if !rt_json_accept(',') { break }")
			g.p("        }")
			g.p("        rt_json_expect(']')")
			g.p("      }")
			g.p("      rt_master_keep(%d, n)", i)
		}
		g.p("    } else {")
		g.p("      rt_master_fail(\"master \" + name + \" は宣言されていません\")")
		g.p("    }")
		g.p("  }")
		g.p("  rt_master_table = \"\"")
		g.p("  rt_json_finish()")
		for i, t := range list {
			g.p("  if seen & %d == 0 { rt_master_fail(%q) }", int64(1)<<i, t.Name+" がありません")
		}
	}
	g.p("}")

	g.p("fn rt_master_index(p: i64) {")
	for i, t := range list {
		g.p("  rt_master_table = %q", t.Name)
		g.p("  rt_sort_%s(load64(p + RT_MASTER_LISTS + %d))", t.Name, i*8)
	}
	// 参照は、全部を並べ終えてから調べる。
	for i, t := range list {
		if !g.hasRef(&syntax.TypeExpr{Name: t.Name}) {
			continue
		}
		g.p("  rt_master_table = %q", t.Name)
		g.p("  let list%d = load64(p + RT_MASTER_LISTS + %d)", i, i*8)
		g.p("  let mut i%d = 0", i)
		g.p("  while i%d < load64(list%d) {", i, i)
		g.p("    let v = rt_row_%s(rt_master_row(list%d, i%d))", t.Name, i, i)
		g.p("    %s", g.checkRefs(&syntax.TypeExpr{Name: t.Name}, "v"))
		g.p("    i%d = i%d + 1", i, i)
		g.p("  }")
	}
	g.p("}")
	for i, t := range list {
		g.master(i, t)
	}
	return nil
}

// master は、マスターデータ 1 種類を並べ替え、引く関数を作る。
// 行は key の順に並べておき、辞書を引くように、半分ずつ絞り込んで探す。
func (g *generator) master(slot int, t *syntax.Table) {
	keys := t.Fields[:t.Keys]
	params := func(n int) string {
		var parts []string
		for _, f := range keys[:n] {
			parts = append(parts, fmt.Sprintf("k_%s: %s", f.Name, f.Expr.Name))
		}
		return strings.Join(parts, ", ")
	}
	less := func(f *syntax.Field, a, b string) string {
		if f.Expr.Name == "str" {
			return fmt.Sprintf("rt_str_less(%s, %s)", a, b)
		}
		return a + " < " + b
	}
	rows := func(dir string) string { return fmt.Sprintf("load64(%s + RT_MASTER_LISTS + %d)", dir, slot*8) }

	g.p("fn rt_row_%s(p: i64) -> %s { return at(p) }", t.Name, t.Name)
	g.p("fn rt_address_%s(v: %s) -> i64 { return address(v) }", t.Name, t.Name)

	// key の順で、a が b より前か。
	g.p("fn rt_before_%s(a: i64, b: i64) -> bool {", t.Name)
	g.p("  let x = rt_row_%s(a)", t.Name)
	g.p("  let y = rt_row_%s(b)", t.Name)
	for _, f := range keys {
		g.p("  if x.%[1]s != y.%[1]s { return %[2]s }", f.Name, less(f, "x."+f.Name, "y."+f.Name))
	}
	g.p("  return false")
	g.p("}")

	// 隣り合う並びを、2 個、4 個、8 個と倍にしながら合わせていく (マージソート)。
	g.p("fn rt_sort_%s(list: i64) {", t.Name)
	g.p("  let n = load64(list)")
	g.p("  let mut i = 1")
	g.p("  while i < n && rt_before_%s(rt_master_row(list, i - 1), rt_master_row(list, i)) { i = i + 1 }", t.Name)
	g.p("  if i >= n { return }") // 最初から並んでいる
	g.p("  let mut from = list + 8")
	g.p("  let mut to = rt_master_rows")
	g.p("  let mut width = 1")
	g.p("  while width < n {")
	g.p("    let mut start = 0")
	g.p("    while start < n {")
	g.p("      let mut a = start")
	g.p("      let mut middle = start + width")
	g.p("      if middle > n { middle = n }")
	g.p("      let mut b = middle")
	g.p("      let mut end = middle + width")
	g.p("      if end > n { end = n }")
	g.p("      let mut k = start")
	g.p("      while k < end {")
	g.p("        if a < middle && (b == end || !rt_before_%s(load64(from + b * 8), load64(from + a * 8))) {", t.Name)
	g.p("          store64(to + k * 8, load64(from + a * 8))")
	g.p("          a = a + 1")
	g.p("        } else {")
	g.p("          store64(to + k * 8, load64(from + b * 8))")
	g.p("          b = b + 1")
	g.p("        }")
	g.p("        k = k + 1")
	g.p("      }")
	g.p("      start = end")
	g.p("    }")
	g.p("    let other = from")
	g.p("    from = to")
	g.p("    to = other")
	g.p("    width = width * 2")
	g.p("  }")
	g.p("  if from != list + 8 { copy(list + 8, from, n * 8) }")
	g.p("  i = 1")
	g.p("  while i < n {")
	g.p("    if !rt_before_%s(rt_master_row(list, i - 1), rt_master_row(list, i)) {", t.Name)
	g.p("      let v = rt_row_%s(rt_master_row(list, i))", t.Name)
	var shown []string
	for _, f := range keys {
		shown = append(shown, text(f.Expr, "v."+f.Name))
	}
	g.p("      rt_master_fail(\"key \" + %s + \" の行が 2 つあります\")", strings.Join(shown, ` + ", " + `))
	g.p("    }")
	g.p("    i = i + 1")
	g.p("  }")
	g.p("}")

	for n := 1; n <= t.Keys; n++ {
		// 先頭 n 個の key が、渡された値より前にある行の数。
		g.p("fn rt_seek_%s_%d(list: i64, %s) -> i64 {", t.Name, n, params(n))
		g.p("  let mut low = 0")
		g.p("  let mut high = load64(list)")
		g.p("  while low < high {")
		g.p("    let middle = (low + high) / 2")
		g.p("    if rt_precedes_%s_%d(rt_master_row(list, middle), %s) { low = middle + 1 } else { high = middle }", t.Name, n, list(keys[:n], "k_"))
		g.p("  }")
		g.p("  return low")
		g.p("}")
		g.p("fn rt_precedes_%s_%d(p: i64, %s) -> bool {", t.Name, n, params(n))
		g.p("  let v = rt_row_%s(p)", t.Name)
		for _, f := range keys[:n] {
			g.p("  if v.%[1]s != k_%[1]s { return %[2]s }", f.Name, less(f, "v."+f.Name, "k_"+f.Name))
		}
		g.p("  return false")
		g.p("}")
		var same []string
		for _, f := range keys[:n] {
			same = append(same, fmt.Sprintf("v.%[1]s == k_%[1]s", f.Name))
		}
		g.p("fn rt_matches_%s_%d(p: i64, %s) -> bool {", t.Name, n, params(n))
		g.p("  let v = rt_row_%s(p)", t.Name)
		g.p("  return %s", strings.Join(same, " && "))
		g.p("}")
		g.p("fn rt_list_%s_%d(%s) -> [%s; ..65536] {", t.Name, n, params(n), t.Name)
		g.p("  let list = %s", rows("rt_master"))
		g.p("  let from = rt_seek_%s_%d(list, %s)", t.Name, n, list(keys[:n], "k_"))
		g.p("  let mut to = from")
		g.p("  while to < load64(list) && rt_matches_%s_%d(rt_master_row(list, to), %s) { to = to + 1 }", t.Name, n, list(keys[:n], "k_"))
		g.p("  return at(rt_master_slice(list, from, to))")
		g.p("}")
	}
	g.p("fn rt_has_%s(dir: i64, %s) -> i64 {", t.Name, params(t.Keys))
	g.p("  let list = %s", rows("dir"))
	g.p("  let i = rt_seek_%s_%d(list, %s)", t.Name, t.Keys, list(keys, "k_"))
	g.p("  if i == load64(list) { return 0 }")
	g.p("  let p = rt_master_row(list, i)")
	g.p("  if rt_matches_%s_%d(p, %s) { return p }", t.Name, t.Keys, list(keys, "k_"))
	g.p("  return 0")
	g.p("}")
	g.p("fn rt_get_%s(%s, missing: str) -> %s {", t.Name, params(t.Keys), t.Name)
	g.p("  let p = rt_has_%s(rt_master, %s)", t.Name, list(keys, "k_"))
	g.p("  if p == 0 { fail_with(missing) }")
	g.p("  return at(p)")
	g.p("}")
	g.p("fn rt_all_%s() -> [%s; ..65536] { return at(%s) }", t.Name, t.Name, rows("rt_master"))
}

// text は、値を文字列にする式を返す。
func text(t *syntax.TypeExpr, value string) string {
	if t.Name == "str" {
		return value
	}
	return "to_str(" + value + ")"
}

// hasRef は、型の中に ref の付いた項目があるか。
func (g *generator) hasRef(t *syntax.TypeExpr) bool {
	if t.Elem != nil {
		return g.hasRef(t.Elem)
	}
	s := g.structs[t.Name]
	if s == nil {
		return false
	}
	for _, f := range s.Fields {
		if f.Ref != nil || g.hasRef(f.Expr) {
			return true
		}
	}
	return false
}

// checkRefs は、ref の先の行があることを調べる文を返す。
func (g *generator) checkRefs(t *syntax.TypeExpr, value string) string {
	key := "ref " + t.String()
	if _, ok := g.writers[key]; !ok {
		g.writers[key] = len(g.writers)
		n := g.writers[key]
		g.queue = append(g.queue, func() {
			g.p("fn rt_refs_%d(v: %s) {", n, t)
			if t.Elem != nil {
				g.p("  let mut i = 0")
				g.p("  while i < v.len {")
				g.p("    %s", g.checkRefs(t.Elem, "v[i]"))
				g.p("    i = i + 1")
				g.p("  }")
				g.p("}")
				return
			}
			for _, f := range g.structs[t.Name].Fields {
				if f.Ref == nil && !g.hasRef(f.Expr) {
					continue
				}
				value := "v." + f.Name
				if f.Expr.Opt { // 値があるときだけ調べる
					g.p("  if %s != none {", value)
					g.p("    let x_%s = %s else fail Internal", f.Name, value)
					value = "x_" + f.Name
				}
				if f.Ref != nil {
					g.p("  if rt_has_%s(rt_master_new, %s) == 0 { rt_master_fail(\"%s の \" + %s + \" が %s にありません\") }", f.Ref.Name, value, f.Name, text(f.Expr, value), f.Ref.Name)
				}
				if g.hasRef(f.Expr) {
					g.p("  %s", g.checkRefs(present(f.Expr), value))
				}
				if f.Expr.Opt {
					g.p("  }")
				}
			}
			g.p("}")
		})
	}
	return fmt.Sprintf("rt_refs_%d(%s)", g.writers[key], value)
}
