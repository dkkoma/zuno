package codegen

import (
	"fmt"
	"strconv"
	"strings"
)

// このファイルは、作ったアセンブリから無駄を取り除く。
//
// codegen.go は「式の結果は必ず rax に入れる」という単純な約束で命令を並べるので、
//
//	mov rax, r12
//	mov rdi, rax
//
// のように、経由するだけの移動がたくさんできる。ここでは関数 1 つ分の命令を見渡し、
// 結果を変えずに、移動をまとめたり、使われない計算を消したりする。

// ins は命令 1 つか、飛び先の名前 1 つ。
type ins struct {
	label   string // 飛び先の名前なら、op は空
	op      string
	args    []string
	comment string
	role    int   // 関数の出入りのための命令なら、その種類
	callee  *regs // 呼び出しなら、呼ばれる関数が読む引数のレジスタ。分からなければ nil
}

func (x *ins) String() string {
	switch {
	case x.op == "":
		if x.label == "" {
			return x.comment
		}
		return x.label + ":"
	case len(x.args) == 0:
		return "  " + x.op
	}
	return "  " + x.op + " " + strings.Join(x.args, ", ") + x.comment
}

// parse は「mov rax, [rbx + 8]  # 説明」を分ける。
func parse(line string) *ins {
	x := &ins{}
	if i := strings.Index(line, "  #"); i >= 0 {
		line, x.comment = line[:i], line[i:]
	}
	op, rest, _ := strings.Cut(line, " ")
	x.op = op
	if rest != "" {
		x.args = strings.Split(rest, ", ")
	}
	return x
}

// ---- レジスタ ----

// regs は、ビットで表したレジスタの集まり。flags は、比較や計算の結果が残る場所。
type regs uint32

const flags regs = 1 << 16

// names は、同じレジスタの 64、32、16、8 ビットの呼び名。regIndex は、呼び名から番号と幅の番号を引く表。
var names, regIndex = func() (names [16][4]string, index map[string][2]int) {
	for i, n := range []string{"ax", "cx", "dx", "bx", "sp", "bp", "si", "di"} {
		low := n + "l"
		if i < 4 {
			low = n[:1] + "l"
		}
		names[i] = [4]string{"r" + n, "e" + n, n, low}
	}
	for i := 8; i < 16; i++ {
		n := fmt.Sprintf("r%d", i)
		names[i] = [4]string{n, n + "d", n + "w", n + "b"}
	}
	index = map[string][2]int{}
	for i := range names {
		for w, n := range names[i] {
			index[n] = [2]int{i, w}
		}
	}
	return names, index
}()

func set(list ...string) (s regs) {
	for _, n := range list {
		s |= 1 << regIndex[n][0]
	}
	return s
}

var (
	argSet    = set(argRegs...)
	savedSet  = set(saved...)
	scratch   = argSet | set("rax", "rcx", "rdx") | flags // 関数を呼ぶと壊れる
	rax       = set("rax")
	rcx       = set("rcx")
	rdx       = set("rdx")
	handUses  = map[string]regs{"rt_alloc": rax, "rt_try": rax, "rt_copy": set("rdi", "rsi", "rdx"), "rt_panic": set("rsi", "rdx"), "rt_throw": 0, "rt_cpu_has_sha": 0}
	untracked = set("rsp", "rbp")
)

func isMem(arg string) bool { return strings.HasSuffix(arg, "]") }

// inMem は、[ ] の中で使っているレジスタ。
func inMem(arg string) (s regs) {
	i := strings.IndexByte(arg, '[')
	for _, word := range strings.FieldsFunc(arg[i:], func(r rune) bool { return strings.ContainsRune("[]+-* ", r) }) {
		if r, ok := regIndex[word]; ok {
			s |= 1 << r[0]
		}
	}
	return s &^ untracked
}

// reads は、arg の値を読むときに使うレジスタ。
func reads(arg string) regs {
	if isMem(arg) {
		return inMem(arg)
	}
	if r, ok := regIndex[arg]; ok {
		return 1 << r[0] &^ untracked
	}
	return 0
}

// effect は、命令が読むもの、書くもの、名前を変えられないもの。
type effect struct{ uses, defs, fixed regs }

