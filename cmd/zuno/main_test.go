package main

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

func writeSource(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.zn")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const tableA = "table A { a: i64 key, b: str(3) } api /a () {\n"

func TestCompileErrors(t *testing.T) {
	tests := []struct{ name, src, want string }{
		{"main がない", `fn a() {}`, "1:1: main 関数がありません"},
		{"未定義の関数", "fn main() {\n  foo()\n}", "2:3: 関数 foo は定義されていません"},
		{"二重定義", "fn main() {}\nfn main() {}", "2:4: 関数 main が 2 回"},
		{"print の再定義", "fn main() {}\nfn print() {}", "2:4: print は組み込み関数"},
		{"引数の数", `fn main() { print() }`, "1:13: print の引数は 1 個"},
		{"閉じない文字列", `fn main() { print("a) }`, "1:19: 文字列が閉じられていません"},
		{"不正なエスケープ", `fn main() { print("日\q") }`, "1:21: 使えるエスケープ"},
		{"改行なしの文", `fn main() { print("a") print("b") }`, "1:24: 文と文の間には改行"},
		{"閉じない関数", `fn main() {`, "文が必要ですが、ファイルの終わり"},
		{"使えない文字", `fn main() { $ }`, "1:13: 使えない文字です"},
		{"mut なしの代入", "fn main() {\n let a = 1\n a = 2\n}", "3:2: 変数 a は変更できません"},
		{"未定義の変数", `fn main() { print(a) }`, "1:19: 変数 a はありません"},
		{"ブロックの外の変数", "fn main() {\n if true { let a = 1 }\n print(a)\n}", "3:8: 変数 a はありません"},
		{"別の関数の変数", "fn main() { let a = 1 }\nfn b() { print(a) }", "2:16: 変数 a はありません"},
		{"同じ名前の変数", "fn main() {\n let a = 1\n if true { let a = 2 }\n}", "3:16: 変数 a は既にあります"},
		{"自分自身で初期化", `fn main() { let a = a }`, "1:21: 変数 a はありません"},
		{"整数の条件", `fn main() { if 1 { } }`, "1:16: bool が必要ですが、i64 です"},
		{"型の違う代入", "fn main() {\n let mut a = 1\n a = true\n}", "3:6: i64 が必要ですが、bool です"},
		{"型の違う比較", `fn main() { print(1 == true) }`, "1:24: i64 が必要ですが、bool です"},
		{"文字列と整数の足し算", `fn main() { print("a" + 1) }`, "1:25: str が必要ですが、i64 です"},
		{"大きすぎる整数", `fn main() { print(9223372036854775808) }`, "範囲を超えています"},
		{"数字の直後の文字", `fn main() { print(1a) }`, "1:20: 数字の直後"},
		{"値のない関数の print", `fn main() { print(main()) }`, "1:19: 値なし は print できません"},
		{"return 忘れ", "fn main() {}\nfn a(x: i64) -> i64 {\n if x > 0 { return 1 }\n}", "2:4: return しないまま"},
		{"戻り値の型", "fn main() {}\nfn a() -> i64 { return true }", "2:24: i64 が必要ですが、bool です"},
		{"引数の型", "fn main() { a(true) }\nfn a(x: i64) {}", "1:15: i64 が必要ですが、bool です"},
		{"引数の変更", "fn main() {}\nfn a(x: i64) { x = 1 }", "2:16: 変数 x は変更できません"},
		{"ランタイムの関数", `fn main() { rt_write(1, "") }`, "1:13: 関数 rt_write は定義されていません"},
		{"低水準の関数", `fn main() { print(load8(0)) }`, "関数 load8 は定義されていません"},
		{"rt_ の定義", "fn main() {}\nfn rt_x() {}", "2:4: rt_ で始まる名前"},
		{"global", `global x: i64`, "1:1: global はランタイム専用"},
		{"i32 の範囲", `fn main() { let a: i32 = 2147483648 }`, "i32 の範囲を超えています"},
		{"型の決まらないリスト", `fn main() { let a = [1] }`, "[ ] の型が決まりません"},
		{"多すぎる要素", `fn main() { let a: [i64; ..1] = [1, 2] }`, "上限は 1 個"},
		{"足りない項目", "struct P { x: i64, y: i64 }\nfn main() { let p: P = { x: 1 } }", "2:24: 項目 y がありません"},
		{"ない項目", "struct P { x: i64 }\nfn main() { let p: P = { x: 1, z: 2 } }", "P に z という項目"},
		{"ない項目の参照", "struct P { x: i64 }\nfn main() {\n let p: P = { x: 1 }\n print(p.y)\n}", "4:10: P に y という項目"},
		{"変更できない構造体", "struct P { x: i64 }\nfn main() {\n let p: P = { x: 1 }\n p.x = 2\n}", "4:2: 変数 p は変更できません"},
		{"変更できないものを mut に渡す", "struct P { x: i64 }\nfn main() {\n let p: P = { x: 1 }\n a(p)\n}\nfn a(mut p: P) {}", "4:4: 変数 p は変更できません"},
		{"自分を含む型", "struct P { x: [P; ..3] }\nfn main() {}", "自分自身を含んでいます"},
		{"for の外の break", `fn main() { break }`, "for の中だけ"},
		{"api のない fail", `fn main() { fail X }`, "fail は api のある"},
		{"api と main", "api /a () {}\nfn main() {}", "2:4: api があるプログラムに main は"},
		{"同じ api", "api /a () {}\napi /a () {}", "2:1: api /a が 2 回"},
		{"api の戻り値", `api /a () -> i64 { return 1 }`, "api の戻り値は構造体"},
		{"組み込みの関数の定義", "api /a () { }\nfn sha256(s: str) -> str { return s }", "2:4: sha256 は組み込み関数"},
		{"auth と同じ名前の引数", "api /a (p: i64) auth p { }", "引数 p が 2 回"},
		{"auth の後の名前", "api /a () auth { }", "1:16: 名前 が必要ですが"},
		{"ない event", "api /a () { log X { } }", "1:17: event X はありません"},
		{"api のない log", "event X { }\nfn main() { log X { } }", "2:17: event X はありません"},
		{"key のない table", "table A { a: i64 }\napi /a () { }", "1:7: table には、行を見分ける key"},
		{"離れた key", "table A { a: i64 key, b: i64, c: i64 key }\napi /a () { }", "1:31: key は先頭の項目から"},
		{"上限のない文字列", "table A { a: i64 key, b: str }\napi /a () { }", "1:26: テーブルの文字列には"},
		{"table の中のリスト", "table A { a: i64 key, b: [i64; ..3] }\napi /a () { }", "テーブルの項目に使えるのは"},
		{"変数の str(n)", "api /a () {\n let a: str(3) = \"\"\n}", "2:12: = が必要"},
		{"else のない lock", tableA + "let x = A.lock(1)\n}", "2:11: 行がないときのために"},
		{"get の引数の型", tableA + `let x = A.get("") else fail X` + "\n}", "2:15: i64 が必要ですが、str です"},
		{"get の引数の数", tableA + "let x = A.get() else fail X\n}", "引数は 1 個ですが、0 個"},
		{"get した行の変更", tableA + "let mut x = A.get(1) else fail X\n}", "2:15: get と list で読んだ行は、変更しても保存されません"},
		{"行に別名を付けた変更", tableA + "let x = A.get(1) else fail X\nlet mut y = x\n}", "3:13: 行の写しは、変更しても保存されません"},
		{"key の変更", tableA + "let mut x = A.lock(1) else fail X\nx.a = 2\n}", "3:3: key の項目 a は変更できません"},
		{"上限のない list", tableA + "let x = A.list(1)\n}", "2:11: 読む行数の上限が必要"},
		{"文字列のある add", tableA + `A.add({ a: 1, b: "" })` + "\n}", "2:3: add が使えるのは"},
		{"ない操作", tableA + "A.drop(1)\n}", "2:3: テーブルに drop という操作はありません"},
		{"ない項目の insert", tableA + "A.insert({ a: 1 })\n}", "2:10: 項目 b がありません"},
		{"関数に else fail", "api /a () {\nlet x = b() else fail X\n}\nfn b() -> i64 { return 1 }", "2:13: i64 にはいつも値があるので、else fail は"},
		{"auth のない idempotent", "api /a () idempotent { }", "1:11: idempotent には auth も必要"},
		{"api のない table", "table A { a: i64 key }\nfn main() {\nlet x = A.get(1) else fail X\n}", "table と master は、api のあるプログラムでだけ"},
		{"event の項目不足", "event X { a: i64 }\napi /a () { log X { } }", "2:19: 項目 a がありません"},
		{"event の未定義の型", "event X { a: Foo }\napi /a () { }", "1:14: 型 Foo はありません"},
		{"event と struct の重複", "event X { }\nstruct X { }\napi /a () { }", "2:8: 型 X は既にあります"},
		{"log の後の {", "event X { }\napi /a () { log X }", "log X の後には { が必要です"},
		{"api の未定義の型", `api /a (x: Foo) {}`, "1:12: 型 Foo はありません"},
		{"時刻同士の足し算", timeA + "let x = t + t\n}", "2:11: Instant + Instant という計算はありません"},
		{"時刻の掛け算", timeA + "let x = t * 2\n}", "2:11: Instant に * は使えません"},
		{"時刻と整数の比較", timeA + "let x = t < n\n}", "2:13: Instant が必要ですが、i64 です"},
		{"時刻引く日付", timeA + "let x = t - d\n}", "2:11: Instant - GameDay という計算はありません"},
		{"整数引く時刻", timeA + "let x = n - t\n}", "2:13: i64 が必要ですが、Instant です"},
		{"時刻を整数に", timeA + "let x: i64 = t\n}", "2:14: i64 が必要ですが、Instant です"},
		{"設定のない today", timeA + "let x = today()\n}", "2:9: today を使うには、config"},
		{"ないタイムゾーン", timeA + "let x = local(t, \"Asia/Tokio\")\n}", "2:18: タイムゾーン \"Asia/Tokio\" はありません"},
		{"変数のタイムゾーン", timeA + "let z = \"UTC\"\nlet x = local(t, z)\n}", "3:18: タイムゾーンは \"Asia/Tokyo\" のように直接書きます"},
		{"LocalTime の重複", "struct LocalTime { x: i32 }\n" + timeA + "let x = local(t, \"UTC\")\n}", "1:8: LocalTime は local が返す型"},
		{"config のないタイムゾーン", "config { game_day { zone: \"Asia/Tokio\", reset: 04:00 } }\napi /a () { }", "1:27: タイムゾーン \"Asia/Tokio\" はありません"},
		{"config の足りない設定", "config { game_day { zone: \"Asia/Tokyo\" } }\napi /a () { }", "1:10: game_day には zone と reset の両方"},
		{"config の時刻", "config { game_day { zone: \"Asia/Tokyo\", reset: 24:00 } }\napi /a () { }", "1:48: 日付が変わる時刻は"},
		{"config の版", "config { client { min_version: 1.4 } }\napi /a () { }", "1:32: 版は 1.4.0 のように"},
		{"config のない設定", "config { client { max: 1 } }\napi /a () { }", "1:19: config に client の max という設定はありません"},
		{"config の重複", "config { }\nconfig { }\napi /a () { }", "2:1: config は 1 つだけ"},
		{"master の変更", masterA + "let mut x = Item.get(1) else fail X\n}", "3:18: master のデータは変更できません"},
		{"master の一覧の変更", masterA + "let mut x = Item.all()\n}", "3:18: master のデータは変更できません"},
		{"master の else なし", masterA + "let x = Item.get(1)\n}", "3:14: 行がないときのために"},
		{"master の lock", masterA + "let x = Item.lock(1) else fail X\n}", "3:14: master に lock という操作はありません"},
		{"master の key の型", masterA + "let x = Item.get(\"a\") else fail X\n}", "3:18: i32 が必要ですが、str です"},
		{"master の key の数", masterA + "let x = Item.list(1, 2)\n}", "3:14: Item.list の引数は 1 個"},
		{"ref の型", "master A { x: i64 key ref Item }\n" + masterA + "}", "1:15: Item の key は i32 なので"},
		{"ref の先がない", "master A { id: i32 key ref Nope }\napi /a () { }", "1:28: ref の後には"},
		{"master の key に使えない型", "master A { id: bool key }\napi /a () { }", "1:16: master の key に使えるのは"},
		{"key のない master", "master A { id: i32 }\napi /a () { }", "1:8: master には、行を見分ける key が必要"},
		{"自分を含む master", "master A { id: i32 key, a: A }\napi /a () { }", "A は自分自身を含んでいます"},
		{"api のない master", "master A { id: i32 key }\nfn main() { let x = A.all() }", "2:23: master は、api のあるプログラムでだけ"},
		{"while", "fn main() {\n while true { }\n}", "2:2: while は使えません。for 名前 in"},
		{"再帰", "fn main() { main() }", "1:13: 関数が自分自身を呼ぶこと (再帰) はできません: main → main"},
		{"遠回りの再帰", "fn main() { a() }\nfn a() { b() }\nfn b() {\n if c() { }\n}\nfn c() -> bool {\n b()\n return true\n}", "7:2: 関数が自分自身を呼ぶこと (再帰) はできません: b → c → b"},
		{"api からの再帰", "api /a () { a() }\nfn a() { a() }", "2:10: 関数が自分自身を"},
		{"in のない for", "fn main() {\n for i 0..3 { }\n}", "2:8: for i の後には in が"},
		{"数で for", "fn main() {\n for i in 3 { }\n}", "2:11: for で回せるのは、リストか 0..10"},
		{"文字列で for", "fn main() {\n for i in \"abc\" { }\n}", "2:11: for で回せるのは"},
		{"for の変数の変更", "fn main() {\n for i in 0..3 { i = 1 }\n}", "2:18: 変数 i は変更できません"},
		{"for の外の変数", "fn main() {\n for i in 0..3 { }\n print(i)\n}", "3:8: 変数 i はありません"},
		{"for の同じ名前", "fn main() {\n for i in 0..3 {\n  for i in 0..3 { }\n }\n}", "3:7: 変数 i は既にあります"},
		{"_ は変数ではない", "fn main() {\n for _ in 0..3 { print(_) }\n}", "変数 _ はありません"},
		{"回しているリストへの push", frozenA + "for x in b.list { b.list.push(x) }\n}", "for で回している間、そのリストは変更できません"},
		{"回しているリストの要素", frozenA + "for x in b.list { b.list[0].n = 1 }\n}", "そのリストは変更できません"},
		{"回しているリストを含むもの", frozenA + "for x in b.list { b = { n: 1, list: [] } }\n}", "そのリストは変更できません"},
		{"回しているリストを渡す", frozenA + "for x in b.list { clear(b) }\n}\nfn clear(mut b: B) { b.list = [] }", "そのリストは変更できません"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := compile(writeSource(t, tt.src))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q を含むエラー", err, tt.want)
			}
		})
	}
}

