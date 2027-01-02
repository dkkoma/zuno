package check

import (
	"zuno/internal/syntax"
)

// skipped は、MySQL に頼まなかった項目を、プログラムが使っていないことを確かめる。
//
// どの項目が要るかは、internal/server/columns.go が、変数の名前を見て決めている。そこに誤りがあると、
// 読んでいない値を 0 とみなして保存し、データを壊す。そこで、型の検査が終わった後の、名前ではなく
// 変数そのものを指す構文木で、もう一度調べる。ここで見つかるのは、zuno の誤り。
func (c *checker) skipped(fn *syntax.Func) error {
	skip := map[*syntax.Local]uint64{}
	table := map[*syntax.Local]*syntax.Table{}
	fine := map[*syntax.Name]bool{} // 正しい使い方をしている場所
	bug := func(pos syntax.Pos) error {
		return syntax.Errorf(pos, "zuno の誤り: 読んでいない項目を使っています")
	}

	// 行か行のリストを、別の変数に入れる所をたどる。for は、もう let に置き換わっている。
	var lets func(stmts []syntax.Stmt)
	lets = func(stmts []syntax.Stmt) {
		for _, stmt := range stmts {
			switch s := stmt.(type) {
			case *syntax.Let:
				value := s.Value
				if clone, ok := value.(*syntax.Clone); ok {
					value = clone.X
				}
				if call, ok := value.(*syntax.Call); ok && call.Skip != 0 {
					skip[s.Local], table[s.Local] = call.Skip, call.Table
				} else if n := rowName(value); n != nil && skip[n.Local] != 0 {
					skip[s.Local], table[s.Local] = skip[n.Local], table[n.Local]
					fine[n] = true
				}
			case *syntax.If:
				lets(s.Then)
				lets(s.Else)
			case *syntax.While:
				lets(s.Body)
				lets(s.Next)
			}
		}
	}
	lets(fn.Body)
	if len(skip) == 0 {
		return nil
	}
	var err error
	var names []*syntax.Name
	syntax.EachExpr(fn.Body, func(x syntax.Expr) {
		switch x := x.(type) {
		case *syntax.Name:
			names = append(names, x)
		case *syntax.Select:
			n := rowName(x.X)
			if n == nil || skip[n.Local] == 0 {
				return
			}
			fine[n] = true
			if x.Field == nil { // .len
				return
			}
			for i, f := range table[n.Local].Fields {
				if f.Name == x.Name && skip[n.Local]>>i&1 != 0 && err == nil {
					err = bug(x.Pos)
				}
			}
		}
	})
	for _, n := range names {
		if skip[n.Local] != 0 && !fine[n] && err == nil {
			err = bug(n.Pos)
		}
	}
	return err
}

// rowName は、x が items か items[i] なら、items を返す。
func rowName(x syntax.Expr) *syntax.Name {
	if i, ok := x.(*syntax.Index); ok {
		x = i.X
	}
	n, _ := x.(*syntax.Name)
	return n
}