func (x *ins) effect() effect {
	if x.op == "" {
		return effect{}
	}
	// 1 つ目に書く。読んでから書く命令なら modify。
	write := func(modify bool, more regs) effect {
		e := effect{defs: more}
		for _, a := range x.args[1:] {
			e.uses |= reads(a)
		}
		dst := x.args[0]
		if isMem(dst) {
			e.uses |= inMem(dst)
			return e
		}
		r := regIndex[dst]
		e.defs |= 1 << r[0] &^ untracked
		if modify || r[1] >= 2 { // 8 ビットや 16 ビットだけ書くと、残りは元のまま
			e.uses |= reads(dst)
		}
		return e
	}
	switch x.op {
	case "mov", "movzx", "movsxd", "lea":
		return write(false, 0)
	case "xor", "sub":
		if x.args[0] == x.args[1] {
			return effect{defs: reads(x.args[0]) | flags}
		}
		return write(true, flags)
	case "add", "and", "or":
		return write(true, flags)
	case "imul":
		if len(x.args) == 1 {
			return effect{uses: rax | reads(x.args[0]), defs: rax | rdx | flags, fixed: rax | rdx}
		}
		return write(len(x.args) == 2, flags)
	case "neg", "bswap", "inc", "dec":
		return write(true, flags)
	case "bsr", "bsf":
		return write(true, flags)
	case "shl", "sar", "shr":
		e := write(true, flags)
		if x.args[1] == "cl" {
			e.fixed = rcx
		}
		return e
	case "cmp", "test":
		return effect{uses: reads(x.args[0]) | reads(x.args[1]), defs: flags}
	case "cmovs":
		e := write(true, 0)
		e.uses |= flags
		return e
	case "cqo":
		return effect{uses: rax, defs: rdx, fixed: rax | rdx}
	case "idiv":
		return effect{uses: rax | rdx | reads(x.args[0]), defs: rax | rdx | flags, fixed: rax | rdx}
	case "movdqu": // xmm レジスタは追わない
		return effect{uses: reads(x.args[0]) | reads(x.args[1])}
	case "push":
		return effect{uses: reads(x.args[0])}
	case "pop":
		return effect{defs: reads(x.args[0])}
	case "leave":
		return effect{}
	case "ret":
		return effect{uses: rax | rdx | savedSet, fixed: rax | rdx | savedSet}
	case "syscall":
		return effect{uses: set("rax", "rdi", "rsi", "rdx", "r10", "r8", "r9"), defs: set("rax", "rcx", "r11"), fixed: scratch}
	case "call":
		uses, ok := handUses[x.args[0]]
		if !ok {
			uses = argSet
		}
		if x.callee != nil {
			uses = *x.callee
		}
		if x.args[0] == "rt_alloc" { // 引数用のレジスタは壊さない約束。lower.go の quiet もこれに頼る
			return effect{uses: uses, defs: rax | rcx | rdx | flags, fixed: rax | rcx | rdx}
		}
		return effect{uses: uses, defs: scratch, fixed: scratch}
	case "jmp":
		if strings.HasPrefix(x.args[0], ".L") {
			return effect{}
		}
		uses, ok := handUses[x.args[0]]
		if !ok {
			uses = argSet | savedSet // 末尾呼び出し。退避したレジスタは、もう戻してある
		}
		if x.callee != nil {
			uses = *x.callee | savedSet
		}
		return effect{uses: uses, fixed: scratch | savedSet}
	}
	if strings.HasPrefix(x.op, "set") { // 直後の movzx で、上のビットを 0 にする約束
		return effect{uses: flags, defs: reads(x.args[0])}
	}
	if x.op[0] == 'j' {
		return effect{uses: flags}
	}
	panic("codegen: 最適化が知らない命令: " + x.op)
}

func (x *ins) isJump() bool   { return x.op != "" && x.op[0] == 'j' }
func (x *ins) stops() bool    { return x.op == "jmp" || x.op == "ret" }
func (x *ins) target() string { return x.args[0] }

// ---- 全体の流れ ----

func optimize(code []*ins) []*ins {
	for range 6 {
		n := len(code)
		code = tidy(code)
		code = stackPairs(code)
		code = backward(code)
		forward(code)
		code = removeDead(code)
		if len(code) == n {
			break
		}
	}
	return tidy(compareMemory(tidy(code)))
}