const (
	timeA   = "api /a (t: Instant, d: GameDay, n: i64) {\n"
	frozenA = "struct A { n: i64 }\nstruct B { n: i64, list: [A; ..3] }\nfn main() {\nlet mut b: B = { n: 0, list: [] }\n"
	masterA = "master Item { id: i32 key, name: str }\napi /a () {\n"
)

// 式の計算結果を、1 つのプログラムにまとめて確かめる。
var expressions = []struct{ expr, want string }{
	{"1 + 2 * 3", "7"},
	{"(1 + 2) * 3", "9"},
	{"10 - 3 - 2", "5"},
	{"100 / 10 / 5", "2"},
	{"2 * 3 + 4 * 5 - (6 - 7)", "27"},
	{"7 / 2", "3"},
	{"-7 / 2", "-3"},
	{"7 % 3", "1"},
	{"-7 % 3", "-1"},
	{"7 / -1", "-7"},
	{"0", "0"},
	{"-(1 + 2)", "-3"},
	{"1 - -2", "3"},
	{"9223372036854775807", "9223372036854775807"},
	{"-9223372036854775808", "-9223372036854775808"},
	{"-9223372036854775808 % -1", "0"},
	{"9223372036854775806 + 1", "9223372036854775807"},
	{"1 < 2", "true"},
	{"2 < 1", "false"},
	{"-1 < 1", "true"},
	{"2 <= 2", "true"},
	{"2 > 2", "false"},
	{"2 >= 2", "true"},
	{"1 == 1", "true"},
	{"1 != 1", "false"},
	{"true != false", "true"},
	{"!true", "false"},
	{"!(1 == 2)", "true"},
	{"1 + 1 == 2 && 3 < 4", "true"},
	{"true || false && false", "true"},
	{"false && 1 / 0 == 0", "false"}, // 右を計算しない
	{"true || 1 / 0 == 0", "true"},
}

