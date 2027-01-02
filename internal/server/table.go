package server

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"zuno/internal/syntax"
)

// UsesDB は、データベースを使うプログラムか。
func UsesDB(file *syntax.File) bool {
	for _, api := range file.APIs {
		if db, _ := newReach(file).api(api); db {
			return true
		}
	}
	return false
}

// reach は、api から呼ばれる可能性のある、全てのテーブルの操作を調べる。
type reach struct {
	funcs  map[string]*syntax.Func
	tables map[string]bool
}

func newReach(file *syntax.File) *reach {
	r := &reach{map[string]*syntax.Func{}, map[string]bool{}}
	for _, fn := range file.Funcs {
		r.funcs[fn.Name] = fn
	}
	for _, t := range file.Tables {
		r.tables[t.Name] = !t.Master
	}
	return r
}

// api は、データベースを使うか (db) と、書き込みや行の確保をするか (tx) を返す。
func (r *reach) api(api *syntax.API) (db, tx bool) {
	seen := map[*syntax.Func]bool{}
	var visit func(call *syntax.Call)
	visit = func(call *syntax.Call) {
		if call.Method {
			if n, ok := call.Args[0].(*syntax.Name); ok && r.tables[n.Name] {
				db = true
				kind, _, _ := strings.Cut(call.Name, "_")
				tx = tx || kind != "get" && kind != "list" && kind != "first" && kind != "last"
			}
			return
		}
		if fn := r.funcs[call.Name]; fn != nil && !seen[fn] {
			seen[fn] = true
			syntax.EachCall(fn.Body, visit)
		}
	}
	syntax.EachCall(api.Body, visit)
	return db || api.Once, tx || api.Once
}

func quote(name string) string { return "`" + name + "`" }

// Schema は、テーブルを作る SQL を返す。
func Schema(file *syntax.File) string {
	var out strings.Builder
	create := func(name string, lines []string) {
		// utf8mb4_0900_bin は、大文字と小文字や濁点の有無を区別する、そのままの比べ方。
		fmt.Fprintf(&out, "CREATE TABLE %s (\n  %s\n) ENGINE=InnoDB DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_bin;\n\n",
			quote(name), strings.Join(lines, ",\n  "))
	}
	for _, t := range file.Tables {
		if t.Master {
			continue
		}
		var lines, keys []string
		for _, f := range t.Fields {
			typ := map[string]string{"i64": "BIGINT", "id": "BIGINT", "i32": "INT", "bool": "BOOLEAN", "Instant": "DATETIME(3)", "GameDay": "DATE"}[f.Expr.Name]
			if f.Expr.Name == "str" {
				typ = fmt.Sprintf("VARCHAR(%d)", f.Expr.Cap)
			}
			lines = append(lines, quote(f.Name)+" "+typ+map[bool]string{true: " NULL", false: " NOT NULL"}[f.Expr.Opt]+limits(f))
			if f.Key {
				keys = append(keys, quote(f.Name))
			}
		}
		lines = append(lines, "PRIMARY KEY ("+strings.Join(keys, ", ")+")")
		for _, f := range t.Fields {
			if f.Index {
				lines = append(lines, map[bool]string{true: "UNIQUE KEY (", false: "KEY ("}[f.Unique]+quote(f.Name)+")")
			}
		}
		create(t.Name, lines)
	}
	for _, api := range file.APIs {
		if api.Once {
			out.WriteString("-- idempotent を付けた api の、冪等キーとレスポンス。古い行は、サーバーが少しずつ消す。\n")
			create("zuno_idempotency", []string{
				"`player_id` BIGINT NOT NULL",
				"`idem_key` VARBINARY(64) NOT NULL",
				"`request` BINARY(32) NOT NULL",
				"`response` MEDIUMBLOB NOT NULL",
				"`log` MEDIUMBLOB NOT NULL",
				"`created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP",
				"PRIMARY KEY (`player_id`, `idem_key`)",
				"KEY (`created_at`)",
			})
			break
		}
	}
	return out.String()
}

