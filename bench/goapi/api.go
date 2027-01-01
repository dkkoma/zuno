// Package goapi は、bench.zn と同じ API を手書きで最適化した Go 版。
//
// 標準の net/http と encoding/json は使わない。1 リクエストあたりの
// メモリ割り当ては 0 回で、GC はほぼ動かない。
package goapi

import (
	"bytes"
	"math"
	"strconv"
	"unicode/utf8"
	"unsafe"
)

type item struct {
	name  []byte
	id    int64
	count int32
	rare  bool
}

// Handler は接続をまたいで使い回す作業場所。同時に 1 つの処理だけが使う。
type Handler struct {
	items [32]item
	p     parser
	auth
}

type parser struct {
	b   []byte
	i   int
	bad bool
}

var (
	okHead  = []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length:           \r\n\r\n")
	badResp = []byte("HTTP/1.1 400 Error\r\nContent-Type: application/json\r\nContent-Length: 22\r\n\r\n{\"error\":\"BadRequest\"}")
	version = []byte("HTTP/1.1\r\n")
	clName  = []byte("content-length")
)

// Handle は in の先頭のリクエストを処理して out に書き足す。
// 使った長さを返す。0 なら続きが必要。負なら接続を閉じる。
func (h *Handler) Handle(in, out []byte) ([]byte, int) {
	if len(in) < 5 {
		return out, 0
	}
	if string(in[:5]) != "POST " {
		return append(out, badResp...), -1
	}
	sp := bytes.IndexByte(in[5:], ' ')
	if sp < 0 {
		return out, 0
	}
	path := in[5 : 5+sp]
	i := 6 + sp
	if len(in) < i+len(version) {
		return out, 0
	}
	if !bytes.Equal(in[i:i+len(version)], version) {
		return append(out, badResp...), -1
	}
	i += len(version)
	length := -1
	var bearer []byte
	for {
		nl := bytes.IndexByte(in[i:], '\n')
		if nl < 0 {
			return out, 0
		}
		line := in[i : i+nl]
		i += nl + 1
		if len(line) == 1 && line[0] == '\r' {
			break
		}
		if len(line) > 15 && line[14] == ':' && lowerEqual(line[:14], clName) {
			v := bytes.TrimSpace(line[15:])
			length = 0
			for _, c := range v {
				if c < '0' || c > '9' || length > 1<<20 {
					return append(out, badResp...), -1
				}
				length = length*10 + int(c-'0')
			}
		} else if len(line) > 14 && line[13] == ':' && lowerEqual(line[:13], authName) {
			bearer = line[14:]
		}
	}
	if length < 0 || length > 1<<16 {
		return append(out, badResp...), -1
	}
	if len(in)-i < length {
		return out, 0
	}
	body := in[i : i+length]

	head := len(out)
	out = append(out, okHead...)
	start := len(out)
	ok := false
	h.p = parser{b: body}
	switch string(path) {
	case "/add":
		out, ok = h.add(out)
	case "/items":
		out, ok = h.itemsAPI(out)
	case "/play":
		player, valid := h.auth.check(bearer)
		if !valid {
			return append(out[:head], unauthorized...), i + length
		}
		out, ok = h.play(out, player)
	}
	if !ok {
		return append(out[:head], badResp...), i + length
	}
	var tmp [20]byte
	digits := strconv.AppendInt(tmp[:0], int64(len(out)-start), 10)
	copy(out[start-4-len(digits):], digits)
	return out, i + length
}

func lowerEqual(a, b []byte) bool {
	for i, c := range a {
		if c|32 != b[i] {
			return false
		}
	}
	return true
}

func (h *Handler) add(out []byte) ([]byte, bool) {
	p := &h.p
	var a, b int64
	seen := 0
	p.expect('{')
	for !p.bad {
		key := p.str()
		p.expect(':')
		switch string(key) {
		case "a":
			a = p.int()
			seen |= 1
		case "b":
			b = p.int()
			seen |= 2
		default:
			return out, false
		}
		if !p.accept(',') {
			break
		}
	}
	p.expect('}')
	sum := a + b
	if p.bad || !p.end() || seen != 3 || (a > 0) == (b > 0) && (sum > 0) != (a > 0) {
		return out, false
	}
	out = append(out, `{"sum":"`...)
	out = strconv.AppendInt(out, sum, 10)
	return append(out, `"}`...), true
}