// コンパイルから実行までを通しで確かめる。
func TestRun(t *testing.T) {
	t.Parallel()
	needDocker(t)
	var exprSrc, exprWant strings.Builder
	exprSrc.WriteString("fn main() {\n")
	for _, e := range expressions {
		exprSrc.WriteString("print(" + e.expr + ")\n")
		exprWant.WriteString(e.want + "\n")
	}
	exprSrc.WriteString("}\n")

	// 決まった数での割り算は掛け算に置き換わるので、答えを Go と比べる。
	var divSrc, divWant strings.Builder
	divSrc.WriteString("fn main() {\n")
	rng := rand.New(rand.NewPCG(1, 2))
	edges := []int64{0, 1, -1, math.MaxInt64, math.MinInt64, math.MaxInt64 - 1, math.MinInt64 + 1}
	for _, d := range []int64{2, 3, 5, 6, 7, 8, 9, 10, 11, 25, 60, 100, 125, 625, 641, 1000, 1024, 3600, 86400, 1000003, 1<<30 + 1, 1 << 30, 1<<31 - 1} {
		nums := append([]int64{d, d - 1, -d, 1 - d, math.MaxInt64 / d * d, math.MaxInt64/d*d - 1, math.MinInt64 / d * d, math.MinInt64/d*d + 1}, edges...)
		for range 6 {
			nums = append(nums, int64(rng.Uint64())>>rng.IntN(60))
		}
		for _, n := range nums {
			fmt.Fprintf(&divSrc, "print(%d / %d)\nprint(%d %% %d)\n", n, d, n, d)
			fmt.Fprintf(&divWant, "%d\n%d\n", n/d, n%d)
		}
	}
	divSrc.WriteString("}\n")

	const max = "let a = 9223372036854775807\n"
	const min = "let a = -9223372036854775808\n"
	// wantErr が空でなければ、実行時エラーで終わることを期待する。
	tests := []struct{ name, src, want, wantErr string }{
		{"何もしない", `fn main() {}`, "", ""},
		{"文字列", "fn main() {\n print(\"\")\n print(\"こんにちは\\t\\\"zuno\\\"\\\\\\n終\")\n}", "\nこんにちは\t\"zuno\"\\\n終\n", ""},
		{"関数呼び出し", "fn main() {\n let x = 5\n a()\n print(x)\n a()\n}\nfn a() {\n let y = 1\n print(y)\n}", "1\n5\n1\n", ""},
		{"式", exprSrc.String(), exprWant.String(), ""},
		{"決まった数での割り算", divSrc.String(), divWant.String(), ""},
		{"入れ子のループ", `fn main() {
			let mut sum = 0
			for i in 0..100 {
				for j in 0..100 {
					if i != j && (i + j) % 2 == 0 { sum = sum + i * j }
				}
			}
			print(sum)
		}`, "11924150\n", ""},
		{"値の複製", cloneSource, cloneWant, ""},
		{"フィボナッチ", `fn main() {
			let mut a = 0
			let mut b = 1
			for _ in 0..20 {
				let c = a + b
				a = b
				b = c
			}
			print(a)
		}`, "6765\n", ""},
		{"for", forSource, forWant, ""},
		{"多い引数と変数", `fn main() { f(1, "二", 3, true, 5, "六", 7) }
			fn f(a: i64, b: str, c: i64, d: bool, e: i64, g: str, h: i64) {
				let i = a + c
				let j = e * h
				let mut k = b + g
				k = k + to_str(i)
				for n in 0..3 { print(k + to_str(j + n) + b) }
				if d { print(a + b.len + c + e + g.len + h) }
			}`, "二六435二\n二六436二\n二六437二\n22\n", ""},
		{"文字列", `fn main() {
				let a = "zuno"
				let mut b = ""
				for i in 0..a.len {
					if a[i] == 'n' { break }
					b = b + "x"
				}
				print(b)
				print(a == "zuno" && a != "zunx" && a + b == "zunoxx" && a != "zun")
				print("0123456789abcdef" + a == "0123456789abcdefzuno")
				print("0123456789abcdef" == "0123456789abcdeF")
				print(to_str(-9223372036854775808) + to_str(0) + to_str(1234567890))
			}`, "xx\ntrue\ntrue\nfalse\n-922337203685477580801234567890\n", ""},
		{"構造体とリスト", `struct Item { id: i64, name: str, small: i32 }
			struct Bag { items: [Item; ..3], tags: [str; ..4], ok: bool }
			fn main() {
				let mut bag: Bag = { ok: true, tags: ["a", "b"], items: [] }
				let id = 7
				add(bag, { id, name: "剣", small: 1 })
				add(bag, { id: id * 2, name: "盾" + "!", small: id - 10 })
				bag.items[1].small = bag.items[1].small + 100
				bag.tags[0] = bag.tags[1] + "c"
				bag.tags.push("d")
				for item in bag.items {
					print(item.name + to_str(item.id) + "," + to_str(item.small))
				}
				for i in 1..101 {
					if i % 2 == 0 { continue }
					if i > 5 { break }
					print(i)
				}
				print(bag.tags[0] + bag.tags[2])
				print(bag.items.len * 10 + bag.tags.len)
			}
			fn add(mut b: Bag, item: Item) { b.items.push(item) }`, "剣7,1\n盾!14,97\n1\n3\n5\nbcd\n23\n", ""},
		{"添字の範囲外", "fn main() {\nlet a: [i64; ..3] = [1, 2]\nprint(a[2])\n}", "", "3:8: 実行時エラー: 添字が範囲の外"},
		{"負の添字", "fn main() {\nlet i = -1\nprint(\"abc\"[i])\n}", "", "3:12: 実行時エラー: 添字が範囲の外"},
		{"リストの上限", "fn main() {\nlet mut a: [i64; ..1] = [1]\na.push(2)\n}", "", "3:3: 実行時エラー: リストの上限 1 個"},
		{"i32 のあふれ", "fn main() {\nlet mut a: i32 = 2147483647\na = a + 1\n}", "", "3:7: 実行時エラー: i32 の範囲"},
		{"メモリの上限", "fn main() {\nlet mut a = \"0123456789\"\nfor _ in 0..100 { a = a + a }\n}", "", "アリーナのメモリ上限"},
		{"シフト", "fn main() {\nlet n = 3\nprint(1 << n | 1 << 62 >> 60)\nprint(-8 >> 1)\nprint(6 & 3 ^ 5)\nprint(1 << (n * 30))\n}", "12\n-4\n7\n", "6:9: 実行時エラー: シフトの幅"},
		{"2 の累乗で割る", "fn main() {\nlet n = -7\nprint(n / 4)\nprint(n / 1)\nprint((n - 1) / 4)\nprint(-n / 4)\nprint(n / 8)\n}", "-1\n-7\n-2\n1\n0\n", ""},
		{"else if", `fn main() {
			for i in 0..4 {
				if i == 0 { print("a") } else if i == 1 { print("b") } else if i == 2 { } else { print("d") }
			}
		}`, "a\nb\nd\n", ""},
		{"足し算のあふれ", "fn main() {\nprint(1)\n" + max + "print(a + 1)\n}", "1\n", "test.zn:4:9: 実行時エラー: 計算結果が i64"},
		{"引き算のあふれ", "fn main() {\n" + min + "print(a - 1)\n}", "", "3:9: 実行時エラー: 計算結果が i64"},
		{"掛け算のあふれ", "fn main() {\n" + max + "print(a * 2)\n}", "", "3:9: 実行時エラー: 計算結果が i64"},
		{"割り算のあふれ", "fn main() {\n" + min + "print(a / -1)\n}", "", "3:9: 実行時エラー: 計算結果が i64"},
		{"符号反転のあふれ", "fn main() {\n" + min + "print(-a)\n}", "", "3:7: 実行時エラー: 計算結果が i64"},
		{"0 で割る", `fn main() { print(1 / 0) }`, "", "1:21: 実行時エラー: 0 で割りました"},
		{"0 で割った余り", `fn main() { print(1 % 0) }`, "", "1:21: 実行時エラー: 0 で割りました"},
	}
	// 全部をまとめてリンクし、1 つのコンテナの中で順に実行する。
	dir := t.TempDir()
	programs := map[string]string{}
	for i, tt := range tests {
		prog, err := compile(writeSource(t, tt.src))
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		programs[filepath.Join(dir, fmt.Sprintf("app%d", i))] = prog.asm
	}
	if err := toolchain.LinkAll(programs); err != nil {
		t.Fatal(err)
	}
	const script = `cd /w; for a in app*; do ./$a >$a.out 2>$a.err; echo $? >$a.code; done`
	if out, err := exec.Command("docker", "run", "--rm", "--network=none", "-v", dir+":/w", "zuno-tools:1", "sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fmt.Sprintf("app%d", i)
			if got := read(app + ".out"); got != tt.want {
				t.Errorf("標準出力: got %q, want %q", got, tt.want)
			}
			wantCode := "0\n"
			if tt.wantErr != "" {
				wantCode = "1\n"
			}
			gotErr := read(app + ".err")
			if code := read(app + ".code"); code != wantCode {
				t.Errorf("終了コード: got %q, want %q\n%s", code, wantCode, gotErr)
			}
			if !strings.Contains(gotErr, tt.wantErr) || tt.wantErr == "" && gotErr != "" {
				t.Errorf("標準エラー出力: got %q, want %q", gotErr, tt.wantErr)
			}
		})
	}
}

