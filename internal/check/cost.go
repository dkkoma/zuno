package check

import (
	"fmt"
	"math"
	"strings"

	"zuno/internal/syntax"
)

// このファイルは、api 1 つが最悪でどれだけ読み書きするかを数える。
//
// for の回数には上限があり、再帰はなく、リストにも上限がある。だから、動かさなくても、
// 順番の検査 (order.go) で api の中をたどるついでに、掛け算と足し算だけで求められる。
// 数えるのは、成功して終わる道だけ。道が分かれるときは、多いほうを取る。

// Cost は、リクエスト 1 つが成功したときの上限。syntax.Unknown なら、決められない。
type Cost struct {
	API    *syntax.API
	Trips  int64    // MySQL との往復
	Reads  int64    // 読む行
	Writes int64    // 書く行。idempotent の記録も 1 行と数える
	Bytes  int64    // 応答の本文。長さの決まっていない文字列の中身を除く
	Texts  int64    // 応答の中の、長さの決まっていない文字列の数
	Why    []string // 決められない理由
}

// Unknown は「上限が決まらない」を表す。どんな数より大きいので、大きいほうを取れば残る。
const Unknown = math.MaxInt64

func plus(a, b int64) int64 {
	if a > Unknown-b {
		return Unknown
	}
	return a + b
}

func times(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	if a > Unknown/b {
		return Unknown
	}
	return a * b
}

// work は、ある場所に来るまでにした仕事の量。
type work struct {
	reads  int64
	writes int64
	locked int64 // 確保した行。変更すれば、最後に書く
	stmts  int64 // 書く SQL の数と長さ。多いと、途中で先に送る
	sql    int64
}

func (w work) each(other work, f func(a, b int64) int64) work {
	return work{f(w.reads, other.reads), f(w.writes, other.writes), f(w.locked, other.locked), f(w.stmts, other.stmts), f(w.sql, other.sql)}
}

func larger(a, b int64) int64 { return max(a, b) }

// repeat は、before から after までにした仕事を、n 回したときの量。
func repeat(before, after work, n int64) work {
	return before.each(after, func(a, b int64) int64 {
		if b == Unknown {
			return Unknown
		}
		return plus(a, times(b-a, n))
	})
}

// 途中で先に送る境目。mysql.zn の rt_sql_space より、少し早めに見積もる。
const (
	flushStmts = 1000
	flushBytes = 680000
)

// cost は、調べ終えた api の結果をまとめる。
func (o *order) cost(api *syntax.API) Cost {
	w := o.now.work
	cost := Cost{API: api, Trips: int64(o.now.trips), Reads: w.reads, Writes: w.writes, Why: o.why}
	if o.saves {
		cost.Writes = plus(cost.Writes, w.locked)
	}
	if api.Once {
		cost.Writes = plus(cost.Writes, 1)
	}
	if cost.Writes > 0 || w.locked > 0 { // 書く分と COMMIT を、最後にまとめて送る
		cost.Trips++
		if w.stmts == Unknown || w.sql == Unknown {
			cost.Trips = Unknown
		} else {
			cost.Trips += w.stmts/flushStmts + w.sql/flushBytes
		}
	}
	cost.Bytes = int64(len("{}"))
	if api.Result != nil {
		cost.Bytes, cost.Texts = o.c.jsonSize(api.Result)
	}
	return cost
}

// jsonSize は、型 t の値を JSON で書いたときの、最大の長さと、長さの決まっていない文字列の数。
func (c *checker) jsonSize(t *syntax.TypeExpr) (bytes, texts int64) {
	switch {
	case t.Opt:
		inner := *t
		inner.Opt = false
		bytes, texts = c.jsonSize(&inner)
		return max(bytes, int64(len("null"))), texts
	case t.Elem != nil:
		bytes, texts = c.jsonSize(t.Elem)
		return plus(1, times(plus(bytes, 1), t.Cap)), times(texts, t.Cap) // カンマは、要素より 1 つ少ない
	case t.Name == "str" && t.Cap > 0:
		return int64(len(`""`)) + t.Cap*int64(len(`\u001f`)), 0 // 1 文字が、一番長くて 6 バイト
	case t.Name == "str":
		return int64(len(`""`)), 1
	case t.Name == "Instant": // ログでは "2027-01-01T00:00:00.000Z" だが、応答では 1970 年からのミリ秒
		return int64(len("-62135596800000")), 0
	}
	if size := syntax.JSONSize(t.Name); size > 0 {
		return int64(size), 0
	}
	fields := c.types[t.Name].Struct.Fields
	if len(fields) == 0 {
		return int64(len("{}")), 0
	}
	bytes = 1
	for _, f := range fields {
		b, n := c.jsonSize(f.Expr)
		bytes, texts = plus(bytes, plus(b, int64(len(`"":,`)+len(f.Name)))), plus(texts, n)
	}
	return bytes, texts
}

// rowSQL は、行 1 つを書く SQL の長さ。文字列は 16 進で書くので、1 文字が最大 8 文字になる。
// add の文には、同じ項目の名前が 4 回出てくる。
func rowSQL(t *syntax.Table, fields []*syntax.Field) int64 {
	size := int64(len(t.Name) + 60)
	for _, f := range fields {
		size += int64(4*len(f.Name)+len(t.Name)+50) + f.Expr.Cap*8
	}
	return size
}