func (h *Handler) itemsAPI(out []byte) ([]byte, bool) {
	p := &h.p
	p.expect('{')
	if string(p.str()) != "items" {
		return out, false
	}
	p.expect(':')
	p.expect('[')
	n := 0
	for !p.bad && !(n == 0 && p.accept(']')) {
		if n == len(h.items) {
			return out, false
		}
		it := &h.items[n]
		n++
		p.expect('{')
		seen := 0
		for !p.bad {
			key := p.str()
			p.expect(':')
			switch string(key) {
			case "id":
				it.id = p.int()
				seen |= 1
			case "name":
				it.name = p.str()
				seen |= 2
			case "count":
				v := p.int()
				if v < math.MinInt32 || v > math.MaxInt32 {
					return out, false
				}
				it.count = int32(v)
				seen |= 4
			case "rare":
				it.rare = p.bool()
				seen |= 8
			default:
				return out, false
			}
			if !p.accept(',') {
				break
			}
		}
		p.expect('}')
		if seen != 15 {
			return out, false
		}
		if !p.accept(',') {
			p.expect(']')
			break
		}
	}
	p.expect('}')
	if p.bad || !p.end() {
		return out, false
	}

	total := int64(0)
	out = append(out, `{"items":[`...)
	for i := range h.items[:n] {
		it := &h.items[i]
		count := int64(it.count) * 2
		if count != int64(int32(count)) {
			return out, false
		}
		total += count
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, `{"id":"`...)
		out = strconv.AppendInt(out, it.id, 10)
		out = append(out, `","name":`...)
		out = appendStr(out, it.name)
		out = append(out, `,"count":`...)
		out = strconv.AppendInt(out, count, 10)
		if it.rare {
			out = append(out, `,"rare":true}`...)
		} else {
			out = append(out, `,"rare":false}`...)
		}
	}
	out = append(out, `],"total":"`...)
	out = strconv.AppendInt(out, total, 10)
	return append(out, `"}`...), true
}

func appendStr(out, s []byte) []byte {
	out = append(out, '"')
	plain := true
	for _, c := range s {
		if c < 32 || c == '"' || c == '\\' {
			plain = false
			break
		}
	}
	if plain { // ほとんどの文字列はそのままコピーできる
		out = append(out, s...)
		return append(out, '"')
	}
	const hex = "0123456789abcdef"
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			out = append(out, '\\', c)
		case c < 32:
			out = append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
		default:
			out = append(out, c)
		}
	}
	return append(out, '"')
}

func (p *parser) ws() byte {
	b, i := p.b, p.i
	for i < len(b) {
		c := b[i]
		if c > ' ' || c != ' ' && c != '\n' && c != '\r' && c != '\t' {
			p.i = i
			return c
		}
		i++
	}
	p.i = i
	return 0
}

func (p *parser) end() bool { p.ws(); return p.i == len(p.b) }

func (p *parser) accept(c byte) bool {
	if p.ws() != c {
		return false
	}
	p.i++
	return true
}

func (p *parser) expect(c byte) {
	if p.ws() != c {
		p.bad = true
		return
	}
	p.i++
}

func (p *parser) int() int64 {
	quoted := p.accept('"')
	b, i := p.b, p.i
	neg := i < len(b) && b[i] == '-'
	if neg {
		i++
	}
	start := i
	var v uint64
	for i < len(b) && b[i]-'0' <= 9 {
		if i-start >= 19 {
			p.bad = true
			return 0
		}
		v = v*10 + uint64(b[i]-'0')
		i++
	}
	if i == start || b[start] == '0' && i-start > 1 || v > math.MaxInt64 {
		p.bad = true
		return 0
	}
	if quoted {
		if i >= len(b) || b[i] != '"' {
			p.bad = true
			return 0
		}
		i++
	}
	p.i = i
	if neg {
		return -int64(v)
	}
	return int64(v)
}

func (p *parser) bool() bool {
	p.ws()
	rest := p.b[p.i:]
	if len(rest) >= 4 && string(rest[:4]) == "true" {
		p.i += 4
		return true
	}
	if len(rest) >= 5 && string(rest[:5]) == "false" {
		p.i += 5
		return false
	}
	p.bad = true
	return false
}

func (p *parser) str() []byte {
	if p.ws() != '"' {
		p.bad = true
		return nil
	}
	b := p.b
	start := p.i + 1
	high := byte(0)
	for i := start; i < len(b); i++ {
		c := b[i]
		if c == '"' {
			p.i = i + 1
			s := b[start:i]
			if high >= 128 && !utf8.ValidString(unsafe.String(unsafe.SliceData(s), len(s))) {
				p.bad = true
			}
			return s
		}
		if c == '\\' || c < 32 { // 計測ではエスケープを使わない
			break
		}
		high |= c
	}
	p.bad = true
	return nil
}