// 空のコンテナ (scratch) でも動くことを確かめる。
func TestScratch(t *testing.T) {
	t.Parallel()
	needDocker(t)
	bin := build(t, `fn main() { print("こんにちは") }`)
	var out, errOut bytes.Buffer
	if err := toolchain.Run(bin, "", &out, &errOut); err != nil || out.String() != "こんにちは\n" {
		t.Errorf("%v %q %q", err, out.String(), errOut.String())
	}
}

// 見本が、言語を変えた後もコンパイルできることを確かめる。
func TestExamples(t *testing.T) {
	paths, err := filepath.Glob("../../examples/*.zn")
	if err != nil || len(paths) == 0 {
		t.Fatal("見本がありません", err)
	}
	for _, path := range append(paths, "../../bench/bench.zn") {
		if _, err := compile(path); err != nil {
			t.Error(err)
		}
	}
}

func needDocker(t *testing.T) {
	t.Helper()
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("Docker が動いていません")
	}
}

func build(t *testing.T, src string) string {
	t.Helper()
	prog, err := compile(writeSource(t, src))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	return bin
}

// random がどの数も同じくらいの割合で返すことと、new_id が重ならないことを確かめる。
func TestRandom(t *testing.T) {
	t.Parallel()
	needDocker(t)
	bin := build(t, `
fn main() {
  for _ in 0..60000 {
    print(random(6))
    print(random(1000))
  }
  for _ in 0..1000 {
    print(random(1))
    print(random(9223372036854775807))
    print(new_id())
  }
}`)
	var out bytes.Buffer
	if err := toolchain.Run(bin, "", &out, os.Stderr); err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(out.String())
	// 期待する回数とのずれの 2 乗を足したもの。公平なら、だいたい (種類の数 - 1) になる。
	uneven := func(offset, kinds int) float64 {
		counts := make([]float64, kinds)
		for i := offset; i < 120000; i += 2 {
			var n int
			fmt.Sscan(lines[i], &n)
			if n < 0 || n >= kinds {
				t.Fatalf("random(%d) が %d を返しました", kinds, n)
			}
			counts[n]++
		}
		want, sum := 60000/float64(kinds), 0.0
		for _, c := range counts {
			sum += (c - want) * (c - want) / want
		}
		return sum
	}
	// 公平でも、これを超えることが 100 万回に 1 回ほどある。
	if a, b := uneven(0, 6), uneven(1, 1000); a > 36 || b > 1230 {
		t.Errorf("偏っています: %.1f, %.1f", a, b)
	}
	seen := map[string]bool{}
	small := 0
	for i := 120000; i < len(lines); i += 3 {
		if lines[i] != "0" || seen[lines[i+1]] || seen[lines[i+2]] {
			t.Errorf("重なったか、範囲の外です: %v", lines[i:i+3])
		}
		seen[lines[i+1]], seen[lines[i+2]] = true, true
		if len(lines[i+1]) < 19 {
			small++
		}
	}
	if len(lines) != 123000 || small < 50 || small > 180 { // 1/9.2 が 18 桁以下
		t.Errorf("%d 行, 18 桁以下が %d", len(lines), small)
	}
}

