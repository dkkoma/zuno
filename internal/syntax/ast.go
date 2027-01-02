package syntax

import (
	"fmt"
	"strings"
)

// このファイルは構文木 (AST) の定義。
// ソースコードという「文字の並び」を、意味のまとまりで表したもの。
// 「check が埋める」とある部分は、意味の検査のときに書き込まれる。

// File はソースファイル 1 つ分、または複数をまとめたもの。
type File struct {
	Funcs   []*Func
	Structs []*Struct
	Consts  []*Const
	Globals []*Global
	APIs    []*API
	Events  []*Struct // event の宣言。形は構造体と同じ
	Tables  []*Table
	Config  *Config         // なければ nil
	Calls   map[string]bool // 呼び出している関数の名前
}

// Add は other の定義を f に加える。
func (f *File) Add(other *File) {
	f.Funcs = append(f.Funcs, other.Funcs...)
	f.Structs = append(f.Structs, other.Structs...)
	f.Consts = append(f.Consts, other.Consts...)
	f.Globals = append(f.Globals, other.Globals...)
	f.APIs = append(f.APIs, other.APIs...)
	f.Events = append(f.Events, other.Events...)
	f.Tables = append(f.Tables, other.Tables...)
}

// Func は fn name(params) -> result { body }。
type Func struct {
	Pos
	Name   string
	Params []*Field
	Result *TypeExpr // 戻り値がなければ nil
	Body   []Stmt
	Sys    bool // ランタイムのコードか。低水準の機能を使える

	// check が埋める
	ParamLocals []*Local
	ResultType  *Type
	Locals      []*Local // 引数以外の変数
}

// Struct は struct Name { fields }。
type Struct struct {
	Pos
	Name   string
	Fields []*Field
	Size   int // check が埋める (バイト数)
}

// Table は table Name { fields }。行の形は、同じ名前の構造体として使える。
type Table struct {
	*Struct
	Keys   int  // 先頭から何個の項目がキーか
	Master bool // master Name { fields }。データベースではなく、ファイルから読む
}

// Config は config { ... }。書かれていない項目は空。
type Config struct {
	Pos
	Zone       string // ゲーム内の日付を決めるタイムゾーン
	ZonePos    Pos
	Reset      int64 // 日付が変わる時刻。0 時からの秒数
	MinVersion int64 // 受け付けるアプリの最低の版。1.4.0 なら 1<<32 | 4<<16 | 0
	Keep       int64 // 冪等キーとレスポンスを取っておく秒数
}

// Field は name: type。構造体の項目と、関数の引数に使う。
type Field struct {
	Pos
	Name   string
	Mut    bool      // 引数のときだけ使う
	Key    bool      // table のキーか
	Index  bool      // この項目で引けるようにするか (index か unique)
	Unique bool      // 同じ値の行が 2 つないか
	Ref    *TypeExpr // master の項目で、この名前の master に同じキーの行が必要
	Expr   *TypeExpr
	Type   *Type // check が埋める
	Offset int   // check が埋める
}

// Const は const NAME = 123。
type Const struct {
	Pos
	Name  string
	Value int64
}

// Global は global name: type。ランタイム専用。
type Global struct {
	Pos
	Name string
	Expr *TypeExpr
	Type *Type // check が埋める
}

// API は api /path (params) -> result auth name idempotent { body }。
type API struct {
	Pos
	Path   string
	Params []*Field
	Result *TypeExpr
	Auth   *Field // auth name。ログイン中のプレイヤーの ID を name に入れる。なければ nil
	Once   bool   // idempotent。同じリクエストが再び届いても、1 回だけ実行する
	Body   []Stmt
	Sys    bool // テスト用。Func と同じ
}

// ---- 型 ----

