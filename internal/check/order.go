package check

import (
	"strings"

	"zuno/internal/syntax"
)

// このファイルは、api がデータベースを使う順番を調べる。
//
//	確かめる → 読む → 決める → 書く
//
// 1. 書いた後に読まない。lock した行の変更も、書くことに数える。
// 2. for の中で読まない。N 件あれば N 回待つことになるため。
// 3. 読むのは 2 段まで。1 段は、MySQL との 1 往復。続けて書いた読み取りは 1 段にまとまる (batch.go)。
//
// これで、1 つの api が MySQL を待つ回数の上限が、コンパイルのときに決まる。
// 関数の中も、呼ばれる場所ごとに調べる。マスターデータはメモリにあるので、どこで読んでもよい。

const maxTrips = 2

// progress は、ある場所に来るまでにしたこと。道が分かれるときは、多いほう。
type progress struct {
	trips int        // 読むための往復の数
	wrote syntax.Pos // 最初に書いた場所。まだなら空
}

func later(a, b progress) progress {
	if a.wrote.Line == 0 {
		a.wrote = b.wrote
	}
	a.trips = max(a.trips, b.trips)
	return a
}

type order struct {
	c     *checker
	loops int
	now   progress
	exits []*progress // 呼び出しの内側ほど後ろ。return したときの状態を集める
	fresh map[*syntax.Local]bool
	err   error
}

// order は、全ての api を調べ、最初に見つけた誤りを返す。batch の後に呼ぶ。
func (c *checker) order() error {
	for _, fn := range c.file.Funcs {
		if fn.Sys || !strings.HasPrefix(fn.Name, "rt_api_") {
			continue
		}
		o := &order{c: c, fresh: map[*syntax.Local]bool{}}
		o.call(fn)
		if o.err != nil {
			return o.err
		}
	}
	return nil
}

func (o *order) call(fn *syntax.Func) {
	exit := &progress{}
	o.exits = append(o.exits, exit)
	if !o.stmts(fn.Body) {
		*exit = later(*exit, o.now)
	}
	o.exits = o.exits[:len(o.exits)-1]
	o.now = *exit
}

// stmts は文の並びを調べ、途中で必ず終わるなら true を返す。
func (o *order) stmts(list []syntax.Stmt) (ends bool) {
	for _, stmt := range list {
		if o.err != nil {
			return true
		}
		if s, ok := stmt.(*syntax.If); ok {
			o.exprs(s.Cond)
			before := o.now
			a := o.stmts(s.Then)
			then := o.now
			o.now = before
			b := o.stmts(s.Else)
			switch {
			case a && b:
				return true
			case b:
				o.now = then
			case !a:
				o.now = later(then, o.now)
			}
			continue
		}
		switch s := stmt.(type) {
		case *syntax.CallStmt:
			o.exprs(s.Call)
		case *syntax.Let:
			o.exprs(s.Value)
			switch s.Value.(type) {
			case *syntax.Record, *syntax.ListLit: // これから insert する行など。変更しても、まだ書いていない
				o.fresh[s.Local] = true
			}
		case *syntax.Assign:
			o.exprs(s.Target, s.Value)
			if o.savedRow(s.Target) {
				o.write(s.Pos)
			}
		case *syntax.While: // 中では読めないので、1 周だけ調べれば足りる。1 周もしないこともある
			o.exprs(s.Cond)
			before := o.now
			o.loops++
			o.stmts(s.Body)
			o.loops--
			o.now = later(before, o.now)
		case *syntax.Return:
			if s.Value != nil {
				o.exprs(s.Value)
			}
			exit := o.exits[len(o.exits)-1]
			*exit = later(*exit, o.now)
			return true
		case *syntax.Fail:
			return true
		}
	}
	return false
}

func (o *order) exprs(list ...syntax.Expr) {
	for _, x := range list {
		syntax.EachCall([]syntax.Stmt{&syntax.Return{Value: x}}, o.visit)
	}
}

func (o *order) visit(call *syntax.Call) {
	switch {
	case o.err != nil || call.Func == nil || call.Table != nil && call.Table.Master:
	case call.Name == "rt_db_group":
		o.read(call.Pos)
	case call.Table == nil:
		if !call.Func.Sys {
			o.call(call.Func)
		}
	case strings.HasPrefix(call.Name, "rt_take_"): // 往復は rt_db_group で数えた
	case readCall(call):
		o.read(call.Pos)
	default:
		o.write(call.Pos)
	}
}

func (o *order) write(pos syntax.Pos) {
	if o.now.wrote.Line == 0 {
		o.now.wrote = pos
	}
}

func (o *order) read(pos syntax.Pos) {
	o.now.trips++
	switch {
	case o.loops > 0:
		o.err = syntax.Errorf(pos, "for の中 (そこから呼ぶ関数も含む) では、行を読めません。ID のリストを作り、get_all か lock_all で一度に読みます")
	case o.now.wrote.Line != 0:
		o.err = syntax.Errorf(pos, "%d 行目で書いた後なので、もう行を読めません。使う行を全部読んでから、変更や insert をします", o.now.wrote.Line)
	case o.now.trips > maxTrips:
		o.err = syntax.Errorf(pos, "行を読むのは %d 段までですが、ここは %d 段目です。互いの結果を使わない読み取りは、続けて並べると 1 段にまとまります", maxTrips, o.now.trips)
	}
}

// savedRow は、変更すると保存される行 (lock した行) の項目への代入か。
func (o *order) savedRow(target syntax.Expr) bool {
	p, ok := pathOf(target)
	if !ok || len(p.steps) == 0 || o.fresh[p.root] {
		return false
	}
	t := p.root.Type
	return o.c.isRow(t) || t.Elem != nil && o.c.isRow(t.Elem)
}
