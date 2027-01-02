// Package server は、api の宣言から zuno のコードを生成する。
//
// たとえば api /add (a: i64) -> { sum: i64 } からは、「a だけを読む JSON パーサ」
// 「sum だけを書く処理」「/add を見分ける処理」を作る。どんな項目があるかを
// コンパイル時に知っているので、実行時に型を調べる必要がない。
package server

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"zuno/internal/syntax"
)

type generator struct {
	file    *syntax.File
	structs map[string]*syntax.Struct
	out     strings.Builder
	readers map[string]int // 型 -> 生成した読み取り関数の番号
	writers map[string]int
	queue   []func()                  // これから生成する関数
	zones   []string                  // 使うタイムゾーン
	db      []int                     // データベースを使う api の番号
	used    map[string]map[string]int // テーブルの名前 -> 使っている操作 -> 引数の数のビット
	texts   map[string]bool           // JSON のまま返す読み取りに使う関数の名前
	rows    map[string]bool           // 構造体に組み立てる読み取りに使う関数の名前

	// 使う項目 (columns.go)。テーブルの項目の順に、1 ビットずつ
	locked map[string]uint64            // テーブルの名前 -> 確保した行の、使う項目
	cuts   map[string]map[string]uint64 // 関数の名前 -> 読み方の種類 -> 使う項目
}

// Generate は、file の api を関数に変え、残りの処理を zuno のコードとして返す。
func Generate(file *syntax.File) (string, error) {
	g := &generator{
		file:    file,
		structs: map[string]*syntax.Struct{},
		readers: map[string]int{},
		writers: map[string]int{},
		used:    map[string]map[string]int{},
		texts:   map[string]bool{},
		rows:    map[string]bool{},
	}
	for _, s := range file.Structs {
		g.structs[s.Name] = s
	}
	direct := make([]map[string]bool, len(file.APIs))
	for i, api := range file.APIs {
		direct[i] = g.direct(api)
	}
	g.columns(file)
	g.collect(file)
	for _, e := range file.Events {
		for _, f := range e.Fields {
			g.nameRecords(f.Expr)
		}
	}

	if file.Calls["local"] {
		if s := g.structs[localTime.Name]; s != nil {
			return "", syntax.Errorf(s.Pos, "LocalTime は local が返す型の名前なので、使えません")
		}
		g.structs[localTime.Name] = localTime
		copied := *localTime // 検査で大きさなどが書き込まれるので、使い回さない
		file.Structs = append(file.Structs, &copied)
	}
	if err := g.times(); err != nil {
		return "", err
	}
	if err := g.masters(); err != nil {
		return "", err
	}

	paths := map[string]int{}
	reach := newReach(file)
	for i, api := range file.APIs {
		if _, dup := paths[api.Path]; dup {
			return "", syntax.Errorf(api.Pos, "api %s が 2 回定義されています", api.Path)
		}
		paths[api.Path] = i

		for _, p := range api.Params {
			g.nameRecords(p.Expr)
			if err := g.known(p.Expr); err != nil {
				return "", err
			}
		}
		if api.Result != nil {
			g.nameRecords(api.Result)
			if err := g.known(api.Result); err != nil {
				return "", err
			}
			if api.Result.Name == "" || g.structs[api.Result.Name] == nil {
				return "", syntax.Errorf(api.Result.Pos, "api の戻り値は構造体か { 名前: 型 } にします")
			}
		}
		params := api.Params
		if api.Auth != nil {
			params = append([]*syntax.Field{api.Auth}, params...)
		}
		file.Funcs = append(file.Funcs, &syntax.Func{
			Pos: api.Pos, Name: fmt.Sprintf("rt_api_%d", i),
			Params: params, Result: api.Result, Body: api.Body, Sys: api.Sys,
		})
		db, tx := reach.api(api)
		g.endpoint(i, api, db, tx, direct[i])
		if db {
			g.db = append(g.db, i)
		}
	}
	for _, e := range file.Events {
		t := &syntax.TypeExpr{Pos: e.Pos, Name: e.Name}
		if err := g.known(t); err != nil {
			return "", err
		}
		// 前半は決まった文字なので、コンパイル時につなげておく。
		g.p("fn rt_event_%s(v: %s) {", e.Name, e.Name)
		g.p("  rt_log_begin(%q)", `{"event":"`+e.Name+`","id":"`)
		g.p("  %s", g.write(t, "v", false))
		g.p("  rt_log_end()")
		g.p("}")
	}
	g.route(paths)
	for i, t := range file.Tables {
		if t.Master {
			continue
		}
		size := 0
		for _, f := range t.Fields {
			size += 3*len(quote(f.Name)) + 100
		}
		if size > sqlMargin {
			return "", syntax.Errorf(t.Pos, "%s の項目が多すぎます", t.Name)
		}
		g.table(i, t)
	}
	g.p("fn rt_save_row(table: i64, p: i64) {")
	for i, t := range file.Tables {
		if !t.Master {
			g.p("  if table == %d { rt_save_%s(p) }", i, t.Name)
		}
	}
	g.p("}")
	for len(g.queue) > 0 {
		next := g.queue[0]
		g.queue = g.queue[1:]
		next()
	}
	g.p("fn rt_uses_token() -> bool { return %v }", UsesToken(file))
	g.p("fn rt_uses_db() -> bool { return %v }", len(g.db) > 0)
	minVersion, keep := int64(0), int64(0)
	for _, api := range file.APIs {
		if api.Once {
			keep = 3 * 86400
		}
	}
	if file.Config != nil {
		minVersion = file.Config.MinVersion
		if keep > 0 && file.Config.Keep > 0 {
			keep = file.Config.Keep
		}
	}
	g.p("fn rt_keep_seconds() -> i64 { return %d }", keep)
	g.p("fn rt_min_version() -> i64 { return %d }", minVersion)
	g.p("fn main() { rt_serve() }")
	return g.out.String(), nil
}