// compareMemory は、「メモリを読む、比べる」を、メモリと直接比べる 1 つの命令にする。
func compareMemory(code []*ins) []*ins {
	after, _ := live(code)
	next := func(i int) int {
		for i++; i < len(code) && isComment(code[i]); i++ {
		}
		return i
	}
	for i, x := range code {
		j := next(i)
		if j >= len(code) || !isLoad(x) {
			continue
		}
		y, r := code[j], x.args[0]
		if y.op != "cmp" && y.op != "test" || after[j]&reads(r) != 0 {
			continue
		}
		wide := names[regIndex[r][0]][0]
		right := y.args[1]
		if y.op == "test" {
			if y.args[0] != right || y.args[0] != wide {
				continue
			}
			right = "0"
		} else if y.args[0] != wide || reads(right)&reads(r) != 0 || !isImm32(right) && (isMem(right) || reads(right) == 0) {
			continue
		}
		switch {
		case x.op == "mov" && r == wide:
			code[i] = &ins{op: "cmp", args: []string{"qword ptr " + bare(x.args[1]), right}, comment: x.comment}
			code[j] = nil
		case x.op == "movzx" && strings.HasPrefix(x.args[1], "byte ptr") && isImm32(right):
			// 1 バイトの比較は符号の扱いが変わるので、等しいかだけを調べるときに限る。
			k := next(j)
			if v, _ := strconv.Atoi(right); v < 0 || v > 127 || k >= len(code) || code[k].op != "je" && code[k].op != "jne" || after[k]&flags != 0 {
				continue
			}
			code[i] = &ins{op: "cmp", args: []string{x.args[1], right}, comment: x.comment}
			code[j] = nil
		}
		if code[j] == nil {
			code[j] = &ins{comment: "  #"}
		}
	}
	return code
}

// drop は、nil にした命令を詰める。
func drop(code []*ins) []*ins {
	kept := code[:0]
	for _, x := range code {
		if x != nil {
			kept = append(kept, x)
		}
	}
	return kept
}

func isComment(x *ins) bool { return x.op == "" && x.label == "" }

// tidy は、飛び先を整理し、決して実行されない命令を消す。
func tidy(code []*ins) []*ins {
	at := map[string]int{}
	for i, x := range code {
		if x.label != "" {
			at[x.label] = i
		}
	}
	next := func(i int) int { // i 以降で最初の命令
		for i < len(code) && (code[i] == nil || code[i].op == "") {
			i++
		}
		return i
	}
	// 飛んだ先がまた jmp なら、最初からその先へ飛ぶ。
	for _, x := range code {
		for hop := 0; x.isJump() && hop < 8; hop++ {
			i, ok := at[x.target()]
			if !ok {
				break
			}
			if i = next(i); i == len(code) || code[i].op != "jmp" || !strings.HasPrefix(code[i].target(), ".L") || code[i].target() == x.target() {
				break
			}
			x.args = []string{code[i].target()}
		}
	}
	reachable := true
	for i, x := range code {
		if x.label != "" {
			reachable = true
		}
		if !reachable && x.op != "" {
			code[i] = nil
			continue
		}
		if x.op == "" {
			continue
		}
		reachable = !x.stops()
		// すぐ後ろへ飛ぶだけの jmp と、「条件なら A、でなければ B へ飛ぶ。A:」の形。
		if x.isJump() && strings.HasPrefix(x.target(), ".L") {
			for j := i + 1; j < len(code) && code[j].op == ""; j++ {
				if code[j].label == x.target() {
					code[i] = nil
					reachable = true
					break
				}
			}
			if code[i] != nil && x.op != "jmp" {
				if j := next(i + 1); j < len(code) && code[j].op == "jmp" && strings.HasPrefix(code[j].target(), ".L") && plain(code[i+1:j]) {
					for k := j + 1; k < len(code) && code[k].op == ""; k++ {
						if code[k].label == x.target() {
							x.op, x.args = opposite(x.op), code[j].args
							code[j] = &ins{}
							break
						}
					}
				}
			}
		}
	}
	code = drop(code)
	used := map[string]bool{}
	for _, x := range code {
		if x.isJump() {
			used[x.target()] = true
		}
	}
	for i, x := range code {
		if strings.HasPrefix(x.label, ".L") && !used[x.label] || x.op == "" && x.label == "" && x.comment == "" {
			code[i] = nil
		}
	}
	return drop(code)
}

// plain は、飛び先がないか。
func plain(code []*ins) bool {
	for _, x := range code {
		if x.label != "" {
			return false
		}
	}
	return true
}

