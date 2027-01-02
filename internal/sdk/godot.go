// Package sdk は、api の宣言から、ゲーム側で使うコードを作る。
package sdk

import (
	_ "embed"
	"fmt"
	"sort"
	"strings"

	"zuno/internal/syntax"
)

//go:embed base.gd
var base string

// godotNames は、Godot の Node が持つ名前と、全部のクラスの名前。同じ名前を付けると、エラーになる。
//
//go:embed godot_names.txt
var godotNames string

var keywords = strings.Fields(`if elif else for while match when break continue pass return class class_name extends is in as
	self super signal func static const enum var breakpoint preload await yield assert void and or not true false null PI TAU INF NAN
	ok error http_status idempotency_key from_json to_json ApiResult
	int float bool String Array Dictionary Variant Vector2 Vector3 Vector4 Color Rect2 Basis Transform2D Transform3D Plane Quaternion AABB NodePath RID Callable Signal StringName`)

// members は、作るクラスがもう使っている名前。
var members = strings.Fields("base_url token app_version timeout max_attempts master_version master_changed update_required")

type godot struct {
	out     strings.Builder
	structs map[string]*syntax.Struct
	funcs   map[string]*syntax.Func
	taken   map[string]bool
	words   map[string]bool
	classes map[string]bool // もう書いたか、書く予定のもの
	queue   []*syntax.Struct
}

// Godot は、GDScript のファイルの中身を返す。file は、検査を通ったもの。
func Godot(file *syntax.File) string {
	g := &godot{structs: map[string]*syntax.Struct{}, funcs: map[string]*syntax.Func{}, taken: map[string]bool{}, words: map[string]bool{}, classes: map[string]bool{}}
	for _, name := range strings.Fields(godotNames) {
		g.taken[name] = true
	}
	for _, name := range keywords {
		g.taken[name], g.words[name] = true, true
	}
	for _, name := range members {
		g.taken[name] = true
	}
	for _, s := range file.Structs {
		g.structs[s.Name] = s
	}
	// 変換の前なので、時計の型はまだ宣言されていない。
	g.structs["LocalTime"] = nil
	for _, fn := range file.Funcs {
		g.funcs[fn.Name] = fn
	}
	g.p("# zuno sdk が自動で作ったファイル。書き換えず、作り直して使う。")
	g.p("#")
	g.p("#   var api := ZunoApi.new()")
	g.p("#   add_child(api)")
	g.p("#   api.base_url = \"https://example.com\"")
	if len(file.APIs) > 0 {
		api := file.APIs[0]
		g.p("#   var r := await api.%s(%s)", g.method(api), strings.Join(names(api.Params), ", "))
	}
	g.p("#   if not r.ok: print(r.error)")
	g.p("class_name ZunoApi")
	g.p("extends Node")
	g.out.WriteString(base)
	for _, api := range file.APIs {
		g.api(api)
	}
	for len(g.queue) > 0 {
		s := g.queue[0]
		g.queue = g.queue[1:]
		g.class(s)
	}
	return g.out.String()
}

func (g *godot) p(format string, args ...any) { fmt.Fprintf(&g.out, format+"\n", args...) }

func names(fields []*syntax.Field) []string {
	var list []string
	for _, f := range fields {
		list = append(list, f.Name)
	}
	return list
}

// field は、変数や項目の名前。GDScript の言葉と同じなら、後ろに _ を付ける。
func (g *godot) field(name string) string {
	if g.words[name] {
		return name + "_"
	}
	return name
}

// other は、Godot が持つ名前と重ならないようにした、関数やクラスの名前。
func (g *godot) other(name string) string {
	if g.taken[name] {
		return name + "_"
	}
	return name
}

func (g *godot) method(api *syntax.API) string {
	return g.other(strings.ReplaceAll(strings.Trim(api.Path, "/"), "/", "_"))
}