// UsesMaster は、マスターデータを使うプログラムか。
func UsesMaster(file *syntax.File) bool {
	for _, t := range file.Tables {
		if t.Master {
			return true
		}
	}
	return false
}

// UsesToken は、トークンを作るか確かめるプログラムか。そのときだけ、起動時に鍵を求める。
func UsesToken(file *syntax.File) bool {
	for _, api := range file.APIs {
		if api.Auth != nil {
			return true
		}
	}
	return file.Calls["issue_token"]
}

func (g *generator) p(format string, args ...any) {
	fmt.Fprintf(&g.out, format+"\n", args...)
}

// nameRecords は、{ a: i64 } のような名前のない型に名前を付ける。
func (g *generator) nameRecords(t *syntax.TypeExpr) {
	if t.Elem != nil {
		g.nameRecords(t.Elem)
		return
	}
	if t.Name != "" {
		return
	}
	s := &syntax.Struct{Pos: t.Pos, Name: fmt.Sprintf("RtRecord%d", len(g.structs)), Fields: t.Fields}
	g.structs[s.Name] = s // 中の型に、同じ番号を使わないように、先に登録する
	for _, f := range s.Fields {
		g.nameRecords(f.Expr)
	}
	g.file.Structs = append(g.file.Structs, s)
	t.Name, t.Fields = s.Name, nil
}