// 終わりの番号は含まない。範囲もリストも、始めたときに 1 回だけ調べる。
const forSource = `
struct P { n: i64, name: str }
struct Bag { total: i64, list: [P; ..4], rows: [[i64; ..3]; ..3] }
fn main() {
  for i in 3..3 { print(i) }
  for i in 3..0 { print(i) }
  for i in -2..1 { print(i) }
  for i in 9223372036854775805..9223372036854775807 { print(i) }
  let mut end = 2
  for i in next(0)..next(end) { // 9 は、初めに 1 回ずつ
    end = 100
    if i == 1 { continue }
    print(i)
  }
  let words: [str; ..3] = ["a", "b", "c"]
  for s in words {
    if s == "c" { break }
    print(s)
  }
  let mut bag: Bag = { total: 0, list: [{ n: 1, name: "x" }, { n: 2, name: "y" }], rows: [[1, 2], [], [3]] }
  let mut last: P = { n: 0, name: "" }
  for p in bag.list {
    bag.total = bag.total + p.n // リストの外側の項目は変えてよい
    last = p
    last.n = last.n + 10
    let mut q = p
    q.n = 0
  }
  print(bag.total * 100 + last.n)
  for p in bag.list { print(p.name + to_str(p.n)) }
  for i in 0..bag.list.len { bag.list[i].n = i + 7 }
  for p in bag.list { print(p.n) }
  for row in bag.rows {
    for v in row { print(v) }
  }
  for _ in bag.rows { print("_") }
  print(find(bag.list, 8))
  print(find(bag.list, 9))
}
fn next(n: i64) -> i64 {
  print(9)
  return n
}
fn find(list: [P; ..4], n: i64) -> str {
  for p in list {
    if p.n == n { return p.name }
  }
  return "なし"
}
`