// limits は、i32(0..) のような範囲を、データベースにも守らせる条件にする。
func limits(f *syntax.Field) string {
	if !f.Expr.Range {
		return ""
	}
	low, high := int64(math.MinInt64), int64(math.MaxInt64)
	if f.Expr.Name == "i32" {
		low, high = math.MinInt32, math.MaxInt32
	}
	var conds []string
	if f.Expr.Min > low {
		conds = append(conds, fmt.Sprintf("%s >= %d", quote(f.Name), f.Expr.Min))
	}
	if f.Expr.Max < high {
		conds = append(conds, fmt.Sprintf("%s <= %d", quote(f.Name), f.Expr.Max))
	}
	if conds == nil {
		return ""
	}
	return " CHECK (" + strings.Join(conds, " AND ") + ")"
}

// maxArgs は、テーブルの操作の引数の数の上限。これより多い key はない。
const maxArgs = 17

// collect は、プログラムが使うテーブルの操作を調べる。使うものの関数だけを作る。
func (g *generator) collect(file *syntax.File) {
	tables := map[string]*syntax.Table{}
	for _, t := range file.Tables {
		tables[t.Name] = t
	}
	visit := func(call *syntax.Call) {
		if !call.Method {
			return
		}
		if n, ok := call.Args[0].(*syntax.Name); ok && len(call.Args) <= maxArgs {
			if g.used[n.Name] == nil {
				g.used[n.Name] = map[string]int{}
			}
			g.used[n.Name][call.Name] |= 1 << (len(call.Args) - 1)
			if t := tables[n.Name]; t != nil {
				if q := t.Query(call.Name, len(call.Args)-1); q != nil {
					switch call.Form {
					case "":
						g.rows[q.Func] = true
					case syntax.FormDirect:
						g.texts[q.Func] = true
					}
				}
			}
		}
	}
	for _, fn := range file.Funcs {
		syntax.EachCall(fn.Body, visit)
	}
	for _, api := range file.APIs {
		syntax.EachCall(api.Body, visit)
	}
}

// query は、行を読む操作 1 つ分の関数を作る。
//
// SQL を溜める ask と、結果を受け取る take に分ける。続けて読むときは、全部の ask の後に
// take を並べると、1 往復で済む (check.batch がそう並べ替える)。
func (g *generator) query(id int, t *syntax.Table, q *syntax.Query) {
	all := uint64(math.MaxUint64)
	if q.Lock() {
		all = g.locked[t.Name]
	}
	if g.rows[q.Func] || g.texts[q.Func] {
		g.queryForm(id, t, q, "", all)
	}
	for _, form := range slices.Sorted(maps.Keys(g.cuts[q.Func])) {
		g.queryForm(id, t, q, form, g.cuts[q.Func][form])
	}
}