func opposite(op string) string {
	if op[1] == 'n' {
		return "j" + op[2:]
	}
	if other := map[string]string{"jl": "jge", "jge": "jl", "jg": "jle", "jle": "jg", "ja": "jbe", "jbe": "ja", "jae": "jb", "jb": "jae"}[op]; other != "" {
		return other
	}
	return "jn" + op[1:]
}

// live は、命令ごとに「その直後に、まだ必要なレジスタ」を求める。
// ループがあるので、変わらなくなるまで後ろから前へ繰り返す。
func live(code []*ins) (after []regs, atLabel map[string]regs) {
	after = make([]regs, len(code))
	atLabel = map[string]regs{}
	effects := make([]effect, len(code))
	for i, x := range code {
		effects[i] = x.effect()
	}
	for changed := true; changed; {
		changed = false
		var now regs
		for i := len(code) - 1; i >= 0; i-- {
			x := code[i]
			if x.stops() {
				now = 0
			}
			if x.isJump() {
				now |= atLabel[x.target()]
			}
			after[i] = now
			now = now&^effects[i].defs | effects[i].uses
			if x.label != "" && atLabel[x.label] != now {
				atLabel[x.label] = now
				changed = true
			}
		}
	}
	return after, atLabel
}

// removeDead は、結果が使われない計算を消す。
func removeDead(code []*ins) []*ins {
	after, _ := live(code)
	for i, x := range code {
		switch x.op {
		case "mov", "movzx", "movsxd", "lea", "xor", "add", "sub", "and", "or", "imul", "neg", "shl", "shr", "sar", "cmp", "test", "bswap":
		default:
			if !strings.HasPrefix(x.op, "set") {
				continue
			}
		}
		if len(x.args) > 0 && isMem(x.args[0]) && x.op != "cmp" && x.op != "test" {
			continue // メモリに書く
		}
		if _, ok := regIndex[x.args[0]]; ok && reads(x.args[0]) == 0 {
			continue // rsp や rbp
		}
		if x.effect().defs&after[i] == 0 || x.op == "mov" && x.args[0] == x.args[1] && regIndex[x.args[0]][1] == 0 {
			code[i] = nil
		}
	}
	return drop(code)
}

// stackPairs は、push と pop で受け渡す値を、レジスタの間の移動に変える。
func stackPairs(code []*ins) []*ins {
	after, atLabel := live(code)
	// 次の組を調べるときのために、預けた値がある間は使用中にしておく。
	hold := func(from, to int, r regs) {
		for k := from; k < to; k++ {
			after[k] |= r
		}
	}
	for i, x := range code {
		if x == nil || x.op != "push" {
			continue
		}
		depth := 0
		var between []*ins
	scan:
		for j := i + 1; j < len(code); j++ {
			y := code[j]
			if y == nil {
				continue
			}
			switch {
			case y.label != "" || y.op == "call" || y.op == "syscall" || y.stops() || y.op == "leave":
				break scan
			case y.op == "push":
				depth++
			case y.op == "pop" && depth > 0:
				depth--
			case y.op == "pop":
				to := reads(y.args[0])
				ok := true
				for _, z := range between {
					e := z.effect()
					ok = ok && (e.uses|e.defs|e.fixed)&to == 0 && !(z.isJump() && atLabel[z.target()]&to != 0)
				}
				if ok {
					code[i] = &ins{op: "mov", args: []string{y.args[0], x.args[0]}}
					code[j] = nil
					hold(i, j, to)
					break scan
				}
				// 行き先が途中で使われているなら、その間ずっと空いている別のレジスタに預ける。
				busy := to | reads(x.args[0]) | after[i] | after[j]
				for k := i; k < j; k++ {
					if z := code[k]; z != nil {
						e := z.effect()
						busy |= e.uses | e.defs | e.fixed | after[k]
						if z.isJump() {
							busy |= atLabel[z.target()]
						}
					}
				}
				for _, r := range append([]string{"rcx", "rdx"}, argRegs...) {
					if free := set(r); busy&free == 0 {
						code[i] = &ins{op: "mov", args: []string{r, x.args[0]}}
						code[j] = &ins{op: "mov", args: []string{y.args[0], r}}
						hold(i, j, free)
						break
					}
				}
				break scan
			}
			for _, a := range y.args {
				if strings.Contains(a, "rsp") {
					break scan
				}
			}
			between = append(between, y)
		}
	}
	return drop(code)
}

// ---- 値の行き先を追う ----