// known は、生成を始める前に、型が定義されていて自分自身を含まないことを確かめる。
func (g *generator) known(t *syntax.TypeExpr) error {
	var visit func(t *syntax.TypeExpr, path []string) error
	visit = func(t *syntax.TypeExpr, path []string) error {
		if t.Elem != nil {
			return visit(t.Elem, path)
		}
		switch t.Name {
		case "i64", "i32", "id", "bool", "str", "Instant", "GameDay":
			return nil
		}
		s := g.structs[t.Name]
		if s == nil {
			return syntax.Errorf(t.Pos, "型 %s はありません", t)
		}
		for _, name := range path {
			if name == t.Name {
				return syntax.Errorf(s.Pos, "%s は自分自身を含んでいます。最大の大きさが決まらないため使えません", t.Name)
			}
		}
		if len(s.Fields) > 63 {
			return syntax.Errorf(s.Pos, "api で使う型の項目は 63 個までです")
		}
		for _, f := range s.Fields {
			if err := visit(f.Expr, append(path, t.Name)); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(t, nil)
}

// endpoint は、api 1 つ分の「読む -> 呼ぶ -> 書く」を作る。
// db と tx は reach.api の結果。direct は、結果のうち、もう JSON になっている項目。
func (g *generator) endpoint(i int, api *syntax.API, db, tx bool, direct map[string]bool) {
	params := &syntax.Struct{Pos: api.Pos, Name: fmt.Sprintf("RtParams%d", i), Fields: api.Params}
	g.structs[params.Name] = params
	g.file.Structs = append(g.file.Structs, params)

	var args []string
	if api.Auth != nil {
		args = append(args, "player")
	}
	for _, f := range api.Params {
		args = append(args, "v."+f.Name)
	}
	call := fmt.Sprintf("rt_api_%d(%s)", i, strings.Join(args, ", "))

	g.p("fn rt_call_%d() {", i)
	if api.Auth != nil {
		// 本文を展開したり読んだりする前に、相手を確かめる。
		g.p("  let player = rt_auth()")
	}
	g.p("  rt_status = 400")
	g.p("  if rt_packed { rt_unpack() }")
	if len(api.Params) == 0 {
		// 引数がなければ、空の本文も許す。
		g.p("  if rt_js != rt_js_end {")
		g.p("    %s", g.read(&syntax.TypeExpr{Name: params.Name}))
		g.p("  }")
	} else {
		g.p("  let v = %s", g.read(&syntax.TypeExpr{Name: params.Name}))
	}
	g.p("  rt_json_finish()")
	g.p("  rt_status = 422")
	if db {
		g.p("  rt_db_start(%v, %v)", tx, api.Once)
	}
	reply := "rt_put(\"{}\")"
	if api.Result == nil {
		g.p("  %s", call)
	} else {
		g.p("  let r = %s", call)
		reply = g.writeResult(i, api.Result, direct)
	}
	if db {
		g.p("  rt_db_reply()")
	}
	g.p("  %s", reply)
	if db {
		g.p("  rt_db_commit()")
	}
	g.p("}")
}

// route は、パスから api の番号を引く関数と、番号から呼び出す関数を作る。
func (g *generator) route(paths map[string]int) {
	byLen := map[int][]string{}
	for path := range paths {
		byLen[len(path)] = append(byLen[len(path)], path)
	}
	var lens []int
	for n, list := range byLen {
		lens = append(lens, n)
		sort.Strings(list)
	}
	sort.Ints(lens)

	// 長さで絞り込んでから中身を比べる。
	g.p("fn rt_route(path: str) -> i64 {")
	for _, n := range lens {
		g.p("  if path.len == %d {", n)
		for _, path := range byLen[n] {
			g.p("    if path == %s { return %d }", strconv.Quote(path), paths[path])
		}
		g.p("  }")
	}
	g.p("  return -1")
	g.p("}")

	g.p("fn rt_route_db(route: i64) -> bool {")
	for _, i := range g.db {
		g.p("  if route == %d { return true }", i)
	}
	g.p("  return false")
	g.p("}")

	g.p("fn rt_call(route: i64) {")
	for i := range len(paths) {
		g.p("  if route == %d {", i)
		g.p("    rt_call_%d()", i)
		g.p("    return")
		g.p("  }")
	}
	g.p("  rt_step(route)") // 負の番号は、データベースのための作業
	g.p("}")
}

// present は、i64? に対する i64。
func present(t *syntax.TypeExpr) *syntax.TypeExpr {
	inner := *t
	inner.Opt = false
	return &inner
}

// typeKey は、読む関数を使い回すための名前。i32(0..) と i32 は、型は同じでも読む関数は違う。
func typeKey(t *syntax.TypeExpr) string {
	key := t.Name
	switch {
	case t.Elem != nil:
		key = fmt.Sprintf("[%s; %d]", typeKey(t.Elem), t.Cap)
	case t.Range:
		key += fmt.Sprintf("(%d..%d)", t.Min, t.Max)
	case t.Cap > 0:
		key += fmt.Sprintf("(%d)", t.Cap)
	}
	if t.Opt {
		key += "?"
	}
	return key
}

// read は、型 t の値を JSON から読む式を返す。
func (g *generator) read(t *syntax.TypeExpr) string {
	if t.Opt {
		key := typeKey(t)
		if _, ok := g.readers[key]; !ok {
			g.readers[key] = len(g.readers)
			n := g.readers[key]
			g.queue = append(g.queue, func() {
				g.p("fn rt_read_%d() -> %s {", n, t)
				g.p("  if rt_json_null() { return none }")
				g.p("  return %s", g.read(present(t)))
				g.p("}")
			})
		}
		return fmt.Sprintf("rt_read_%d()", g.readers[key])
	}
	switch t.Name {
	case "i64", "i32", "id", "bool", "str", "Instant", "GameDay":
		switch {
		case t.Range:
			return fmt.Sprintf("rt_json_%s_in(%d, %d)", t.Name, t.Min, t.Max)
		case t.Cap > 0:
			return fmt.Sprintf("rt_json_str_in(%d)", t.Cap)
		}
		return "rt_json_" + t.Name + "()"
	}
	key := typeKey(t)
	if _, ok := g.readers[key]; !ok {
		g.readers[key] = len(g.readers)
		n := g.readers[key]
		g.queue = append(g.queue, func() { g.reader(n, t) })
	}
	return fmt.Sprintf("rt_read_%d()", g.readers[key])
}

// expect は、次の文字が c であることを確かめるコードを作る。
// 空白がない普通の JSON では、関数を呼ばずに済む。
func (g *generator) expect(indent string, c rune) {
	g.p("%sif load8(rt_js) == '%c' { rt_js = rt_js + 1 } else { rt_json_expect('%c') }", indent, c, c)
}

func (g *generator) commaOrBreak(indent string) {
	g.p("%sif load8(rt_js) == ',' { rt_js = rt_js + 1 } else if !rt_json_accept(',') { break }", indent)
}

// sameBytes は、場所 p から text が並んでいるかを調べる条件を作る。
func sameBytes(text string) string {
	var conds []string
	for off := 0; off < len(text); off += 8 {
		var want, mask uint64
		part := text[off:min(off+8, len(text))]
		for i := range len(part) {
			want |= uint64(part[i]) << (8 * i)
			mask |= 0xff << (8 * i)
		}
		load := fmt.Sprintf("load64(p + %d)", off)
		if len(part) < 8 {
			load += fmt.Sprintf(" & %d", int64(mask))
		}
		conds = append(conds, fmt.Sprintf("%s == %d", load, int64(want)))
	}
	return strings.Join(conds, " && ")
}

func (g *generator) reader(n int, t *syntax.TypeExpr) {
	g.p("fn rt_read_%d() -> %s {", n, t)
	g.p("  let mut v: %s = uninit()", t)
	if t.Elem != nil {
		g.expect("  ", '[')
		g.p("  if rt_json_accept(']') { return v }")
		g.p("  while true {")
		g.p("    if v.len == %d { throw(\"BadRequest\") }", t.Cap)
		g.p("    v.push(%s)", g.read(t.Elem))
		g.commaOrBreak("    ")
		g.p("  }")
		g.expect("  ", ']')
		g.p("  return v")
		g.p("}")
		return
	}

	fields := g.structs[t.Name].Fields
	g.p("  let mut seen = 0") // 読んだ項目を、1 ビットずつ記録する
	all := int64(uint64(1)<<len(fields) - 1)
	needed := all // 省略できない項目
	for i, f := range fields {
		if f.Expr.Opt {
			needed &^= 1 << i
			g.p("  v.%s = none", f.Name)
		}
	}
	// 一番速い道: 項目が宣言の順に、空白なしで並んでいる場合。SDK や多くのライブラリはこの形で送る。
	// {"name": や ,"name": の並びを、8 バイトずつ整数としてまとめて比べる。外れたら、続きを下で読む。
	for i, f := range fields {
		key := map[bool]string{true: "{", false: ","}[i == 0] + `"` + f.Name + `":`
		g.p("  if seen == %d {", int64(1)<<i-1)
		g.p("    let p = rt_js")
		g.p("    if %s {", sameBytes(key))
		g.p("      rt_js = p + %d", len(key))
		g.p("      v.%s = %s", f.Name, g.read(f.Expr))
		g.p("      seen = %d", int64(uint64(1)<<(i+1)-1))
		g.p("    }")
		g.p("  }")
	}
	g.p("  let mut more = true")
	g.p("  if seen == 0 {")
	g.expect("    ", '{')
	g.p("    more = !rt_json_accept('}')")
	g.p("  } else if load8(rt_js) == '}' {")
	g.p("    rt_js = rt_js + 1")
	g.p("    more = false")
	g.p("  } else if !rt_json_accept(',') {")
	g.p("    rt_json_expect('}')")
	g.p("    more = false")
	g.p("  }")
	g.p("  if more {")
	g.p("    while true {")
	g.p("      let mut field = -1")
	if len(fields) > 0 {
		// 速い道: "name": の並びを、8 バイトずつ整数としてまとめて比べる。
		g.p("      if load8(rt_js) <= ' ' { rt_ws() }")
		g.p("      let p = rt_js")
		for i, f := range fields {
			key := `"` + f.Name + `":`
			g.p("      %sif %s {", map[bool]string{true: "} else "}[i > 0], sameBytes(key))
			g.p("        field = %d", i)
			g.p("        rt_js = p + %d", len(key))
		}
		g.p("      }")
	}
	// 遅い道: 空白や \ が入っている場合と、知らない項目。
	g.p("      if field < 0 {")
	g.p("        let key = rt_json_str()")
	g.p("        rt_json_expect(':')")
	for i, f := range fields {
		g.p("        if key == \"%s\" { field = %d }", f.Name, i)
	}
	g.p("        if field < 0 { rt_json_unknown(key) }")
	g.p("      }")
	for i, f := range fields {
		bit := int64(1) << i
		g.p("      %sif field == %d {", map[bool]string{true: "} else "}[i > 0], i)
		g.p("        if seen & %d != 0 { throw(\"BadRequest\") }", bit)
		g.p("        seen = seen | %d", bit)
		g.p("        v.%s = %s", f.Name, g.read(f.Expr))
	}
	if len(fields) > 0 {
		g.p("      } else {")
		g.p("        rt_json_skip(0)")
		g.p("      }")
	} else {
		g.p("      rt_json_skip(0)")
	}
	g.commaOrBreak("      ")
	g.p("    }")
	g.expect("    ", '}')
	g.p("  }")
	if needed == all && len(fields) > 0 {
		g.p("  if seen != %d { rt_json_missing() }", all)
	} else if needed != 0 {
		g.p("  if seen & %d != %d { rt_json_missing() }", needed, needed)
	}
	g.p("  return v")
	g.p("}")
}

// ---- JSON を書く ----
//
// 数や記号の長さは、コンパイルのときに最大が分かる。分からないのは、文字列とリストだけ。
// そこで、次の文字列かリストまでに書く分をまとめて 1 回だけ、空きがあるかを調べる。

// sqlMargin は、1 つの SQL の、文字列の値を除いた長さの上限。mysql.zn の RT_SQL_MARGIN より小さくする。
const sqlMargin = 60000

// fixedMax より長くなりうる型は、まとめて調べない。
const fixedMax = 4096

// scratch は、数を書くときに、後ろに使う作業場所。
const scratch = 64

// fixed は、型 t の値の JSON が、必ず収まる長さを返す。文字列やリストを含むなら ok は false。
func (g *generator) fixed(t *syntax.TypeExpr) (size int, ok bool) {
	if t.Opt {
		size, ok = g.fixed(present(t))
		return max(size, len("null")), ok
	}
	if size := syntax.JSONSize(t.Name); size > 0 {
		return size, true
	}
	if t.Elem != nil || g.structs[t.Name] == nil {
		return 0, false
	}
	fields := g.structs[t.Name].Fields
	for _, text := range recordTexts(fields) {
		size += len(text)
	}
	for _, f := range fields {
		n, ok := g.fixed(f.Expr)
		if !ok {
			return 0, false
		}
		size += n
	}
	return size, size <= fixedMax
}

// write は、値を書く呼び出しを返す。raw なら、空きは調べてある。
func (g *generator) write(t *syntax.TypeExpr, value string, raw bool) string {
	if !t.Opt {
		switch t.Name {
		case "i64", "i32", "id", "bool", "Instant", "GameDay":
			if !raw {
				panic("server: 空きを調べていません")
			}
			return fmt.Sprintf("rt_raw_%s(%s)", t.Name, value)
		case "str":
			return fmt.Sprintf("rt_put_str(%s)", value)
		}
	}
	key := t.String()
	if raw {
		key = "raw " + key
	}
	if _, ok := g.writers[key]; !ok {
		g.writers[key] = len(g.writers)
		n := g.writers[key]
		g.queue = append(g.queue, func() { g.writer(n, t, raw) })
	}
	return fmt.Sprintf("rt_write_%d(%s)", g.writers[key], value)
}

// part は、値の一部を書く。終わったときに、さらに rest バイトの空きがあるようにする。
// どの書き方も、終わったときに scratch に近い空きを残すので、rest がごく短ければ、調べ直さない。
func (g *generator) part(indent string, t *syntax.TypeExpr, value string, rest int) {
	if _, ok := g.fixed(t); ok {
		g.p("%s%s", indent, g.write(t, value, true))
	} else if t.Name == "str" && !t.Opt {
		g.p("%srt_put_str_then(%s, %d)", indent, value, rest+2)
	} else {
		g.p("%s%s", indent, g.write(t, value, false))
		if rest > 0 {
			g.p("%srt_room(%d)", indent, rest)
		}
	}
}

func (g *generator) writer(n int, t *syntax.TypeExpr, raw bool) {
	g.p("fn rt_write_%d(v: %s) {", n, t)
	defer g.p("}")
	size, fixed := g.fixed(t)
	switch {
	case t.Opt:
		if !raw {
			g.p("  rt_room(%d)", size+scratch)
		}
		g.p("  if v == none {")
		g.p("    rt_raw(\"null\")")
		g.p("    return")
		g.p("  }")
		g.p("  let x = v else fail Internal")
		g.p("  %s", g.write(present(t), "x", fixed))
		return

	case t.Elem != nil:
		// 長さが決まっている要素なら、全部の分を先に調べる。足りなければ、本当に超えるかを 1 つずつ調べる。
		size, fixed := g.fixed(t.Elem)
		size += len(",") + scratch
		g.p("  rt_room(%d)", size)
		g.p("  rt_raw(\"[\")")
		if fixed {
			g.p("  let enough = v.len * %d + %d <= rt_out_end - rt_out", size-scratch, size)
		}
		g.p("  let mut first = true")
		g.p("  for x in v {")
		if fixed {
			g.p("    if !enough { rt_room(%d) }", size)
		}
		g.p("    if first { first = false } else {")
		g.p("      store8(rt_out, ',')")
		g.p("      rt_out = rt_out + 1")
		g.p("    }")
		rest := size
		if t.Elem.Elem == nil && !t.Elem.Opt && !fixed && t.Elem.Name != "str" {
			rest = 0 // 構造体を書いた後は、カンマと ] の分は必ずある。次の構造体は、自分で調べる
		}
		g.part("    ", t.Elem, "x", rest)
		g.p("  }")
		g.p("  rt_raw(\"]\")")
		return
	}

	g.record(g.structs[t.Name].Fields, nil, raw)
}

// record は、構造体 v を書く。direct は、もう JSON になっている項目 (direct.go)。
func (g *generator) record(fields []*syntax.Field, direct map[string]bool, raw bool) {
	// 項目名と記号は、あらかじめつなげておき、8 バイトずつ整数として書く。
	texts := recordTexts(fields)
	rest := roomFor(texts, func(i int) (int, bool) {
		if direct[fields[i].Name] {
			return 0, false
		}
		return g.fixed(fields[i].Expr)
	})
	if !raw {
		g.p("  rt_room(%d)", rest[0])
	}
	for i, text := range texts {
		g.text("  ", i, text)
		switch {
		case i == len(fields):
		case direct[fields[i].Name]:
			g.p("  rt_put_text(address(v.%s), %d)", fields[i].Name, rest[i+1])
		default:
			g.part("  ", fields[i].Expr, "v."+fields[i].Name, rest[i+1])
		}
	}
}

// roomFor の i 番目は、texts[i] から、次の長さの決まらない項目の手前までの長さ。
func roomFor(texts []string, fixed func(i int) (int, bool)) []int {
	rest := make([]int, len(texts))
	for i := len(texts) - 1; i >= 0; i-- {
		rest[i] = len(texts[i]) + scratch
		if i < len(texts)-1 {
			if size, ok := fixed(i); ok {
				rest[i] = len(texts[i]) + size + rest[i+1]
			}
		}
	}
	return rest
}

// text は、決まった文字 i を、8 バイトずつ整数として書く。
func (g *generator) text(indent string, i int, text string) {
	g.p("%slet p%d = rt_out", indent, i)
	for off := 0; off < len(text); off += 8 {
		var word uint64
		for k, c := range []byte(text[off:min(off+8, len(text))]) {
			word |= uint64(c) << (8 * k)
		}
		g.p("%sstore64(p%d + %d, %d)", indent, i, off, int64(word))
	}
	g.p("%srt_out = p%d + %d", indent, i, len(text))
}

// recordTexts は、構造体の JSON のうち、値の前後に置く決まった文字。
func recordTexts(fields []*syntax.Field) []string {
	texts := []string{"{"}
	for i, f := range fields {
		if i > 0 {
			texts[i] = ","
		}
		texts[i] += `"` + f.Name + `":`
		texts = append(texts, "")
	}
	texts[len(fields)] += "}"
	return texts
}
