package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"zuno/internal/check"
	"zuno/internal/codegen"
	"zuno/internal/runtime"
	"zuno/internal/syntax"
	"zuno/internal/toolchain"
)

// tool は、ランタイムの関数を直接呼ぶための小さなプログラム。
// 標準入力から [命令 1][長さ 4][データ] を受け取り、標準出力に [失敗したか 1][長さ 4][結果] を返す。
type tool struct {
	in  io.WriteCloser
	out *bufio.Reader
}

const toolSource = `
global rt_t_in: i64
global rt_t_len: i64
global rt_t_out: i64
global rt_t_out_len: i64

fn rt_t_read(p: i64, size: i64) -> bool {
  let mut done = 0
  while done < size {
    let n = syscall(RT_SYS_READ, 0, p + done, size - done, 0, 0, 0)
    if n <= 0 { return false }
    done = done + n
  }
  return true
}
fn main() {
  rt_scratch = alloc(256)
  rt_z_init()
  rt_crypto_init()
  rt_arena_base = rt_arena
  rt_t_in = rt_mmap(1048576)
  rt_t_out = rt_mmap(1048576)
  while rt_t_read(rt_scratch, 5) {
    let op = load8(rt_scratch)
    rt_t_len = load32(rt_scratch + 1)
    if !rt_t_read(rt_t_in, rt_t_len) { return }
    rt_arena = rt_arena_base
    let mut failed = 0
    if try_call(op) {
      failed = 1
      rt_t_out_len = rt_fail_name.len
      copy(rt_t_out, str_ptr(rt_fail_name), rt_fail_name.len)
    }
    store8(rt_scratch, failed)
    store32(rt_scratch + 1, rt_t_out_len)
    rt_write(1, make_str(rt_scratch, 5))
    rt_write(1, make_str(rt_t_out, rt_t_out_len))
  }
}
// p と q は同じ場所。書いた後の読み取りが、前に読んだ値の使い回しにならないことを確かめる。
fn rt_t_alias(p: i64, q: i64) -> i64 {
  let a = load64(p)
  store64(q, a + 1)
  let b = load64(p)
  store8(q + 1, 1)
  let c = load64(p)
  store32(q + 4, 1)
  let d = load64(p)
  rt_t_len = d
  let e = rt_t_len
  rt_t_bump(1)
  let f = rt_t_len
  copy(q, q + 8, 8)
  let g = load64(p)
  let h = load8(p)
  store8(q, h + 1)
  let i = load8(p)
  if a == 5 && b == 6 && c == 262 && d == 4294967558 && e == d && f == d + 1 && g == 9 && h == 9 && i == 10 { return 1 }
  return 0
}
fn rt_t_call(p: i64) -> i64 { // 呼んだ先で変わった値を読み直すか
  let d = load64(p)
  rt_t_len = d
  rt_t_bump(2)
  return rt_t_len - d - 1
}
fn rt_t_bump(n: i64) { // 自分を呼ぶ関数なので、埋め込まれても 1 段だけ
  if n == 0 { return }
  rt_t_bump(n - 1)
  rt_t_len = rt_t_len + 1
}
fn rt_route(path: str) -> i64 { return -1 }
fn rt_uses_token() -> bool { return false }
fn rt_uses_db() -> bool { return false }
fn rt_uses_master() -> bool { return false }
fn rt_master_parse(p: i64) { }
fn rt_master_index(p: i64) { }
fn rt_min_version() -> i64 { return 0 }
fn rt_keep_seconds() -> i64 { return 0 }
fn rt_zone_count() -> i64 { return 0 }
fn rt_zone_text(i: i64) -> str { return "" }
fn rt_route_db(route: i64) -> bool { return false }
fn rt_save_row(table: i64, p: i64) { }
fn rt_call(op: i64) {
  if op == 'V' {
    rt_clock_init()
    store64(rt_t_out, rt_clock_function)
    store64(rt_t_out + 8, 0)
    let mut p = rt_start_sp + 8 * (load64(rt_start_sp) + 2)
    while load64(p) != 0 { p = p + 8 }
    p = p + 8
    while load64(p) != 0 {
      if load64(p) == 33 { store64(rt_t_out + 8, rt_vdso_find(load64(p + 8), "__vdso_nothing_here")) }
      p = p + 16
    }
    rt_ask_clock(0)
    store64(rt_t_out + 16, load64(rt_scratch))
    rt_ask_clock(1)
    store64(rt_t_out + 24, load64(rt_scratch))
    syscall(RT_SYS_CLOCK_GETTIME, 1, rt_scratch, 0, 0, 0, 0)
    store64(rt_t_out + 32, load64(rt_scratch))
    rt_t_out_len = 40
  }
  if op == 'd' {
    store64(rt_t_out + RT_MAX_BODY + 16, 0x1234567812345678)
    rt_t_out_len = rt_unzstd(rt_t_in, rt_t_len, rt_t_out, RT_MAX_BODY)
    if load64(rt_t_out + RT_MAX_BODY + 16) != 0x1234567812345678 { panic("範囲の外に書きました") }
  }
  if op == 'H' { rt_sha_fast = false } // 専用の命令がない CPU のふりをする
  if op == 's' {
    store8(rt_t_out, '0')
    if rt_sha_fast { store8(rt_t_out, '1') }
    rt_t_out_len = 1
  }
  if op == 'x' {
    rt_put_hex64(rt_t_out, load64(rt_t_in))
    rt_t_out_len = 16
  }
  if op == 'r' { // [平文の長さ 4][平文][PEM]
    let n = load32(rt_t_in)
    rt_t_out_len = rt_rsa_encrypt(rt_t_in + 4 + n, rt_t_len - 4 - n, rt_t_in + 4, n, rt_t_out)
  }
  if op == 'p' { // [乱数 20][パスワード]
    rt_mysql_password = make_str(rt_t_in + 20, rt_t_len - 20)
    rt_out = rt_t_out
    rt_db_put_scramble(rt_t_in, false)
    rt_t_out_len = rt_out - rt_t_out
  }
  if op == 'X' {
    store8(rt_t_out + rt_t_len * 2, 1)
    hex(rt_t_out, rt_t_in, rt_t_len)
    if load8(rt_t_out + rt_t_len * 2) != 1 { panic("範囲の外に書きました") }
    rt_t_out_len = rt_t_len * 2
  }
  if op == 'b' {
    if unbase64(rt_t_out, rt_t_in) { throw("BadBase64") }
    rt_t_out_len = 48
  }
  if op == 'n' { // 8 バイトの整数を、JSON の 2 つの形で書く
    rt_out = rt_t_out
    rt_out_end = rt_t_out + 1000
    rt_put_i32(load64(rt_t_in))
    rt_put(" ")
    rt_put_i64(load64(rt_t_in))
    rt_t_out_len = rt_out - rt_t_out
  }
  if op == 'j' { // [値][読み終えた位置]
    store8(rt_t_in + rt_t_len, 0)
    rt_js = rt_t_in
    store64(rt_t_out, rt_json_i64())
    store64(rt_t_out + 8, rt_js - rt_t_in)
    rt_t_out_len = 16
  }
  if op == 'q' { // MySQL から届く形の整数: [長さ 1][数字]
    rt_row = rt_t_in
    store64(rt_t_out, rt_db_i64())
    rt_t_out_len = 8
  }
  if op == 'e' { // 前半と後半が同じか。[そのまま][大文字と小文字を区別しない]
    let n = rt_t_len / 2
    let a = make_str(rt_t_in, n)
    let b = make_str(rt_t_in + n, n)
    store8(rt_t_out, '0')
    if a == b { store8(rt_t_out, '1') }
    store8(rt_t_out + 1, '0')
    if rt_header_is(rt_t_in, n, b) { store8(rt_t_out + 1, '1') }
    rt_t_out_len = 2
  }
  if op == 'a' {
    store64(rt_t_out, 5)
    store64(rt_t_out + 8, 9)
    store8(rt_t_out, 5)
    let ok = rt_t_alias(rt_t_out, rt_t_out)
    store8(rt_t_out, '0' + ok * rt_t_call(rt_t_out))
    rt_t_out_len = 1
  }
  if op == 'k' { // 前後に印を置いて写し、印が残っているかも調べる
    store8(rt_t_out + 7, 1)
    store8(rt_t_out + 8 + rt_t_len, 2)
    copy(rt_t_out + 8, rt_t_in, rt_t_len)
    if load8(rt_t_out + 7) != 1 || load8(rt_t_out + 8 + rt_t_len) != 2 { panic("範囲の外に書きました") }
    copy(rt_t_out, rt_t_out + 8, rt_t_len) // 前へずらすときは、重なってもよい
    rt_t_out_len = rt_t_len
  }
  if op == '1' {
    rt_sha1(rt_t_in, rt_t_len, rt_t_out)
    rt_t_out_len = 20
  }
  if op == 'h' || op == 'H' {
    let hash = sha256(make_str(rt_t_in, rt_t_len))
    rt_t_out_len = hash.len
    copy(rt_t_out, str_ptr(hash), hash.len)
  }
  if op == 'c' {
    rt_t_out_len = rt_zstd(rt_t_in, rt_t_len)
    copy(rt_t_out, rt_zc_out, rt_t_out_len)
  }
}
`