// TypeExpr は、ソースコードに書かれた型。
type TypeExpr struct {
	Pos
	Name   string    // i64 や構造体名
	Elem   *TypeExpr // [Elem; ..Cap]
	Cap    int64     // str(Cap) のときは、文字数の上限
	Opt    bool      // i64? のように、値がないことがあるか
	Range  bool      // i32(Min..Max) のように、値の範囲が決まっているか
	Min    int64
	Max    int64
	Fields []*Field // { a: i64 } のような名前のない構造体
}

// JSONSize は、長さの決まっている型の値を JSON で書いたときの、最大の長さ。決まっていなければ 0。
func JSONSize(name string) int {
	return map[string]int{
		"i64":     len(`"-9223372036854775808"`),
		"i32":     len("-2147483648"),
		"id":      len(`"9223372036854775807"`),
		"bool":    len("false"),
		"Instant": len(`"2027-01-01T00:00:00.000Z"`),
		"GameDay": len(`"2027-01-01"`),
	}[name]
}

func (t *TypeExpr) String() string {
	if t.Opt {
		inner := *t
		inner.Opt = false
		return inner.String() + "?"
	}
	switch {
	case t.Elem != nil:
		return fmt.Sprintf("[%s; ..%d]", t.Elem, t.Cap)
	case t.Name != "":
		return t.Name
	}
	var parts []string
	for _, f := range t.Fields {
		parts = append(parts, f.Name+": "+f.Expr.String())
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// Type は、検査で決まった型。
type Type struct {
	Name   string
	Struct *Struct // 構造体のとき
	Elem   *Type   // リストのとき
	Cap    int64
	Opt    *Type // i64? のとき、値があった場合の型。
	Box    *Type // そのとき、値を入れる箱 (項目が value だけの構造体)
}

var (
	Int  = &Type{Name: "i64"}
	I32  = &Type{Name: "i32"}
	Bool = &Type{Name: "bool"}
	Str  = &Type{Name: "str"}
	// ID は、行や人を見分ける番号。0 から i64 の最大まで。計算はできない。
	// 中身は、検査済みの 10 進の文字。JSON や SQL に書くたびに、数から直さずに済む。
	ID = &Type{Name: "id"}
	// Instant は世界共通の瞬間。1970 年からのミリ秒で表す。
	Instant = &Type{Name: "Instant"}
	// GameDay はゲーム内の日付。1970-01-01 からの日数で表す。
	GameDay = &Type{Name: "GameDay"}
	Void    = &Type{Name: "値なし"}
)

func (t *Type) String() string { return t.Name }

// Same は同じ型かどうか。
func Same(a, b *Type) bool {
	return a == b || a.Elem != nil && b.Elem != nil && a.Cap == b.Cap && Same(a.Elem, b.Elem)
}

// Text は、値が「場所」と「長さ」で表す文字か。
func (t *Type) Text() bool { return t == Str || t == ID }

// Words は、値が 8 バイトの箱をいくつ使うか。
// str は「場所」と「長さ」で 2 つ。構造体とリストは「場所」だけなので 1 つ。
// i64? などは、値を入れた箱の「場所」で、値がなければ 0。
func (t *Type) Words() int {
	switch t {
	case Str, ID:
		return 2
	case Void:
		return 0
	}
	return 1
}

// Local は変数 1 つ分の情報。
type Local struct {
	Name   string
	Type   *Type
	Mut    bool
	Weight int  // 使われる回数の目安。ループの中ほど大きい
	Owned  bool // 中身を他の変数と共有していないか
	Direct bool // 中身が JSON の文字か。return にそのまま置くことしかできない
}

// ---- 文: 何かを実行するもの ----

type Stmt interface{ Position() Pos }

func (p Pos) Position() Pos { return p }

type (
	// CallStmt は関数を呼ぶだけの文。
	CallStmt struct {
		Pos
		Call Expr
	}
	// Let は let name: type = value。
	Let struct {
		Pos
		Name  string
		Mut   bool
		Expr  *TypeExpr // 省略なら nil
		Value Expr
		Local *Local // check が埋める
	}
	// Assign は target = value。
	Assign struct {
		Pos
		Target, Value Expr
	}
	// If は if cond { } else { }。else if は Else の中の If で表す。
	If struct {
		Pos
		Cond       Expr
		Then, Else []Stmt
	}
	// For は for name in list { } か for name in from..to { }。
	// check が、下の While を使った形に置き換える。
	For struct {
		Pos
		Name string // _ なら、変数を作らない
		From Expr   // リストのほうなら nil
		X    Expr   // リストか、終わりの番号 (含まない)
		Body []Stmt
	}
	// While は while cond { }。ランタイム専用。アプリでは For を使う。
	While struct {
		Pos
		Cond Expr
		Body []Stmt
		Next []Stmt // 1 周の最後にすること。continue でも飛ばさない。For から作ったときだけ使う
	}
	// Return は return value。
	Return struct {
		Pos
		Value Expr // なければ nil
	}
	Break    struct{ Pos }
	Continue struct{ Pos }
	// Fail は fail Name。API をエラーで終わらせる。
	Fail struct {
		Pos
		Name string
	}
)

// ---- 式: 値になるもの ----

type Expr interface {
	Position() Pos
	ExprType() *Type
}

// FormDirect は、読んだ行を、構造体に組み立てず、JSON の文字のまま返す読み取り (internal/server/direct.go)。
const FormDirect = "direct_"

// Typed は全ての式に共通する部分。
type Typed struct {
	Pos
	Type *Type // check が埋める
}

func (t *Typed) ExprType() *Type { return t.Type }

type (
	IntLit struct {
		Typed
		Value int64
	}
	BoolLit struct {
		Typed
		Value bool
	}
	StringLit struct {
		Typed
		Value string
	}
	// Name は変数、グローバル変数、定数の参照。どれか 1 つを check が埋める。
	Name struct {
		Typed
		Name   string
		Local  *Local
		Global *Global
		Const  *Const
	}
	Unary struct {
		Typed
		Op string
		X  Expr
	}
	// Binary は x + y など。Pos は演算子の位置。
	Binary struct {
		Typed
		Op   string
		X, Y Expr
	}
	// Call は name(args)。x.push(v) は push(x, v) として持つ。
	Call struct {
		Typed
		Name   string
		Args   []Expr
		Method bool
		Event  bool   // log Name { ... } か。Name はイベントの名前
		Else   string // 後ろに付いた else fail Name の Name。なければ空
		Shared bool   // 返すのが、他と共有しているデータか
		Form   string // 行を読む関数の種類。普通なら空、FormDirect か、使う項目だけを読むもの (internal/server/columns.go)
		Skip   uint64 // 行を読む操作で、MySQL に頼まなかった項目。テーブルの項目の順に、1 ビットずつ
		Table  *Table // テーブルの操作なら、そのテーブル。check が埋める
		Func   *Func  // 組み込み関数なら nil。check が埋める
	}
	// Select は x.name。
	Select struct {
		Typed
		X     Expr
		Name  string
		Field *Field // .len なら nil。check が埋める
	}
	// Index は x[i]。
	Index struct {
		Typed
		X, I Expr
		Safe bool // 必ず範囲の中だと分かっているか。check が埋める
	}
	// Record は { a: 1, b }。型は、置かれた場所から決まる。
	Record struct {
		Typed
		Names  []string
		Values []Expr
	}
	// ListLit は [a, b]。型は、置かれた場所から決まる。
	ListLit struct {
		Typed
		Elems []Expr
	}
	// Clone は、構造体かリストの中身を複製する。check が挟む。
	// 場所だけを写すと、片方への変更がもう片方にも現れてしまうため。
	Clone struct {
		Typed
		X Expr
	}
	// Narrow は i64 から i32 への変換。範囲外なら実行時エラー。check が挟む。
	Narrow struct {
		Typed
		X Expr
	}
)