const forWant = "-2\n-1\n0\n9223372036854775805\n9223372036854775806\n9\n9\n0\na\nb\n312\nx1\ny2\n7\n8\n1\n2\n3\n_\n_\n_\ny\nなし\n"

// 別の名前で変更しても、元の値が変わらないことを確かめる。
const cloneSource = `
struct In { n: i64, tags: [str; ..3] }
struct Out { a: In, list: [In; ..3] }
fn main() {
  let mut a: In = { n: 1, tags: ["x"] }
  let mut b = a
  b.n = 2
  b.tags.push("y")
  print(a.n)
  print(a.tags.len)
  print(b.tags.len)

  let mut o: Out = { a, list: [a, b] }
  a.n = 3
  a.tags[0] = "z"
  print(o.a.n)
  print(o.a.tags[0])
  print(o.list[0].n)
  o.list[0].n = 4
  o.list.push(o.list[0])
  o.list[2].n = 5
  print(o.list[0].n)
  print(o.list[2].n)

  let kept = o.list[1] // 変更できない変数に入れた後で、元を変える
  o.list[1].n = 6
  o.list[1].tags.push("w")
  print(kept.n)
  print(kept.tags.len)

  let mut list = o.list
  list[0] = a
  a.n = 7
  print(list[0].n)
  print(o.list[0].n)

  let mut r = same(o.a)
  r.n = 8
  print(o.a.n)
  let mut p = pick(o)
  p.tags[0] = "q"
  print(o.list[0].tags[0])
  let two = twice()
  print(two[0].n + two[1].n * 10)

  let mut all: [In; ..3] = []
  let mut w: In = { n: 0, tags: [] }
  for i in 0..3 {
    w.n = i
    all.push(w)
  }
  print(all[0].n * 100 + all[1].n * 10 + all[2].n)
  a = b
  b.n = 9
  print(a.n)
}
fn same(x: In) -> In { return x }
fn pick(x: Out) -> In { return x.list[0] }
fn twice() -> [In; ..2] {
  let mut x: In = { n: 1, tags: [] }
  let mut out: [In; ..2] = [x, x]
  out[1].n = 2
  return out
}
`
const cloneWant = "1\n1\n2\n1\nx\n1\n4\n5\n2\n2\n3\n4\n1\nx\n21\n12\n2\n"