// toolBinary は、tool の実行ファイルを 1 度だけ作る。
var toolBinary = sync.OnceValues(func() ([]byte, error) {
	file := &syntax.File{APIs: []*syntax.API{{}}} // 中断の処理を入れるため
	for _, src := range []string{toolSource, runtime.Core, runtime.JSON, runtime.Log, runtime.Crypto, runtime.Zstd, runtime.Time, runtime.Master, runtime.RSA, runtime.MySQL, runtime.Worker, runtime.Server} {
		lib, err := syntax.Parse("runtime", src, true)
		if err != nil {
			return nil, err
		}
		file.Add(lib)
	}
	if _, err := check.File(file); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "zuno-tool-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	bin := filepath.Join(dir, "app")
	asm, err := codegen.LinuxAMD64(file)
	if err != nil {
		return nil, err
	}
	if err := toolchain.Link(asm, bin); err != nil {
		return nil, err
	}
	return os.ReadFile(bin)
})

// startTool は tool を動かす。prefix は、QEMU を通すときなどに、前に付けるコマンド。
func startTool(t *testing.T, prefix ...string) *tool {
	t.Helper()
	bin, err := toolBinary()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"run", "--rm", "-i", "--network=none", "-v", dir + ":/w:ro", "zuno-tools:1"}
	cmd := exec.Command("docker", append(append(args, prefix...), "/w/app")...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("途中で落ちました: %v", err)
		}
	})
	return &tool{in, bufio.NewReader(out)}
}

