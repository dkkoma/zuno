package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// docs/constraints.md の末尾にある全エラーの一覧が、ソースと合っているかを確かめる。
// 制約を足したら、ここで失敗するので、一覧と一緒に、上の比較の表も見直す。
func TestConstraintsDoc(t *testing.T) {
	t.Parallel()
	const path, begin, end = "../../docs/constraints.md", "<!-- ここから自動 -->\n", "<!-- ここまで自動 -->\n"
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	head, rest, ok := strings.Cut(string(doc), begin)
	old, tail, ok2 := strings.Cut(rest, end)
	if !ok || !ok2 {
		t.Fatal("自動で作る部分の印がありません")
	}
	made := errorList(t)
	if old == made {
		return
	}
	if os.Getenv("UPDATE") != "" {
		if err := os.WriteFile(path, []byte(head+begin+made+end+tail), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	lines := map[string]int{}
	for _, l := range strings.Split(made, "\n") {
		lines[l]++
	}
	for _, l := range strings.Split(old, "\n") {
		lines[l]--
	}
	for l, n := range lines {
		if n != 0 {
			t.Errorf("%s: %s", map[bool]string{true: "一覧にない", false: "もうない"}[n > 0], l)
		}
	}
	t.Error("docs/constraints.md の比較の表を見直し、UPDATE=1 を付けてこのテストを動かしてください")
}

func errorList(t *testing.T) string {
	groups := []struct{ title, pattern string }{
		{"コンパイル: 書き方", "../../internal/syntax/*.go"},
		{"コンパイル: 意味、データベースの順番、繰り返し", "../../internal/check/*.go"},
		{"コンパイル: api、設定、マスターデータ", "../../internal/server/*.go"},
		{"コンパイル: スタックの大きさ", "../../internal/codegen/*.go"},
	}
	compile := make([]map[string]bool, len(groups))
	runtime := map[string]bool{}
	quoted := regexp.MustCompile(`panic\("((?:[^"\\]|\\.)*)"\)`)
	for i, group := range groups {
		compile[i] = map[string]bool{}
		files, _ := filepath.Glob(group.pattern)
		for _, name := range files {
			file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			consts := map[string]string{}
			ast.Inspect(file, func(n ast.Node) bool {
				if v, ok := n.(*ast.ValueSpec); ok {
					for k, name := range v.Names {
						if k < len(v.Values) {
							consts[name.Name] = literals(v.Values[k])
						}
					}
				}
				return true
			})
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				name := ""
				switch f := call.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
				}
				text := literals(call.Args[1])
				if id, ok := call.Args[1].(*ast.Ident); ok {
					text = consts[id.Name]
				}
				switch {
				case name == "Errorf" && text != "":
					compile[i][text] = true
				case name == "trap" && text != "":
					runtime[text] = true
				}
				if name == "p" { // 生成するコードの中の panic
					for _, m := range quoted.FindAllStringSubmatch(literals(call.Args[0]), -1) {
						runtime[m[1]] = true
					}
				}
				return true
			})
		}
	}
	files, _ := filepath.Glob("../../internal/runtime/*.zn")
	for _, name := range files {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range quoted.FindAllStringSubmatch(string(src), -1) {
			runtime[m[1]] = true
		}
	}
	var out strings.Builder
	write := func(title string, set map[string]bool) {
		var list []string
		for text := range set {
			list = append(list, text)
		}
		sort.Strings(list)
		fmt.Fprintf(&out, "\n### %s (%d)\n\n", title, len(list))
		for _, text := range list {
			fmt.Fprintf(&out, "- %s\n", strings.NewReplacer("\n", " ", "<", "\\<", "*", "\\*", "_", "\\_", "`", "\\`").Replace(text))
		}
	}
	for i, group := range groups {
		write(group.title, compile[i])
	}
	write("実行時", runtime)
	out.WriteString("\n")
	return out.String()
}

// literals は、式の中の文字列をつなげて返す。
func literals(x ast.Expr) string {
	text := ""
	ast.Inspect(x, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && len(call.Args) > 0 { // Sprintf なら、形だけ
			text += literals(call.Args[0])
			return false
		}
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			s, _ := strconv.Unquote(lit.Value)
			text += s
		}
		return true
	})
	return text
}
