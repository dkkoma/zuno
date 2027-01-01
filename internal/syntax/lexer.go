// Package syntax は、ソースコードを構文木に変換する。
package syntax

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Pos はソースコード上の位置。行も桁も 1 から数える。
type Pos struct {
	File      string
	Line, Col int
}

// Error は、位置の付いたコンパイルエラー。
type Error struct {
	Pos Pos
	Msg string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s:%d:%d: %s", e.Pos.File, e.Pos.Line, e.Pos.Col, e.Msg)
}

// Errorf は Error を作る。
func Errorf(pos Pos, format string, args ...any) error {
	return &Error{Pos: pos, Msg: fmt.Sprintf(format, args...)}
}

type tokenKind string

const (
	tokEOF    tokenKind = "ファイルの終わり"
	tokIdent  tokenKind = "名前"
	tokString tokenKind = "文字列"
	tokInt    tokenKind = "整数"
)

// キーワードと記号は、つづりをそのまま種類として使う。
var keywords = map[string]bool{
	"fn": true, "let": true, "mut": true, "if": true, "else": true, "while": true, "for": true,
	"true": true, "false": true, "return": true, "break": true, "continue": true,
	"struct": true, "const": true, "global": true, "api": true, "fail": true, "require": true,
}

// units は、時間の単位と秒数。
var units = map[rune]int64{'s': 1, 'm': 60, 'h': 3600, 'd': 86400}

// 長い記号を先に調べる。そうしないと <= が < と = に分かれてしまう。
var symbols = []string{
	"==", "!=", "<=", ">=", "&&", "||", "->", "..", "<<", ">>",
	"(", ")", "{", "}", "[", "]", ",", ":", ";", ".", "=", "<", ">",
	"+", "-", "*", "/", "%", "!", "&", "|", "^", "?",
}

// token は、意味を持つ最小の単位。
type token struct {
	kind      tokenKind
	pos       Pos
	text      string // 名前、整数の数字、または文字列の中身
	afterLine bool   // 直前のトークンとの間に改行があるか (文の区切りに使う)
}

const eof rune = -1

type lexer struct {
	src string
	off int
	pos Pos
}

// lex はソースコードをトークンの列に分解する。
func lex(file, src string) ([]token, error) {
	if !utf8.ValidString(src) {
		return nil, Errorf(Pos{file, 1, 1}, "ソースファイルが UTF-8 ではありません")
	}
	lx := &lexer{src: src, pos: Pos{file, 1, 1}}
	var toks []token
	prevLine := 0
	for {
		tok, err := lx.next()
		if err != nil {
			return nil, err
		}
		tok.afterLine = tok.pos.Line > prevLine
		prevLine = tok.pos.Line
		toks = append(toks, tok)
		if tok.kind == tokEOF {
			return toks, nil
		}
	}
}

// peek は次の 1 文字を、読み進めずに返す。
func (lx *lexer) peek() rune {
	if lx.off >= len(lx.src) {
		return eof
	}
	r, _ := utf8.DecodeRuneInString(lx.src[lx.off:])
	return r
}

// advance は 1 文字読み進める。
func (lx *lexer) advance() rune {
	r := lx.peek()
	if r == eof {
		return eof
	}
	lx.off += utf8.RuneLen(r)
	if r == '\n' {
		lx.pos.Line++
		lx.pos.Col = 1
	} else {
		lx.pos.Col++
	}
	return r
}

func (lx *lexer) next() (token, error) {
	lx.skipSpace()
	pos := lx.pos
	r := lx.peek()

	if r == eof {
		return token{kind: tokEOF, pos: pos}, nil
	}
	for _, sym := range symbols {
		if strings.HasPrefix(lx.src[lx.off:], sym) {
			for range sym {
				lx.advance()
			}
			return token{kind: tokenKind(sym), pos: pos}, nil
		}
	}
	if r == '"' {
		return lx.str()
	}
	if r == '\'' {
		return lx.char()
	}
	if isIdentStart(r) {
		start := lx.off
		for isIdentStart(lx.peek()) || isDigit(lx.peek()) {
			lx.advance()
		}
		text := lx.src[start:lx.off]
		if keywords[text] {
			return token{kind: tokenKind(text), pos: pos}, nil
		}
		return token{kind: tokIdent, pos: pos, text: text}, nil
	}
	if isDigit(r) {
		start := lx.off
		if strings.HasPrefix(lx.src[start:], "0x") {
			lx.advance()
			lx.advance()
			for isDigit(lx.peek()) || 'a' <= lx.peek() && lx.peek() <= 'f' {
				lx.advance()
			}
		}
		for isDigit(lx.peek()) {
			lx.advance()
		}
		text := lx.src[start:lx.off]
		if unit := units[lx.peek()]; unit > 0 && !strings.HasPrefix(text, "0x") {
			// 7d や 30m は、秒数を表す整数。
			unitPos := lx.pos
			lx.advance()
			n, err := strconv.ParseInt(text, 10, 64)
			if isIdentStart(lx.peek()) || isDigit(lx.peek()) {
				return token{}, Errorf(unitPos, "数字の直後に文字は書けません")
			}
			if err != nil || n > math.MaxInt64/unit {
				return token{}, Errorf(pos, "時間が長すぎます")
			}
			return token{kind: tokInt, pos: pos, text: fmt.Sprint(n * unit)}, nil
		}
		if isIdentStart(lx.peek()) {
			return token{}, Errorf(lx.pos, "数字の直後に文字は書けません")
		}
		return token{kind: tokInt, pos: pos, text: text}, nil
	}
	return token{}, Errorf(pos, "使えない文字です: %q", r)
}

// skipSpace は空白と // コメントを読み飛ばす。
func (lx *lexer) skipSpace() {
	for {
		switch r := lx.peek(); {
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			lx.advance()
		case r == '/' && lx.off+1 < len(lx.src) && lx.src[lx.off+1] == '/':
			for lx.peek() != '\n' && lx.peek() != eof {
				lx.advance()
			}
		default:
			return
		}
	}
}

func (lx *lexer) str() (token, error) {
	start := lx.pos
	lx.advance() // 開始の "
	var buf []rune
	for {
		pos := lx.pos
		switch r := lx.advance(); r {
		case '"':
			return token{kind: tokString, pos: start, text: string(buf)}, nil
		case eof, '\n':
			return token{}, Errorf(start, "文字列が閉じられていません")
		case '\\':
			e, ok := escapes[lx.advance()]
			if !ok {
				return token{}, Errorf(pos, `使えるエスケープは \n \r \t \" \' \\ だけです`)
			}
			buf = append(buf, e)
		default:
			buf = append(buf, r)
		}
	}
}

var escapes = map[rune]rune{'n': '\n', 'r': '\r', 't': '\t', '"': '"', '\'': '\'', '\\': '\\'}

// char は 'a' を読む。値は文字コードの整数になる。
func (lx *lexer) char() (token, error) {
	pos := lx.pos
	lx.advance()
	r := lx.advance()
	if r == '\\' {
		r = escapes[lx.advance()]
	}
	if r <= 0 || r > 127 || lx.advance() != '\'' {
		return token{}, Errorf(pos, "' ' の中には ASCII 文字を 1 つだけ書けます")
	}
	return token{kind: tokInt, pos: pos, text: fmt.Sprint(r)}, nil
}

func isIdentStart(r rune) bool {
	return r == '_' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z'
}

func isDigit(r rune) bool { return '0' <= r && r <= '9' }