func pascal(s string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '_' }) {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// name は、{ a: i64 } のような名前のない型に、置かれた場所から名前を付ける。
func (g *godot) name(t *syntax.TypeExpr, place string) {
	if t.Elem != nil {
		g.name(t.Elem, place)
	} else if t.Name == "" {
		t.Name = place
		g.structs[place] = &syntax.Struct{Name: place, Fields: t.Fields}
	}
}

// typ は、GDScript の型の名前。空なら、型を書けない (null が入るかもしれない)。
func (g *godot) typ(t *syntax.TypeExpr) string {
	if t.Elem != nil {
		if inner := g.typ(t.Elem); inner != "" && t.Elem.Elem == nil {
			return "Array[" + inner + "]"
		}
		return "Array"
	}
	plain := map[string]string{"i64": "int", "i32": "int", "Instant": "int", "bool": "bool", "str": "String", "id": "String", "GameDay": "String"}[t.Name]
	if plain == "" {
		if !g.classes[t.Name] {
			g.classes[t.Name] = true
			g.queue = append(g.queue, g.structs[t.Name])
		}
		return g.other(t.Name) // クラスの変数には、null も入る
	}
	if t.Opt {
		return ""
	}
	return plain
}

// parse は、JSON の値 x を GDScript の値にする式。リスト以外。
func (g *godot) parse(t *syntax.TypeExpr, x string) string {
	value := x
	switch t.Name {
	case "i64", "i32", "Instant":
		value = "int(" + x + ")"
	case "bool", "str", "id", "GameDay":
	default:
		value = g.typ(t) + ".from_json(" + x + ")"
	}
	if t.Opt && value != x {
		return fmt.Sprintf("null if %s == null else %s", x, value)
	}
	return value
}

// assign は、JSON の値 x を target に入れる文を書く。
func (g *godot) assign(indent, target string, t *syntax.TypeExpr, x string) {
	if t.Elem == nil {
		g.p("%s%s = %s", indent, target, g.parse(t, x))
		return
	}
	item := fmt.Sprintf("x%d", len(indent))
	g.p("%sfor %s in %s:", indent, item, x)
	if t.Elem.Elem == nil {
		g.p("%s\t%s.append(%s)", indent, target, g.parse(t.Elem, item))
		return
	}
	g.p("%s\tvar %s_list: %s = []", indent, item, g.typ(t.Elem))
	g.assign(indent+"\t", item+"_list", t.Elem, item)
	g.p("%s\t%s.append(%s_list)", indent, target, item)
}

// send は、値 x を JSON にできる形にする式。
func (g *godot) send(t *syntax.TypeExpr, x string) string {
	if t.Elem != nil {
		if inner := g.send(t.Elem, "x"); inner != "x" {
			return fmt.Sprintf("%s.map(func(x): return %s)", x, inner)
		}
		return x
	}
	value := x
	switch t.Name {
	case "i64": // JSON の数値は、大きいと正確に届かない
		value = "str(" + x + ")"
	case "i32", "Instant", "bool", "str", "id", "GameDay":
	default:
		value = x + ".to_json()"
	}
	if t.Opt && value != x {
		return fmt.Sprintf("(null if %s == null else %s)", x, value)
	}
	return value
}

// note は、型だけでは分からないことの説明。
func note(t *syntax.TypeExpr) string {
	var parts []string
	for e := t; e != nil; e = e.Elem {
		switch {
		case e.Elem != nil:
			parts = append(parts, fmt.Sprintf("%d 個まで", e.Cap))
			continue
		case e.Name == "Instant":
			parts = append(parts, "1970 年からのミリ秒")
		case e.Name == "id":
			parts = append(parts, "ID")
		case e.Name == "GameDay":
			parts = append(parts, "ゲーム内の日付。2027-01-01 の形")
		case e.Name == "str" && e.Cap > 0:
			parts = append(parts, fmt.Sprintf("%d 文字まで", e.Cap))
		case e.Range:
			low, high := fmt.Sprint(e.Min), fmt.Sprint(e.Max)
			if e.Min <= -1<<31 && (e.Name == "i32" || e.Min == -1<<63) {
				low = ""
			}
			if e.Max == 1<<31-1 && e.Name == "i32" || e.Max == 1<<63-1 {
				high = ""
			}
			parts = append(parts, low+".."+high)
		}
		if e.Opt {
			parts = append(parts, "null のことがある")
		}
	}
	return strings.Join(parts, "。")
}

// declare は、項目 1 つ分の変数を書く。
func (g *godot) declare(f *syntax.Field) {
	comment := ""
	if text := note(f.Expr); text != "" {
		comment = " ## " + text
	}
	typ := g.typ(f.Expr)
	switch {
	case typ == "":
		g.p("\tvar %s = null%s", g.field(f.Name), comment)
	case f.Expr.Elem != nil:
		g.p("\tvar %s: %s = []%s", g.field(f.Name), typ, comment)
	default:
		g.p("\tvar %s: %s%s", g.field(f.Name), typ, comment)
	}
}

func (g *godot) class(s *syntax.Struct) {
	for _, f := range s.Fields {
		g.name(f.Expr, s.Name+pascal(f.Name))
	}
	name := g.other(s.Name)
	g.p("\n\nclass %s:", name)
	for _, f := range s.Fields {
		g.declare(f)
	}
	g.p("\n\tstatic func from_json(d: Dictionary) -> %s:", name)
	g.p("\t\tvar v := %s.new()", name)
	for _, f := range s.Fields {
		g.assign("\t\t", "v."+g.field(f.Name), f.Expr, fmt.Sprintf("d[%q]", f.Name))
	}
	g.p("\t\treturn v")
	g.p("\n\tfunc to_json() -> Dictionary:")
	g.p("\t\treturn {%s}", g.body(s.Fields))
}

func (g *godot) body(fields []*syntax.Field) string {
	var parts []string
	for _, f := range fields {
		parts = append(parts, fmt.Sprintf("%q: %s", f.Name, g.send(f.Expr, g.field(f.Name))))
	}
	return strings.Join(parts, ", ")
}

func (g *godot) api(api *syntax.API) {
	name := pascal(api.Path)
	var params []string
	trailing := len(api.Params) // ここから後ろは、全部省略できる
	for trailing > 0 && api.Params[trailing-1].Expr.Opt {
		trailing--
	}
	var notes []string
	for i, f := range api.Params {
		g.name(f.Expr, name+pascal(f.Name))
		param := g.field(f.Name)
		if typ := g.typ(f.Expr); typ != "" {
			param += ": " + typ
		}
		if i >= trailing {
			param += " = null"
		}
		params = append(params, param)
		if text := note(f.Expr); text != "" {
			notes = append(notes, g.field(f.Name)+": "+text)
		}
	}
	result := "ApiResult"
	var fields []*syntax.Field
	if api.Result != nil {
		if fields = api.Result.Fields; api.Result.Name != "" {
			fields = g.structs[api.Result.Name].Fields
		}
	}
	if len(fields) > 0 {
		result = g.other(name + "Result")
		for _, f := range fields {
			g.name(f.Expr, name+pascal(f.Name))
		}
		g.p("\n\nclass %s extends ApiResult:", result)
		for _, f := range fields {
			g.declare(f)
		}
	}

	g.p("\n\n## %s", api.Path)
	for _, text := range notes {
		g.p("## [br]%s", text)
	}
	if fails := g.fails(api); len(fails) > 0 {
		g.p("## [br]失敗: %s", strings.Join(fails, ", "))
	}
	key := `""`
	if api.Once {
		params = append(params, `idempotency_key := ""`)
		key = "idempotency_key"
	}
	g.p("func %s(%s) -> %s:", g.method(api), strings.Join(params, ", "), result)
	g.p("\tvar _r := %s.new()", result)
	call := fmt.Sprintf("await _call_api(%q, {%s}, _r, %v, %v, %s)", api.Path, g.body(api.Params), api.Auth != nil, api.Once, key)
	if len(fields) == 0 {
		g.p("\t%s", call)
	} else {
		g.p("\tvar _d := %s", call)
		g.p("\tif _r.ok:")
		for _, f := range fields {
			g.assign("\t\t", "_r."+g.field(f.Name), f.Expr, fmt.Sprintf("_d[%q]", f.Name))
		}
	}
	g.p("\treturn _r")
}

// fails は、api が返すことのある、失敗の名前。
func (g *godot) fails(api *syntax.API) []string {
	found := map[string]bool{}
	seen := map[string]bool{}
	var body func(stmts []syntax.Stmt)
	var fails func(stmts []syntax.Stmt)
	fails = func(stmts []syntax.Stmt) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *syntax.Fail:
				found[s.Name] = true
			case *syntax.If:
				fails(s.Then)
				fails(s.Else)
			case *syntax.For:
				fails(s.Body)
			}
		}
	}
	body = func(stmts []syntax.Stmt) {
		fails(stmts)
		syntax.EachCall(stmts, func(call *syntax.Call) {
			if call.Else != "" {
				found[call.Else] = true
			}
			if fn := g.funcs[call.Name]; fn != nil && !call.Method && !seen[call.Name] {
				seen[call.Name] = true
				body(fn.Body)
			}
		})
	}
	body(api.Body)
	var list []string
	for name := range found {
		list = append(list, name)
	}
	sort.Strings(list)
	return list
}