// readRows は、読み取りが返す行の上限。
func readRows(call *syntax.Call) int64 {
	if call.Type.Elem == nil {
		return 1
	}
	rows := call.Type.Cap
	if strings.HasPrefix(call.Func.Name, "rt_get_all_") || strings.HasPrefix(call.Func.Name, "rt_take_get_all_") ||
		strings.HasPrefix(call.Func.Name, "rt_lock_all_") || strings.HasPrefix(call.Func.Name, "rt_take_lock_all_") {
		rows = min(rows, call.Args[len(call.Args)-3].ExprType().Cap) // 渡した ID の数より多くは返らない
	}
	return rows
}

// countRead は、行を読む操作を数える。
func (o *order) countRead(call *syntax.Call) {
	rows, w := readRows(call), &o.now.work
	w.reads = plus(w.reads, rows)
	if !strings.Contains(call.Func.Name, "_lock_") {
		return
	}
	n := rows
	if strings.Contains(call.Func.Name, "_lock_or_") { // なければ作るので、いつも書くことに数える
		w.writes, n = plus(w.writes, 1), 2
	} else {
		w.locked = plus(w.locked, rows)
	}
	w.stmts, w.sql = plus(w.stmts, n), plus(w.sql, times(n, rowSQL(call.Table, call.Table.Fields)))
}

// countWrite は、行を書く操作を数える。
func (o *order) countWrite(call *syntax.Call) {
	w := &o.now.work
	rows, fields := int64(1), call.Table.Fields
	if strings.HasPrefix(call.Func.Name, "rt_delete_") {
		if fields = fields[:len(call.Args)]; len(fields) < call.Table.Keys {
			rows = Unknown
			o.because(call.Pos, "delete_all は、key の前半が同じ行を全部消すので、行の数が決まりません")
		}
	}
	w.stmts, w.sql, w.writes = plus(w.stmts, 1), plus(w.sql, rowSQL(call.Table, fields)), plus(w.writes, rows)
}

func (o *order) because(pos syntax.Pos, format string, args ...any) {
	text := fmt.Sprintf("%d:%d: %s", pos.Line, pos.Col, fmt.Sprintf(format, args...))
	for _, have := range o.why {
		if have == text {
			return
		}
	}
	o.why = append(o.why, text)
}

// ---- 数の範囲 ----

// limits は、数の取りうる範囲。for の回数を決めるために使う。
type limits struct{ low, high int64 }

// anything は、何も分からないときの範囲。
var anything = limits{math.MinInt64, Unknown}

// numbers は、api の引数のうち、型に範囲が書いてあるものを覚える。外れた値は、届いたときに断っている。
func (o *order) numbers(api *syntax.API, fn *syntax.Func) {
	for i, p := range fn.Params {
		if p.Expr.Range && !p.Expr.Opt && !p.Mut {
			o.known[fn.ParamLocals[i]] = limits{p.Expr.Min, p.Expr.Max}
		}
	}
}

// learn は、変わらない変数に入れる値の範囲を覚える。
func (o *order) learn(local *syntax.Local, value syntax.Expr) {
	if local == nil || local.Mut || local.Type != syntax.Int && local.Type != syntax.I32 {
		return
	}
	o.known[local] = o.limits(value)
}

func (o *order) limits(x syntax.Expr) limits {
	switch x := x.(type) {
	case *syntax.IntLit:
		return limits{x.Value, x.Value}
	case *syntax.Narrow: // 入りきらなければ、ここで失敗する
		return o.limits(x.X)
	case *syntax.Name:
		if x.Const != nil {
			return limits{x.Const.Value, x.Const.Value}
		}
		if have, ok := o.known[x.Local]; ok && x.Local != nil {
			return have
		}
	case *syntax.Select:
		if t := x.X.ExprType(); x.Name == "len" && t.Elem != nil {
			return limits{0, t.Cap}
		}
	case *syntax.Binary:
		a, b := o.limits(x.X), o.limits(x.Y)
		if a.low < 0 || b.low < 0 {
			break
		}
		switch x.Op { // あふれれば失敗するので、負になることはない
		case "+":
			return limits{plus(a.low, b.low), plus(a.high, b.high)}
		case "*":
			return limits{times(a.low, b.low), times(a.high, b.high)}
		}
	}
	return anything
}

// rounds は、for から作った while が回る回数の上限。番号の変数には、中での範囲を覚える。
func (o *order) rounds(s *syntax.While) int64 {
	cond, ok := s.Cond.(*syntax.Binary)
	if !ok {
		return Unknown
	}
	index, end := cond.X.(*syntax.Name), cond.Y.(*syntax.Name)
	from, to := o.limits(index), o.limits(end)
	if to.high == Unknown || from.low == math.MinInt64 {
		o.known[index.Local] = limits{from.low, Unknown}
		return Unknown
	}
	if to.high <= from.low {
		return 0
	}
	o.known[index.Local] = limits{from.low, to.high - 1}
	if from.low < 0 && to.high > math.MaxInt64+from.low {
		return Unknown
	}
	return to.high - from.low
}