// queryForm は、使う項目が mask のときの関数を作る。form は、関数の名前に入れる読み方の種類。
func (g *generator) queryForm(id int, t *syntax.Table, q *syntax.Query, form string, mask uint64) {
	keys := t.Fields[:t.Keys]
	name := strings.TrimPrefix(q.Func, "rt_")
	lock := q.Lock()
	put := func(text string) { g.p("  rt_raw(%q)", text) }
	var params, args, columns []string
	for _, f := range q.Args() {
		typ := f.Expr.Name
		if f == q.In {
			typ = "i64" // リストの場所
		}
		params = append(params, fmt.Sprintf("k_%s: %s", f.Name, typ))
		args = append(args, "k_"+f.Name)
	}
	with := func(list []string, more ...string) string {
		return strings.Join(append(append([]string{}, list...), more...), ", ")
	}
	// 引数と等しい行だけが届くので、その項目は送らせずに、引数の値を使う。
	// 文字列は、比べ方の決まりによって違う文字が等しくなりうるので、対象にしない。
	known := map[*syntax.Field]bool{}
	for _, f := range q.Same {
		known[f] = !f.Expr.Opt && (f.Expr.Name == "i64" || f.Expr.Name == "i32" || f.Expr.Name == "id")
	}
	size := 0
	unused := map[*syntax.Field]bool{}
	for i, f := range t.Fields {
		unused[f] = mask>>i&1 == 0
		if !known[f] && !unused[f] {
			columns = append(columns, quote(f.Name))
		}
		size += words(f) * 8
	}
	if columns == nil { // 行があるかどうかだけを調べる
		columns = []string{"1"}
	}
	// lock した行なら、もう確保しているものを使う。2 つに分かれると、片方の変更が消える。
	byKey := q.One() && len(q.Same) == t.Keys && q.Same[0] == keys[0]

	ask := params
	if !q.One() {
		ask = append(append([]string{}, params...), "limit: i64")
	}
	g.p("fn rt_%sask_%s(%s) {", form, name, with(ask))
	if lock && byKey {
		g.p("  if rt_find_%s(%s) != 0 {", t.Name, with(args))
		g.p("    rt_lock_asked(0)")
		g.p("    return")
		g.p("  }")
		g.p("  rt_lock_asked(1)")
	}
	g.p("  rt_sql_next(\"\")")
	put("SELECT " + strings.Join(columns, ",") + " FROM " + quote(t.Name))
	for i, f := range q.Args() {
		if f == q.In {
			put(map[bool]string{true: " WHERE ", false: " AND "}[i == 0] + quote(f.Name) + " IN (")
			g.p("  let size = load64(k_%s)", f.Name)
			g.p("  if size == 0 { rt_raw(\"NULL\") }") // どの行とも等しくない
			g.p("  for i in 0..size {")
			g.p("    rt_room(%d)", scratch)
			g.p("    if i > 0 { rt_raw(\",\") }")
			switch at := fmt.Sprintf("k_%s + 8 + i * %d", f.Name, words(f)*8); f.Expr.Name {
			case "str", "id":
				g.p("    rt_sql_%[2]s(make_str(load64(%[1]s), load64(%[1]s + 8)))", at, f.Expr.Name)
			case "bool":
				g.p("    rt_sql_bool(load64(%s) != 0)", at)
			default:
				g.p("    rt_sql_%s(load64(%s))", f.Expr.Name, at)
			}
			g.p("  }")
			g.p("  rt_room(RT_SQL_MARGIN)")
			put(")")
			continue
		}
		op := "="
		if f == q.Next {
			op = map[string]string{"first": ">", "last": "<"}[q.Kind]
		}
		put(map[bool]string{true: " WHERE ", false: " AND "}[i == 0] + quote(f.Name) + op)
		g.p("  rt_sql_%s(k_%s)", f.Expr.Name, f.Name)
	}
	if !q.One() {
		var order []string
		for _, f := range keys {
			order = append(order, quote(f.Name)+map[bool]string{true: " DESC"}[q.Kind == "last"])
		}
		put(" ORDER BY " + strings.Join(order, ","))
		if q.In == nil { // get_all は、リストの長さより多くならない
			put(" LIMIT ")
			// list は、上限を超えていないかを知るために、1 行多く読む。
			g.p("  rt_raw_i32(limit%s)", map[bool]string{true: " + 1"}[q.Kind == "list"])
		}
	}
	if lock {
		put(" FOR UPDATE")
	}
	g.p("}")

	if form == "" && g.texts[q.Func] {
		g.takeDirect(t, q, known, with(params), with(args))
	}
	if form == "" && !g.rows[q.Func] {
		return
	}

	fill := func(indent string) {
		for _, f := range t.Fields {
			if unused[f] {
				if lock { // 保存するときに、変わっていないと分かるように、控えと同じ値にしておく
					g.p("%sv.%s = %s", indent, f.Name, blank(f))
				}
			} else if known[f] {
				g.p("%sv.%[2]s = k_%[2]s", indent, f.Name)
			} else if f.Expr.Opt {
				g.p("%sif rt_db_null() { v.%[2]s = none } else { v.%[2]s = rt_db_%[3]s() }", indent, f.Name, f.Expr.Name)
			} else {
				g.p("%sv.%s = rt_db_%s()", indent, f.Name, f.Expr.Name)
			}
		}
	}
	if q.One() {
		g.p("fn rt_%stake_%s(%s) -> %s {", form, name, with(params, "missing: str"), t.Name)
		if lock && byKey {
			g.p("  if !rt_lock_sent() { return at(rt_find_%s(%s)) }", t.Name, with(args))
		}
		g.p("  rt_db_query()")
		g.p("  if !rt_db_row() { rt_db_missing(missing) }")
		g.p("  let p = alloc(%d)", map[bool]int{false: size, true: size * 2}[lock])
		g.p("  let mut v = rt_row_%s(p)", t.Name)
		fill("  ")
		g.p("  rt_db_last()")
		if lock {
			g.p("  let have = rt_find_%s(%s)", t.Name, list(keys, "v."))
			g.p("  if have != 0 { return at(have) }")
			g.p("  copy(p + %d, p, %d)", size, size)
			g.p("  rt_db_track(%d, p)", id)
		}
		g.p("  return v")
		g.p("}")
		g.p("fn rt_%s%s(%s) -> %s {", form, name, with(params, "missing: str"), t.Name)
		g.p("  rt_%sask_%s(%s)", form, name, with(args))
		g.p("  return rt_%stake_%s(%s)", form, name, with(args, "missing"))
		g.p("}")
		return
	}

	g.p("fn rt_%stake_%s(%s) -> i64 {", form, name, with(params, "dst: i64", "limit: i64"))
	g.p("  rt_db_query()")
	g.p("  let mut n = 0")
	g.p("  while rt_db_row() {")
	g.p("    if n == limit { panic(\"%s.%s の行数が、リストの上限を超えました\") }", t.Name, q.Kind)
	g.p("    let mut p = alloc(%d)", map[bool]int{false: size, true: size * 2}[lock])
	g.p("    let mut v = rt_row_%s(p)", t.Name)
	fill("    ")
	if lock {
		g.p("    let have = rt_find_%s(%s)", t.Name, list(keys, "v."))
		g.p("    if have != 0 { p = have } else {")
		g.p("      copy(p + %d, p, %d)", size, size)
		g.p("      rt_db_track(%d, p)", id)
		g.p("    }")
	}
	g.p("    n = n + 1")
	g.p("    store64(dst + n * 8, p)")
	g.p("  }")
	g.p("  store64(dst, n)")
	g.p("  return dst")
	g.p("}")
	g.p("fn rt_%s%s(%s) -> i64 {", form, name, with(params, "dst: i64", "limit: i64"))
	g.p("  rt_%sask_%s(%s)", form, name, with(args, "limit"))
	g.p("  return rt_%stake_%s(%s)", form, name, with(args, "dst", "limit"))
	g.p("}")
}