func isSlot(arg string) bool { return strings.HasPrefix(arg, "qword ptr [rbp ") }

func isImm(arg string) bool {
	_, err := strconv.ParseInt(arg, 10, 64)
	return err == nil
}

func isImm32(arg string) bool {
	_, err := strconv.ParseInt(arg, 10, 32)
	return err == nil
}

// isLoad は、メモリの値をレジスタに読む命令か。どれも、レジスタの上の桁は 0 か符号で埋まる。
func isLoad(x *ins) bool {
	return len(x.args) == 2 && (x.op == "mov" || x.op == "movzx" || x.op == "movsxd") && isMem(x.args[1]) && !isMem(x.args[0])
}

// loadKey は、メモリの読み方 (命令、幅) と場所をまとめた名前。読む以外の命令は、8 バイトで読むとみなす。
func loadKey(x *ins, mem string) string {
	if !isLoad(x) {
		return "mov0" + bare(mem)
	}
	w := regIndex[x.args[0]][1]
	if x.op == "movzx" { // 読む幅は byte ptr か word ptr で決まる
		w = 0
	}
	return fmt.Sprint(x.op, w, bare(mem))
}

func bare(mem string) string { return strings.TrimPrefix(mem, "qword ptr ") }

// symbol は、グローバル変数やデータの場所ならその名前。レジスタで指す場所なら空。
// ランタイムには、グローバル変数の番地を得る方法がないので、この 2 つが重なることはない。
func symbol(mem string) string {
	_, rest, ok := strings.Cut(mem, "[rip + ")
	if !ok {
		return ""
	}
	return strings.FieldsFunc(rest, func(r rune) bool { return r == ' ' || r == ']' })[0]
}

// 関数の出入りのための命令の種類。
const (
	roleFrame   = 1 + iota // rbp とスタックの場所の準備と片付け
	roleSave               // 使うレジスタの元の値をしまう
	roleRestore            // 戻す
)

// frameless は、スタックに変数を置かずに済んだ関数から、rbp の準備を取り除く。
// 元の値をしまうレジスタも、最後まで使われたものだけにする。
func frameless(code []*ins) []*ins {
	var used regs
	frame := false
	for _, x := range code {
		if x.op == "" || x.role != 0 {
			continue
		}
		if x.op != "ret" && !(x.op == "jmp" && !strings.HasPrefix(x.args[0], ".L")) {
			used |= x.effect().defs
		}
		for _, a := range x.args {
			frame = frame || strings.Contains(a, "rbp")
		}
	}
	for i, x := range code {
		switch {
		case x.role == roleSave && used&reads(x.args[1]) == 0, x.role == roleRestore && used&reads(x.args[0]) == 0:
			code[i] = nil
		case frame:
		case x.role == roleFrame:
			code[i] = nil
		case x.role == roleSave:
			code[i] = &ins{op: "push", args: []string{x.args[1]}}
		}
	}
	if !frame { // 戻す順番は、しまった順の逆
		for i := 0; i < len(code); i++ {
			if code[i] == nil || code[i].role != roleRestore {
				continue
			}
			j := i
			var list []*ins
			for ; j < len(code) && (code[j] == nil || code[j].role == roleRestore); j++ {
				if code[j] != nil {
					list = append(list, &ins{op: "pop", args: []string{code[j].args[0]}})
				}
				code[j] = nil
			}
			for k, x := range list {
				code[i+len(list)-1-k] = x
			}
			i = j - 1
		}
	}
	return drop(code)
}

