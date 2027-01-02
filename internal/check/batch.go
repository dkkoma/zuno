package check

import (
	"strings"

	"zuno/internal/syntax"
)

// maxBatch は、まとめて送る読み取りの数の上限。送る場所の空き (RT_SQL_LOW) に必ず収まる数。
const maxBatch = 8

// batch は、続けて書かれたテーブルの読み取りを、MySQL との 1 往復にまとめる。
//
//	let player = Player.get(id) else fail NoPlayer
//	let items: [PlayerItem; ..100] = PlayerItem.list(id)
//
// 後の読み取りが前の結果を使わないなら、SQL を全部溜めてから送り、結果を順番に受け取る。
// 前の読み取りで行がなければ、後ろの結果は捨てて、同じように失敗する。
func (c *checker) batch(stmts []syntax.Stmt) []syntax.Stmt {
	var out []syntax.Stmt
	for i := 0; i < len(stmts); {
		switch s := stmts[i].(type) {
		case *syntax.If:
			s.Then, s.Else = c.batch(s.Then), c.batch(s.Else)
		case *syntax.While:
			s.Body = c.batch(s.Body)
		}
		n := 0
		count := 0                // SQL の文の数
		made := map[string]bool{} // ここまでの読み取りが作る変数
		for i+n < len(stmts) {
			let, read := readLet(stmts[i+n])
			if read == nil || !simple(read.Args[:keyCount(read)], made) {
				break
			}
			count++
			if strings.HasPrefix(read.Name, "rt_lock_or_") {
				count++ // INSERT と SELECT
			}
			if count > maxBatch {
				break
			}
			made[let.Name] = true
			n++
		}
		if n < 2 {
			out = append(out, stmts[i])
			i++
			continue
		}
		call := func(pos syntax.Pos, name string, args []syntax.Expr) syntax.Stmt {
			return &syntax.CallStmt{Pos: pos, Call: &syntax.Call{Typed: syntax.Typed{Pos: pos, Type: syntax.Void}, Name: name, Args: args, Func: c.funcs[name]}}
		}
		out = append(out, call(stmts[i].Position(), "rt_db_group", nil))
		for _, stmt := range stmts[i : i+n] {
			_, read := readLet(stmt)
			args := append([]syntax.Expr{}, read.Args[:keyCount(read)]...)
			if aggregateRead(read) {
				args = append(args, read.Args[len(read.Args)-1]) // 行数の上限
			}
			form := read.Form
			if form == syntax.FormDirect { // 頼む項目は、普通の読み取りと同じ
				form = ""
			}
			out = append(out, call(read.Pos, strings.Replace(read.Name, "rt_", "rt_"+form+"ask_", 1), args))
		}
		for _, stmt := range stmts[i : i+n] {
			_, read := readLet(stmt)
			read.Name = strings.Replace(read.Name, "rt_", "rt_take_", 1)
			read.Func = c.target(read)
			out = append(out, stmt)
		}
		i += n
	}
	return out
}

// readLet は、let 名前 = テーブルの読み取り なら、その読み取りを返す。
func readLet(stmt syntax.Stmt) (*syntax.Let, *syntax.Call) {
	let, ok := stmt.(*syntax.Let)
	if !ok {
		return nil, nil
	}
	value := let.Value
	if clone, ok := value.(*syntax.Clone); ok {
		value = clone.X
	}
	call, ok := value.(*syntax.Call)
	if !ok || call.Table == nil || call.Table.Master || call.Func == nil {
		return nil, nil
	}
	if !readCall(call) {
		return nil, nil
	}
	return let, call
}

// readCall は、テーブルの操作のうち、行を読むものか。
func readCall(call *syntax.Call) bool {
	for _, method := range []string{"get", "lock", "list", "first", "last"} {
		if strings.HasPrefix(call.Name, "rt_"+method+"_") {
			return true
		}
	}
	return false
}

// aggregateRead は、リストを返す読み取りか。
func aggregateRead(read *syntax.Call) bool {
	return read.Type.Elem != nil
}

// keyCount は、読み取りの引数のうち、先頭からいくつがキーか。
func keyCount(read *syntax.Call) int {
	if aggregateRead(read) {
		return len(read.Args) - 2 // 後ろに、リストの場所と行数の上限
	}
	return len(read.Args) - 1 // 後ろに、行がないときのエラーの名前
}

// simple は、2 回計算しても同じ結果になり、made の変数を使わない式だけか。
func simple(exprs []syntax.Expr, made map[string]bool) bool {
	for _, x := range exprs {
		switch x := x.(type) {
		case *syntax.IntLit, *syntax.BoolLit, *syntax.StringLit:
		case *syntax.Name:
			if x.Local != nil && made[x.Name] {
				return false
			}
		case *syntax.Select:
			if !simple([]syntax.Expr{x.X}, made) {
				return false
			}
		case *syntax.Record:
			if !simple(x.Values, made) {
				return false
			}
		case *syntax.ListLit:
			if !simple(x.Elems, made) {
				return false
			}
		case *syntax.Narrow:
			if !simple([]syntax.Expr{x.X}, made) {
				return false
			}
		case *syntax.Unary:
			if !simple([]syntax.Expr{x.X}, made) {
				return false
			}
		case *syntax.Binary:
			if !simple([]syntax.Expr{x.X, x.Y}, made) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