type result struct {
	data []byte
	ok   bool
}

// call は、inputs の全部に命令 op を実行する。1 件ずつ往復を待つと遅いので、
// 書き込みと読み取りを並行して進める。
func (tl *tool) call(t *testing.T, op byte, inputs ...[]byte) []result {
	t.Helper()
	go func() {
		for _, data := range inputs {
			msg := binary.LittleEndian.AppendUint32([]byte{op}, uint32(len(data)))
			if _, err := tl.in.Write(append(msg, data...)); err != nil {
				return // 読む側がエラーを報告する
			}
		}
	}()
	var results []result
	for range inputs {
		head := make([]byte, 5)
		if _, err := io.ReadFull(tl.out, head); err != nil {
			t.Fatalf("%d 件目で落ちました: %v", len(results), err)
		}
		data := make([]byte, binary.LittleEndian.Uint32(head[1:]))
		if _, err := io.ReadFull(tl.out, data); err != nil {
			t.Fatal(err)
		}
		results = append(results, result{data, head[0] == 0})
	}
	return results
}

// samples は、性質の違うデータを作る。大きさは size 以下。
func samples(rng *rand.Rand, size int) [][]byte {
	var list [][]byte
	random := func(n, kinds int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.IntN(kinds))
		}
		return b
	}
	for _, n := range []int{0, 1, 2, 3, 5, 6, 7, 8, 11, 12, 13, 47, 48, 49, 100, 255, 256, 257, 1000, 1023, 1024, 1025, 5000, 16383, 16384, 65535, 65536, 131071, 131072, 131073, 200000, 262144} {
		if n > size {
			break
		}
		skewed := make([]byte, n) // 少ない文字ほど急に減る。ハフマン符号の長さの上限に当たる
		for i := range skewed {
			skewed[i] = byte(min(rng.ExpFloat64()*2, 255))
		}
		fib := make([]byte, 0, n)
		for a, b, c := 1, 1, byte(0); len(fib) < n; a, b, c = b, a+b, c+1 {
			fib = append(fib, bytes.Repeat([]byte{c}, min(a, n-len(fib)))...)
		}
		rng.Shuffle(len(fib), func(i, j int) { fib[i], fib[j] = fib[j], fib[i] })
		list = append(list, bytes.Repeat([]byte("x"), n), random(n, 256), random(n, 2), random(n, 20), random(n, 200), skewed, fib,
			gameJSON(rng, n), []byte(strings.Repeat("こんにちは、世界。", n/27+1))[:n])
		// 遠くの写しと、長い写し
		far := random(n, 256)
		for i := 0; i+300 < n; i += 500 {
			k := rng.IntN(300)
			copy(far[i+k:], far[rng.IntN(i+1):][:rng.IntN(200)])
		}
		list = append(list, far)
	}
	return list
}

