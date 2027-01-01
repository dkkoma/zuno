package check

import (
	"strings"

	"zuno/internal/syntax"
)

// このファイルは「終わりの決まらない処理」を書けなくする検査と、for の置き換えを受け持つ。
//
// 繰り返しは for だけで、回数は始めるときに決まる。関数は、自分自身を (他の関数を通しても)
// 呼べない。この 2 つで、どの api も必ず終わり、関数の深さはコンパイルのときに決まる。

// forLoop は for を検査し、while を使った同じ意味の文に置き換える。
//
//	for x in list { 中身 }   ->   let all = list
//	                              let end = all.len
//	                              let mut i = 0
//	                              while i < end { let x = all[i]; 中身 } (1 周ごとに i を 1 増やす)
//
// 中では list を変更できないので、長さは変わらず、添字の検査も、要素の複製もいらない。
func (c *checker) forLoop(s *syntax.For) ([]syntax.Stmt, error) {
	typed := func(t *syntax.Type) syntax.Typed { return syntax.Typed{Pos: s.Pos, Type: t} }
	number := func(n int64) syntax.Expr { return &syntax.IntLit{Typed: typed(syntax.Int), Value: n} }
	local := func(name string, t *syntax.Type) *syntax.Local {
		l := &syntax.Local{Name: name, Type: t}
		c.fn.Locals = append(c.fn.Locals, l)
		return l
	}
	use := func(l *syntax.Local) syntax.Expr {
		return &syntax.Name{Typed: typed(l.Type), Name: l.Name, Local: l}
	}
	let := func(l *syntax.Local, value syntax.Expr) syntax.Stmt {
		return &syntax.Let{Pos: s.Pos, Name: l.Name, Value: value, Local: l}
	}
	if s.Name != "_" && (c.lookup(s.Name) != nil || c.consts[s.Name] != nil) {
		return nil, syntax.Errorf(s.Pos, "変数 %s は既にあります", s.Name)
	}

	var out, head []syntax.Stmt
	scope := map[string]*syntax.Local{}
	index := local(s.Name+" の番号", syntax.Int)
	end := local(s.Name+" の終わり", syntax.Int)
	if s.From != nil {
		if err := c.want(&s.From, syntax.Int); err != nil {
			return nil, err
		}
		if err := c.want(&s.X, syntax.Int); err != nil {
			return nil, err
		}
		out = []syntax.Stmt{let(index, s.From), let(end, s.X)}
		scope[s.Name] = index
	} else {
		typ, err := c.expr(&s.X, nil)
		if err != nil {
			return nil, err
		}
		if typ.Elem == nil {
			return nil, syntax.Errorf(s.X.Position(), "for で回せるのは、リストか 0..10 のような範囲だけです。これは %s です", typ)
		}
		if p, ok := pathOf(s.X); ok {
			c.frozen = append(c.frozen, p)
			defer func() { c.frozen = c.frozen[:len(c.frozen)-1] }()
		}
		all := local(s.Name+" のリスト", typ)
		out = []syntax.Stmt{
			let(all, s.X),
			let(end, &syntax.Select{Typed: typed(syntax.Int), X: use(all), Name: "len"}),
			let(index, number(0)),
		}
		if s.Name != "_" {
			item := local(s.Name, typ.Elem)
			head = []syntax.Stmt{let(item, &syntax.Index{Typed: typed(typ.Elem), X: use(all), I: use(index), Safe: true})}
			scope[s.Name] = item
		}
	}
	if s.Name != "_" {
		c.scopes = append(c.scopes, scope)
		defer func() { c.scopes = c.scopes[:len(c.scopes)-1] }()
	}
	c.loops++
	defer func() { c.loops-- }()
	if err := c.block(&s.Body); err != nil {
		return nil, err
	}
	// 終わりより小さいときだけ増やすので、あふれない。
	step := &syntax.Call{Typed: typed(syntax.Int), Name: "wrap_add", Args: []syntax.Expr{use(index), number(1)}}
	return append(out, &syntax.While{
		Pos:  s.Pos,
		Cond: &syntax.Binary{Typed: typed(syntax.Bool), Op: "<", X: use(index), Y: use(end)},
		Body: append(head, s.Body...),
		Next: []syntax.Stmt{&syntax.Assign{Pos: s.Pos, Target: use(index), Value: step}},
	}), nil
}

// path は、変数からたどった場所。bag.items[3].name なら、bag と [items [] name]。
type path struct {
	root  *syntax.Local
	steps []string
}

// pathOf は、x が変数の中の場所なら、それを返す。
func pathOf(x syntax.Expr) (path, bool) {
	switch x := x.(type) {
	case *syntax.Name:
		return path{root: x.Local}, x.Local != nil
	case *syntax.Select:
		p, ok := pathOf(x.X)
		p.steps = append(p.steps, x.Name)
		return p, ok
	case *syntax.Index:
		p, ok := pathOf(x.X)
		p.steps = append(p.steps, "[]")
		return p, ok
	}
	return path{}, false
}

// notFrozen は、変更するものが、今 for で回しているリストや、それを含むものでないことを確かめる。
func (c *checker) notFrozen(target syntax.Expr) error {
	p, ok := pathOf(target)
	if !ok || c.fn.Sys {
		return nil
	}
	for _, f := range c.frozen {
		n := min(len(p.steps), len(f.steps))
		if p.root == f.root && strings.Join(p.steps[:n], ".") == strings.Join(f.steps[:n], ".") {
			return syntax.Errorf(target.Position(), "for で回している間、そのリストは変更できません。for i in 0..リスト.len と、番号で回せば変更できます")
		}
	}
	return nil
}

// noRecursion は、アプリの関数が、自分自身を呼ばないことを確かめる。
func (c *checker) noRecursion() error {
	state := map[*syntax.Func]int{} // 1 なら調べている途中、2 なら済んだ
	var stack []string
	var visit func(fn *syntax.Func) error
	visit = func(fn *syntax.Func) error {
		state[fn] = 1
		stack = append(stack, fn.Name)
		var err error
		syntax.EachCall(fn.Body, func(call *syntax.Call) {
			if err != nil || call.Func == nil || call.Func.Sys {
				return
			}
			switch state[call.Func] {
			case 0:
				err = visit(call.Func)
			case 1:
				i := len(stack) - 1
				for stack[i] != call.Func.Name {
					i--
				}
				way := strings.Join(append(append([]string{}, stack[i:]...), call.Func.Name), " → ")
				err = syntax.Errorf(call.Pos, "関数が自分自身を呼ぶこと (再帰) はできません: %s", way)
			}
		})
		stack = stack[:len(stack)-1]
		state[fn] = 2
		return err
	}
	for _, fn := range c.file.Funcs {
		if !fn.Sys && state[fn] == 0 {
			if err := visit(fn); err != nil {
				return err
			}
		}
	}
	return nil
}