// forward は、写しではなく元の値を直接使うようにする。分かれ道の合流で、覚えた分を忘れる。
func forward(code []*ins) {
	var copies [16]string       // レジスタ -> 同じ値を持つ、より前からある場所か数
	stored := map[string]int{}  // スタックの場所 -> 同じ値を持つレジスタ
	loaded := map[string]int{}  // 読み方とメモリの場所 -> そこの値を持つレジスタ
	forget := func(list regs) { // 書き換わったレジスタに関わることを忘れる
		for r := range 16 {
			if list&(1<<r) == 0 {
				continue
			}
			copies[r] = ""
			for i, c := range copies {
				if c == names[r][0] {
					copies[i] = ""
				}
			}
			for slot, reg := range stored {
				if reg == r {
					delete(stored, slot)
				}
			}
			for key, reg := range loaded {
				if reg == r || inMem(key)&(1<<r) != 0 {
					delete(loaded, key)
				}
			}
		}
	}
	forgetSlot := func(slot string) {
		delete(stored, slot)
		for i, c := range copies {
			if c == slot {
				copies[i] = ""
			}
		}
	}
	for _, x := range code {
		if x.label != "" {
			copies, stored, loaded = [16]string{}, map[string]int{}, map[string]int{}
			continue
		}
		if x.op == "" {
			continue
		}
		for i, a := range x.args {
			source := i > 0 || x.op == "cmp" || x.op == "test" || x.op == "push" || x.op == "idiv" || x.op == "imul" && len(x.args) == 1
			if isMem(a) {
				if source && isSlot(a) {
					if r, ok := stored[a]; ok && x.op != "lea" {
						x.args[i] = names[r][0]
						continue
					}
				}
				x.args[i] = renameMem(a, func(r int) string {
					if c, ok := regIndex[copies[r]]; ok {
						return names[c[0]][0]
					}
					return names[r][0]
				})
				// 同じ場所を続けて読むなら、2 回目は読まずに、前の値を使う。
				if source && !isSlot(x.args[i]) && len(x.args) == 2 {
					if r, ok := loaded[loadKey(x, x.args[i])]; ok {
						if isLoad(x) {
							d := regIndex[x.args[0]]
							x.op, x.args = "mov", []string{names[d[0]][0], names[r][0]}
						} else if x.op != "lea" && x.op != "movdqu" {
							x.args[i] = names[r][0]
						}
					}
				}
				continue
			}
			r, ok := regIndex[a]
			if !ok || !source || copies[r[0]] == "" || a == "cl" && x.op[0] == 's' {
				continue
			}
			from := copies[r[0]]
			if c, ok := regIndex[from]; ok {
				x.args[i] = names[c[0]][r[1]]
				continue
			}
			other := ""
			if len(x.args) == 2 {
				other = x.args[1-i]
			}
			switch {
			case isSlot(from):
				if r[1] == 0 && !isMem(other) && (x.op == "mov" || x.op == "cmp" || x.op == "add" || x.op == "sub" || x.op == "and" || x.op == "or" || x.op == "xor" || x.op == "imul" && len(x.args) == 2) {
					x.args[i] = from
				}
			case i == 1 && x.op == "mov" && isMem(other): // 数をそのままメモリへ書く
				if isImm32(from) {
					v, _ := strconv.ParseInt(from, 10, 64)
					size := []string{"qword ptr ", "dword ptr ", "word ptr ", "byte ptr "}[r[1]]
					switch r[1] {
					case 2:
						v = int64(int16(v))
					case 3:
						v = int64(int8(v))
					}
					x.args[1] = fmt.Sprint(v)
					if !strings.Contains(other, "ptr") {
						x.args[0] = size + other
					}
				}
			case i == 1 && r[1] == 0 && (x.op == "mov" || isImm32(from) && (x.op == "cmp" || x.op == "add" || x.op == "sub" || x.op == "and" || x.op == "or" || x.op == "xor")):
				x.args[i] = from
			}
		}
		e := x.effect()
		forget(e.defs)
		// メモリに書いたら、同じ場所かもしれないものを忘れる。グローバル変数は名前で見分けられる。
		switch {
		case x.op == "call" || x.op == "syscall":
			clear(loaded)
		case len(x.args) > 0 && isMem(x.args[0]) && !strings.Contains(x.args[0], "rbp") && x.op != "cmp" && x.op != "test" && x.op != "push":
			name := symbol(x.args[0])
			for key := range loaded {
				if symbol(key) == name {
					delete(loaded, key)
				}
			}
			if s, ok := regIndex[x.args[len(x.args)-1]]; ok && x.op == "mov" && s[1] == 0 {
				loaded["mov0"+bare(x.args[0])] = s[0]
			}
		case isLoad(x) && !strings.Contains(x.args[1], "rbp"):
			if d := regIndex[x.args[0]]; inMem(x.args[1])&(1<<d[0]) == 0 {
				loaded[loadKey(x, x.args[1])] = d[0]
			}
		}
		if len(x.args) == 0 || x.op == "cmp" || x.op == "test" || x.op == "push" {
			continue
		}
		dst := x.args[0]
		if isMem(dst) {
			if strings.Contains(dst, "rbp") {
				slot := dst
				if !strings.HasPrefix(slot, "qword") {
					slot = "qword ptr " + slot
				}
				forgetSlot(slot)
				if src, ok := regIndex[x.args[len(x.args)-1]]; ok && x.op == "mov" && src[1] == 0 && isSlot(dst) {
					stored[slot] = src[0]
				}
			}
			continue
		}
		d, ok := regIndex[dst]
		if !ok || reads(dst) == 0 {
			continue
		}
		switch {
		case x.op == "xor" && x.args[0] == x.args[1]:
			copies[d[0]] = "0"
		case x.op == "mov" && d[1] <= 1 && isImm(x.args[1]) && (d[1] == 0 || x.args[1][0] != '-'):
			copies[d[0]] = x.args[1]
		case x.op == "mov" && d[1] == 0 && x.args[1] != dst:
			if src := x.args[1]; isSlot(src) {
				copies[d[0]] = src
				if _, ok := stored[src]; !ok {
					stored[src] = d[0]
				}
			} else if s, ok := regIndex[src]; ok && s[1] == 0 && reads(src) != 0 {
				copies[d[0]] = src
			}
		}
	}
}