func gameJSON(rng *rand.Rand, size int) []byte {
	names := []string{"伝説の剣", "銀の盾", "薬草", "Potion", "ドラゴンの鱗"}
	b := []byte(`{"items":[`)
	for len(b) < size {
		b = fmt.Appendf(b, `{"id":"%d","name":"%s","count":%d,"rare":%v,"level":%d},`,
			rng.Int64(), names[rng.IntN(len(names))], rng.IntN(1000), rng.IntN(10) == 0, rng.IntN(100))
	}
	return b[:size]
}

// zstdCommand は、コンテナの中で本家の zstd を使うスクリプトを、ファイルごとに実行する。
// files は 00000 からの番号の名前で置き、できたファイルを全部返す。
// 共有フォルダは小さなファイルが多いと遅いので、tar にまとめて標準入出力でやり取りする。
func zstdCommand(t *testing.T, files [][]byte, script string) map[string][]byte {
	t.Helper()
	var in, errOut bytes.Buffer
	w := tar.NewWriter(&in)
	for i, data := range files {
		if err := w.WriteHeader(&tar.Header{Name: fmt.Sprintf("%05d", i), Mode: 0o644, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		w.Write(data)
	}
	w.Close()
	const run = `mkdir /tmp/w && cd /tmp/w && tar xf - && printf %s "$1" >/tmp/s && ls | xargs -P 8 -n 20 sh -c 'for f; do . /tmp/s; done' - && tar cf - .`
	cmd := exec.Command("docker", "run", "--rm", "-i", "--network=none", "--tmpfs", "/tmp", "zuno-tools:1", "sh", "-c", run, "-", script)
	cmd.Stdin, cmd.Stderr = &in, &errOut
	out, err := cmd.Output()
	if err != nil || errOut.Len() > 0 {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	results := map[string][]byte{}
	for r := tar.NewReader(bytes.NewReader(out)); ; {
		head, err := r.Next()
		if err == io.EOF {
			return results
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		results[strings.TrimPrefix(head.Name, "./")] = data
	}
}

func TestZstdCompress(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	data := samples(rand.New(rand.NewPCG(3, 4)), 262144)
	for i := range data {
		if len(data[i]) == 0 {
			data[i] = []byte("{}")
		}
	}
	var packed [][]byte
	for i, r := range tl.call(t, 'c', data...) {
		if !r.ok || len(r.data) > len(data[i])+20 {
			t.Errorf("%d 番目: %d バイトが %d バイトになりました %v", i, len(data[i]), len(r.data), r.ok)
		}
		packed = append(packed, r.data)
	}
	for i, r := range tl.call(t, 'd', packed...) { // 自分でも読めること
		if len(data[i]) <= 65536 && (!r.ok || !bytes.Equal(r.data, data[i])) {
			t.Errorf("%d 番目 (%d バイト): 自分で展開できません %.50q", i, len(data[i]), r.data)
		}
	}
	results := zstdCommand(t, packed, `zstd -dqc <$f >$f.out || echo "$f が壊れています" >&2`)
	for i, want := range data {
		if got, ok := results[fmt.Sprintf("%05d.out", i)]; !ok || !bytes.Equal(got, want) {
			t.Errorf("%d 番目 (%d バイト -> %d): 本家の zstd で元に戻りません", i, len(want), len(packed[i]))
		}
	}
}

var zstdLevels = []string{"-1", "-3", "-9", "-19 --zstd=wlog=17", "--ultra -22 --zstd=wlog=17,hlog=17,clog=18", "--fast=5", "-3 --no-check", "-1 -B1KB"}

// packedSamples は、data を本家の zstd で、いろいろな設定で圧縮する。
// 標準入力から渡すと、展開後の長さが書かれない形になる。
func packedSamples(t *testing.T, data [][]byte) map[string][]byte {
	t.Helper()
	script := ""
	for i, level := range zstdLevels {
		script += fmt.Sprintf("zstd -q %s <$f >$f.%d\nzstd -q %s $f -o $f.%d\n", level, i, level, i+len(zstdLevels))
	}
	return zstdCommand(t, data, script)
}

func TestZstdDecompress(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	rng := rand.New(rand.NewPCG(5, 6))
	data := samples(rng, 65536)
	data = append(data, gameJSON(rng, 65537)) // 1 バイトだけ大きすぎるもの
	files := packedSamples(t, data)
	var packed [][]byte
	for i := range data {
		for level := range len(zstdLevels) * 2 {
			b, found := files[fmt.Sprintf("%05d.%d", i, level)]
			if !found {
				t.Fatalf("%05d.%d がありません", i, level)
			}
			packed = append(packed, b)
		}
	}
	for k, r := range tl.call(t, 'd', packed...) {
		i, level := k/(len(zstdLevels)*2), k%(len(zstdLevels)*2)
		if want := data[i]; len(want) > 65536 {
			if r.ok || string(r.data) != "BodyTooLarge" {
				t.Errorf("%d バイトを断りません: %v %.50q", len(want), r.ok, r.data)
			}
		} else if !r.ok || !bytes.Equal(r.data, want) {
			t.Errorf("%d 番目 (%d バイト), %d 番目の設定: 展開できません %v %.50q", i, len(want), level, r.ok, r.data)
		}
	}
	// 小さなデータが、展開すると 16 MiB になる攻撃。
	bomb := zstdCommand(t, [][]byte{bytes.Repeat([]byte("x"), 1<<24)}, "zstd -q -1 <$f >$f.a; zstd -q -1 $f -o $f.b; rm $f")
	for _, name := range []string{"00000.a", "00000.b"} {
		if r := tl.call(t, 'd', bomb[name])[0]; r.ok || string(r.data) != "BodyTooLarge" || len(bomb[name]) == 0 {
			t.Errorf("%s: 16 MiB になるデータを断りません: %v %.50q", name, r.ok, r.data)
		}
	}
	// 読み飛ばしてよいデータの後に、2 つつなげたもの。
	two := append([]byte{0x50, 0x2a, 0x4d, 0x18, 3, 0, 0, 0, 'a', 'b', 'c'}, files["00107.1"]...)
	if r := tl.call(t, 'd', append(two, files["00108.9"]...))[0]; !r.ok || !bytes.Equal(r.data, append(bytes.Clone(data[107]), data[108]...)) {
		t.Error("つなげたデータを展開できません")
	}
}

// 壊したデータ。落ちないことと、本家も読めるなら答えが同じことを確かめる。
func TestZstdBroken(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	rng := rand.New(rand.NewPCG(7, 8))
	var valid [][]byte
	files := packedSamples(t, samples(rng, 16384))
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if b := files[name]; strings.Contains(name, ".") && len(b) < 5000 {
			valid = append(valid, b)
		}
	}
	var broken [][]byte
	for range 3000 {
		b := bytes.Clone(valid[rng.IntN(len(valid))])
		for range 1 + rng.IntN(3) {
			if len(b) < 10 {
				break
			}
			switch i := 4 + rng.IntN(len(b)-4); rng.IntN(4) {
			case 0:
				b[i] = byte(rng.IntN(256))
			case 1:
				b[i] ^= 1 << rng.IntN(8)
			case 2:
				b = b[:i]
			case 3:
				b[4+rng.IntN(min(20, len(b)-4))] = byte(rng.IntN(256)) // ヘッダーの近くを狙う
			}
		}
		broken = append(broken, b)
	}
	results := tl.call(t, 'd', broken...)
	for i, r := range results {
		if !r.ok && len(r.data) == 0 {
			t.Errorf("不正なデータで実行時エラーになりました: %x", broken[i][:min(len(broken[i]), 100)])
		}
	}
	files = zstdCommand(t, broken, `zstd -dqc --memory=128MB <$f 2>/dev/null >$f.out && mv $f.out $f.ok || rm $f.out`)
	both, onlyOurs, onlyTheirs := 0, 0, 0
	for i := range broken {
		want, found := files[fmt.Sprintf("%05d.ok", i)]
		switch {
		case found && results[i].ok:
			both++
			if !bytes.Equal(want, results[i].data) {
				t.Errorf("壊したデータの答えが本家と違います: %x", broken[i][:min(len(broken[i]), 100)])
			}
		case found && len(want) <= 65536:
			onlyTheirs++
			t.Logf("本家だけが読める: %s %d バイト %x", results[i].data, len(want), broken[i][:min(len(broken[i]), 60)])
		case !found && results[i].ok:
			onlyOurs++
			t.Logf("こちらだけが読める: %x", broken[i][:min(len(broken[i]), 60)])
		}
	}
	t.Logf("壊したデータ %d 件: 両方が読めた %d、こちらだけ %d、本家だけ %d", len(broken), both, onlyOurs, onlyTheirs)
}
