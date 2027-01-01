package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"
)

// まとめて計算する部品は、端数や桁数の境目で間違えやすい。境目を全て通し、Go の答えと比べる。

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// interesting は、桁数の境目と、いろいろな大きさの整数。
func interesting() []int64 {
	list := []int64{0, math.MaxInt64, math.MinInt64, math.MinInt64 + 1, math.MaxInt64 - 1}
	for p, i := int64(1), 0; i < 19; p, i = p*10, i+1 {
		for _, d := range []int64{-1, 0, 1} {
			list = append(list, p+d, -p+d, p*9+d, -(p*9)+d)
		}
	}
	for range 20000 {
		list = append(list, int64(mrand.Uint64())>>mrand.IntN(64))
	}
	return list
}

func TestNumbers(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	list := interesting()
	var values, texts, quoted, rows [][]byte
	for _, n := range list {
		s := strconv.FormatInt(n, 10)
		values = append(values, binary.LittleEndian.AppendUint64(nil, uint64(n)))
		texts = append(texts, []byte(s+","))
		quoted = append(quoted, []byte(`"`+s+`"]`))
		rows = append(rows, append([]byte{byte(len(s))}, s...))
	}
	for i, r := range tl.call(t, 'n', values...) {
		if want := fmt.Sprintf(`%d "%d"`, list[i], list[i]); string(r.data) != want {
			t.Fatalf("書く: %q ではなく %q", r.data, want)
		}
	}
	for _, in := range [][][]byte{texts, quoted} {
		for i, r := range tl.call(t, 'j', in...) {
			if !r.ok || int64(binary.LittleEndian.Uint64(r.data)) != list[i] || int(r.data[8]) != len(in[i])-1 {
				t.Fatalf("JSON を読む: %s → %v %x", in[i], r.ok, r.data)
			}
		}
	}
	for i, r := range tl.call(t, 'q', rows...) {
		if !r.ok || int64(binary.LittleEndian.Uint64(r.data)) != list[i] {
			t.Fatalf("MySQL から読む: %s → %v %x", rows[i][1:], r.ok, r.data)
		}
	}

	// 断るべきもの。数字の途中のどの位置に、どの文字が混ざっても気づくか。
	var bad [][]byte
	for _, s := range []string{"", "-", "a", "01", "-01", "00", "1e5", "1E5", "1.5", "1.", "12345678e1", "123456789.5", "9223372036854775808", "-9223372036854775809", "99999999999999999999", "123456789012345678901234", `"1`, `"1a"`, `"12345678a"`, `"`, `""`, "+1"} {
		bad = append(bad, []byte(s))
	}
	for i, r := range tl.call(t, 'j', bad...) {
		if r.ok {
			t.Errorf("%q が %x と読めてしまいました", bad[i], r.data)
		}
	}
	bad = nil
	for size := 1; size <= 19; size++ {
		for at := range size {
			for _, c := range []byte{'/', ':', ' ', 'a', 0, 0xb5, 0xff} {
				s := []byte(strings.Repeat("3", size))
				s[at] = c
				bad = append(bad, append([]byte{byte(size)}, s...))
			}
		}
	}
	for i, r := range tl.call(t, 'q', bad...) {
		if r.ok {
			t.Errorf("MySQL の %q が %x と読めてしまいました", bad[i][1:], r.data)
		}
	}
}