// renameMem は、[ ] の中のレジスタの名前を変える。
func renameMem(arg string, name func(r int) string) string {
	i := strings.IndexByte(arg, '[')
	var out strings.Builder
	out.WriteString(arg[:i])
	word := i
	for j := i; j <= len(arg); j++ {
		if j < len(arg) && (arg[j] >= 'a' && arg[j] <= 'z' || arg[j] >= '0' && arg[j] <= '9' || arg[j] == '_' || arg[j] == '.') {
			continue
		}
		if r, ok := regIndex[arg[word:j]]; ok && r[1] == 0 {
			out.WriteString(name(r[0]))
		} else {
			out.WriteString(arg[word:j])
		}
		if j < len(arg) {
			out.WriteByte(arg[j])
		}
		word = j + 1
	}
	return out.String()
}

// backward は、「rax で計算してから移す」を「最初から移す先で計算する」に変える。
func backward(code []*ins) []*ins {
	after, atLabel := live(code)
	for j, x := range code {
		if x == nil || x.op != "mov" || isMem(x.args[0]) || isMem(x.args[1]) {
			continue
		}
		d, ok1 := regIndex[x.args[0]]
		s, ok2 := regIndex[x.args[1]]
		if !ok1 || !ok2 || d[1] != 0 || s[1] != 0 || d == s {
			continue
		}
		to, from := regs(1)<<d[0], regs(1)<<s[0]
		if (to|from)&untracked != 0 || after[j]&from != 0 {
			continue
		}
		start := -1
		for i := j - 1; i >= 0; i-- {
			y := code[i]
			if y == nil || isComment(y) {
				continue
			}
			e := y.effect()
			if y.label != "" || y.stops() || e.fixed&(to|from) != 0 || y.isJump() && atLabel[y.target()]&(to|from) != 0 {
				break
			}
			if e.defs&from != 0 && e.uses&from == 0 {
				if e.defs&to == 0 {
					start = i
				}
				break
			}
			if (e.uses|e.defs)&to != 0 {
				break
			}
		}
		if start < 0 {
			continue
		}
		rename := func(r int) string {
			if r == s[0] {
				r = d[0]
			}
			return names[r][0]
		}
		for i := start; i < j; i++ {
			y := code[i]
			if y == nil || y.op == "" {
				continue
			}
			for k, a := range y.args {
				if isMem(a) {
					y.args[k] = renameMem(a, rename)
				} else if r, ok := regIndex[a]; ok && r[0] == s[0] {
					y.args[k] = names[d[0]][r[1]]
				}
			}
		}
		code[j] = nil
		if x.comment != "" && code[start].comment == "" {
			code[start].comment = x.comment
		}
		// 動かしたので、必要なレジスタも変わった。
		for i := start; i < j; i++ {
			if after[i]&from != 0 {
				after[i] = after[i]&^from | to
			}
		}
	}
	code = drop(code)
	// mov rcx, r9 / imul rcx, rcx, 2 は 1 つにできる。
	for i := 1; i < len(code); i++ {
		x, y := code[i-1], code[i]
		if y.op == "imul" && len(y.args) == 3 && y.args[0] == y.args[1] && x.op == "mov" && x.args[0] == y.args[0] && !isImm(x.args[1]) {
			y.args[1] = x.args[1]
			code[i-1] = &ins{comment: "  #"}
		}
	}
	return code
}