// table は、テーブル 1 つ分の操作を、SQL を送る関数として作る。
func (g *generator) table(id int, t *syntax.Table) {
	keys, values := t.Fields[:t.Keys], t.Fields[t.Keys:]
	put := func(indent, text string) { g.p("%srt_raw(%q)", indent, text) }
	value := func(indent string, f *syntax.Field, expr string) {
		if f.Expr.Opt {
			g.p("%sif %s == none { rt_raw(\"NULL\") } else {", indent, expr)
			g.p("%s  let x_%s = %s else fail Internal", indent, f.Name, expr)
			g.p("%s  rt_sql_%s(x_%s)", indent, f.Expr.Name, f.Name)
			g.p("%s}", indent)
			return
		}
		g.p("%srt_sql_%s(%s)", indent, f.Expr.Name, expr)
	}
	differs := func(f *syntax.Field) string {
		if f.Expr.Opt { // 箱の場所が違っても、中身は同じかもしれない
			return fmt.Sprintf("!rt_same_%[2]s(v.%[1]s, old.%[1]s)", f.Name, f.Expr.Name)
		}
		return fmt.Sprintf("v.%[1]s != old.%[1]s", f.Name)
	}
	params := func(fields []*syntax.Field) string {
		var parts []string
		for _, f := range fields {
			parts = append(parts, fmt.Sprintf("k_%s: %s", f.Name, f.Expr.Name))
		}
		return strings.Join(parts, ", ")
	}
	where := func(indent string, fields []*syntax.Field, prefix string) {
		for i, f := range fields {
			put(indent, map[bool]string{true: " WHERE ", false: " AND "}[i == 0]+quote(f.Name)+"=")
			value(indent, f, prefix+f.Name)
		}
	}
	var columns []string
	size := 0 // 行のバイト数
	for _, f := range t.Fields {
		columns = append(columns, quote(f.Name))
		size += words(f) * 8
	}
	names := strings.Join(columns, ",")
	var queries []*syntax.Query
	deletes := map[int]bool{}

	g.p("fn rt_row_%s(p: i64) -> %s { return at(p) }", t.Name, t.Name)

	// この処理の中で lock した行を探す。なければ 0。
	var same []string
	for _, f := range keys {
		same = append(same, fmt.Sprintf("have.%s == k_%s", f.Name, f.Name))
	}
	g.p("fn rt_find_%s(%s) -> i64 {", t.Name, params(keys))
	g.p("  let mut i = 0")
	g.p("  while i < rt_w.rows {")
	g.p("    let p = rt_w_address() + RT_W_ROWS + i * 16")
	g.p("    if load64(p) == %d {", id)
	g.p("      let have = rt_row_%s(load64(p + 8))", t.Name)
	g.p("      if %s { return load64(p + 8) }", strings.Join(same, " && "))
	g.p("    }")
	g.p("    i = i + 1")
	g.p("  }")
	g.p("  return 0")
	g.p("}")

	for method, counts := range g.used[t.Name] {
		for n := range maxArgs {
			if q := t.Query(method, n); q != nil && q.Func != "" && counts>>n&1 != 0 {
				queries = append(queries, q)
			}
			if (method == "delete" || method == "delete_all") && counts>>n&1 != 0 && n >= 1 && n <= t.Keys {
				deletes[n] = true
			}
		}
	}
	lockOr := g.used[t.Name]["lock_or"] != 0
	if lockOr && g.used[t.Name]["lock"]>>t.Keys&1 == 0 {
		q := t.Query("lock", t.Keys)
		g.rows[q.Func] = true
		queries = append(queries, q)
	}
	sort.Slice(queries, func(i, j int) bool { return queries[i].Func < queries[j].Func })
	for _, q := range queries {
		g.query(id, t, q)
	}

	// 消した行を lock していたら、もう保存しない。
	for n := range maxArgs {
		if !deletes[n] {
			continue
		}
		g.p("fn rt_delete_%s_%d(%s) {", t.Name, n, params(keys[:n]))
		g.p("  let mut i = 0")
		g.p("  while i < rt_w.rows {")
		g.p("    let p = rt_w_address() + RT_W_ROWS + i * 16")
		g.p("    if load64(p) == %d {", id)
		g.p("      let have = rt_row_%s(load64(p + 8))", t.Name)
		g.p("      if %s { store64(p, -1) }", strings.Join(same[:n], " && "))
		g.p("    }")
		g.p("    i = i + 1")
		g.p("  }")
		g.p("  rt_sql_next(\"\")")
		put("  ", "DELETE FROM "+quote(t.Name))
		where("  ", keys[:n], "k_")
		g.p("}")
	}

	// lock_or は、行がなければ作ってから、確保して読む。INSERT と SELECT を続けて送るので、1 往復で済む。
	// 行があったときの「UPDATE key=key」は、何も変えずに行を確保する。
	if lockOr {
		g.p("fn rt_ask_lock_or_%s(v: %s) {", t.Name, t.Name)
		g.p("  if rt_find_%s(%s) == 0 {", t.Name, list(keys, "v."))
		g.p("    rt_sql_next(\"\")")
		put("    ", "INSERT INTO "+quote(t.Name)+" ("+names+") VALUES (")
		for i, f := range t.Fields {
			if i > 0 {
				put("    ", ",")
			}
			value("    ", f, "v."+f.Name)
		}
		put("    ", fmt.Sprintf(") ON DUPLICATE KEY UPDATE %[1]s=%[1]s", quote(keys[0].Name)))
		g.p("  }")
		g.p("  rt_ask_lock_%s(%s)", t.Name, list(keys, "v."))
		g.p("}")
		g.p("fn rt_take_lock_or_%[1]s(v: %[1]s, duplicate: str) -> %[1]s { return rt_take_lock_%[1]s(%[2]s, duplicate) }", t.Name, list(keys, "v."))
		g.p("fn rt_lock_or_%[1]s(v: %[1]s, duplicate: str) -> %[1]s {", t.Name)
		g.p("  rt_ask_lock_or_%s(v)", t.Name)
		g.p("  return rt_take_lock_or_%s(v, duplicate)", t.Name)
		g.p("}")
	}

	insert := func(kind int, name, tail string) {
		g.p("  if rt_sql_join(%d, %s) {", kind, name)
		put("    ", ",(")
		g.p("  } else {")
		g.p("    rt_sql_next(%s)", name)
		put("    ", "INSERT INTO "+quote(t.Name)+" ("+names+") VALUES (")
		g.p("  }")
		for i, f := range t.Fields {
			if i > 0 {
				put("  ", ",")
			}
			value("  ", f, "v."+f.Name)
		}
		put("  ", ")")
		g.p("  rt_sql_joinable(%d, %s, %q)", kind, name, tail)
		if name == "limit" {
			g.p("  rt_sql_limit()")
		}
	}
	g.p("fn rt_insert_%s(v: %s, duplicate: str) {", t.Name, t.Name)
	insert(id*2+1, "duplicate", "")
	g.p("}")

	addable := len(values) > 0
	for _, f := range values {
		addable = addable && !f.Expr.Opt && (f.Expr.Name == "i64" || f.Expr.Name == "i32")
	}
	if addable {
		var sets []string
		for _, f := range values {
			sets = append(sets, fmt.Sprintf("%[1]s=%[2]s.%[1]s+new.%[1]s", quote(f.Name), quote(t.Name)))
		}
		g.p("fn rt_add_%s(v: %s, limit: str) {", t.Name, t.Name)
		g.p("  if rt_find_%s(%s) != 0 { panic(\"lock した行に add は使えません。変数のほうを書き換えます\") }", t.Name, list(keys, "v."))
		insert(id*2+2, "limit", " AS new ON DUPLICATE KEY UPDATE "+strings.Join(sets, ","))
		g.p("}")
	}

	// 読んだときの控え (old) と比べて、変わった項目だけを書く。
	g.p("fn rt_save_%s(p: i64) {", t.Name)
	if len(values) > 0 {
		g.p("  let v = rt_row_%s(p)", t.Name)
		g.p("  let old = rt_row_%s(p + %d)", t.Name, size)
		var any []string
		for _, f := range values {
			any = append(any, differs(f))
		}
		g.p("  if !(%s) { return }", strings.Join(any, " || "))
		var changed []string
		for _, f := range values {
			if f.Unique {
				changed = append(changed, differs(f))
			}
		}
		if changed != nil { // 他の行と同じ値に変えようとしたら、422 Duplicate
			g.p("  if %s { rt_sql_next(\"Duplicate\") } else { rt_sql_next(\"\") }", strings.Join(changed, " || "))
		} else {
			g.p("  rt_sql_next(\"\")")
		}
		put("  ", "UPDATE "+quote(t.Name)+" SET ")
		g.p("  let mut first = true")
		for _, f := range values {
			g.p("  if %s {", differs(f))
			g.p("    if !first { rt_raw(\",\") }")
			g.p("    first = false")
			put("    ", quote(f.Name)+"=")
			value("    ", f, "v."+f.Name)
			g.p("  }")
		}
		where("  ", keys, "v.")
		g.p("  copy(p + %d, p, %d)", size, size)
	}
	g.p("}")
}

// list は、項目の名前に prefix を付けて、カンマでつなぐ。
func list(fields []*syntax.Field, prefix string) string {
	var names []string
	for _, f := range fields {
		names = append(names, prefix+f.Name)
	}
	return strings.Join(names, ", ")
}

// blank は、項目の型の、空の値。
func blank(f *syntax.Field) string {
	switch {
	case f.Expr.Opt:
		return "none"
	case f.Expr.Name == "str":
		return `""`
	case f.Expr.Name == "bool":
		return "false"
	}
	return "0"
}

func words(f *syntax.Field) int {
	if f.Expr.Name == "str" || f.Expr.Name == "id" {
		return 2
	}
	return 1
}