func TestBytes(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	var data [][]byte
	for n := range 100 {
		data = append(data, randomBytes(n), bytes.Repeat([]byte{byte(n * 5)}, n))
	}
	for i, r := range tl.call(t, 'X', data...) {
		if string(r.data) != hex.EncodeToString(data[i]) {
			t.Errorf("16 進 %d バイト: %q", len(data[i]), r.data)
		}
	}
	for i, r := range tl.call(t, 'k', data...) {
		if !r.ok || !bytes.Equal(r.data, data[i]) {
			t.Errorf("写す %d バイト: %v %x", len(data[i]), r.ok, r.data)
		}
	}

	// 比較: 1 文字だけ違うものを、全ての長さと位置で試す。
	var pairs [][]byte
	var want []string
	for n := range 40 {
		name := make([]byte, n)
		for i := range name {
			name[i] = "abcdefghijklmnopqrstuvwxyz-"[mrand.IntN(27)]
		}
		pairs, want = append(pairs, append(bytes.ToUpper(name), name...)), append(want, map[bool]string{true: "11", false: "01"}[bytes.Equal(bytes.ToUpper(name), name)])
		for at := range n {
			other := bytes.Clone(name)
			other[at] = '1'
			pairs, want = append(pairs, append(other, name...)), append(want, "00")
		}
		pairs, want = append(pairs, append(bytes.Clone(name), name...)), append(want, "11")
	}
	for i, r := range tl.call(t, 'e', pairs...) {
		if string(r.data) != want[i] {
			t.Errorf("比較 %q: %q ではなく %q", pairs[i], r.data, want[i])
		}
	}

	// base64: 正しいものと、使えない 192 種類の文字を 1 つ混ぜたもの。
	var good, bad [][]byte
	var plain [][]byte
	for range 300 {
		b := randomBytes(48)
		plain, good = append(plain, b), append(good, []byte(base64.RawURLEncoding.EncodeToString(b)))
	}
	for c := range 256 {
		if strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", byte(c)) < 0 {
			b := bytes.Clone(good[c])
			b[c%64] = byte(c)
			bad = append(bad, b)
		}
	}
	for i, r := range tl.call(t, 'b', good...) {
		if !r.ok || !bytes.Equal(r.data, plain[i]) {
			t.Errorf("base64 %s: %v %x", good[i], r.ok, r.data)
		}
	}
	for i, r := range tl.call(t, 'b', bad...) {
		if r.ok {
			t.Errorf("使えない文字の入った %q が通りました", bad[i])
		}
	}
}

// MySQL の 2 回目からのログインは、この短い形で済む。計算を間違えても、MySQL は
// 手間のかかる正式な手順に切り替えてくれるので、つながるかどうかだけでは誤りに気づけない。
func TestMySQLScramble(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	var inputs [][]byte
	for n := range 80 {
		inputs = append(inputs, randomBytes(20+n))
	}
	for i, r := range tl.call(t, 'p', inputs...) {
		nonce, password := inputs[i][:20], inputs[i][20:]
		var want []byte
		if len(password) > 0 {
			once := sha256.Sum256(password)
			twice := sha256.Sum256(once[:])
			mix := sha256.Sum256(append(twice[:], nonce...))
			for k := range mix {
				want = append(want, once[k]^mix[k])
			}
		}
		if !r.ok || !bytes.Equal(r.data, want) {
			t.Errorf("パスワード %d バイト: %x ではなく %x", len(password), r.data, want)
		}
	}
}

// 最適化は、同じ場所を続けて読む命令を省く。間に書き込みがあれば、省いてはいけない。
func TestReloadAfterStore(t *testing.T) {
	t.Parallel()
	needDocker(t)
	if r := startTool(t).call(t, 'a', nil)[0]; !r.ok || string(r.data) != "1" {
		t.Errorf("書いた後に、古い値を使っています: %q", r.data)
	}
}

// OS が用意した時計の関数 (vDSO) を見つけて使えるか。Rosetta にはこの関数がないので、QEMU でも動かす。
// ない場合は、普通に OS を呼んで、同じ答えになる。
func TestClockFunction(t *testing.T) {
	t.Parallel()
	needDocker(t)
	for _, prefix := range [][]string{nil, {"qemu-x86_64"}} {
		tl := startTool(t, prefix...)
		r := tl.call(t, 'V', nil)[0]
		if !r.ok || len(r.data) != 40 {
			t.Fatalf("%v: %q", prefix, r.data)
		}
		var v [5]int64 // 見つかったか, ない名前, 世界の時刻, 経過時間, システムコールで聞いた経過時間
		for i := range v {
			v[i] = int64(binary.LittleEndian.Uint64(r.data[i*8:]))
		}
		if prefix != nil && v[0] == 0 {
			t.Error("QEMU で関数が見つかりません")
		}
		if d := time.Now().Unix() - v[2]; v[1] != 0 || d < -2 || d > 2 || v[4]-v[3] < 0 || v[4]-v[3] > 1 {
			t.Errorf("%v: %v", prefix, v)
		}
	}
}
