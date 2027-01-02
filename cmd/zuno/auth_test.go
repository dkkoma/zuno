package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const authSource = `
event Seen { }
api /ping () { }
api /login (id: id, seconds: i64) -> { token: str } { return { token: issue_token(id, seconds) } }
api /me (x: i32) -> { id: id, x: i32 } auth player_id {
  log Seen { }
  return { id: player_id, x }
}
api /open () { log Seen { } }
`

var (
	keyA = strings.Repeat("0123456789abcdef", 4)
	keyB = strings.Repeat("fedcba9876543210", 4)
)

// makeToken は、zuno とは別に Go でトークンを作る。
func makeToken(key string, number byte, id int64, expires time.Time) []byte {
	b := binary.LittleEndian.AppendUint64(nil, uint64(expires.Unix())<<8|uint64(number))
	b = binary.LittleEndian.AppendUint64(b, uint64(id))
	raw, _ := hex.DecodeString(key)
	mac := hmac.New(sha256.New, raw)
	mac.Write(b)
	return mac.Sum(b)
}

func (s *server) me(t *testing.T, auth, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://"+s.addr+"/me", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(out)
}

func TestAuth(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, authSource, "TOKEN_KEYS=7:"+keyA+",0:"+strings.ToUpper(keyB))
	encode := base64.RawURLEncoding.EncodeToString
	const unauthorized, expired = `{"error":"Unauthorized"}`, `{"error":"TokenExpired"}`
	later := time.Now().Add(time.Hour)

	// zuno が作ったトークンは、Go で作ったものと同じになる。
	for _, id := range []int64{0, 1, 99999999, 100000000, 12345678901, math.MaxInt64} {
		body, _ := json.Marshal(map[string]int64{"id": id, "seconds": 3600})
		_, out := s.post(t, "/login", string(body))
		var got struct{ Token string }
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err, out)
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(got.Token)
		if err != nil || len(raw) != 48 {
			t.Fatalf("トークンの形が違います: %q", got.Token)
		}
		expires := time.Unix(int64(binary.LittleEndian.Uint64(raw)>>8), 0)
		if left := time.Until(expires); left < 59*time.Minute || left > 61*time.Minute {
			t.Errorf("期限が違います: %v", expires)
		}
		if want := encode(makeToken(keyA, 7, id, expires)); got.Token != want {
			t.Errorf("got %s, want %s", got.Token, want)
		}
		want := strings.Replace(`{"id":"ID","x":5}`, "ID", string(must(json.Marshal(id))), 1)
		if status, out := s.me(t, "Bearer "+got.Token, `{"x":5}`); status != 200 || out != want {
			t.Errorf("got %d %s, want %s", status, out, want)
		}
	}

	good := makeToken(keyA, 7, 42, later)
	tests := []struct {
		name, auth, body string
		status           int
		want             string
	}{
		{"正しい", "Bearer " + encode(good), `{"x":1}`, 200, `{"id":"42","x":1}`},
		{"bearer の大文字と小文字", "bEARER " + encode(good), `{"x":1}`, 200, `{"id":"42","x":1}`},
		{"古い鍵", "Bearer " + encode(makeToken(keyB, 0, 42, later)), `{"x":1}`, 200, `{"id":"42","x":1}`},
		{"本文が不正", "Bearer " + encode(good), `{"x":`, 400, `{"error":"BadRequest"}`},
		{"なし", "", `{"x":1}`, 401, unauthorized},
		{"なし。本文も不正", "", `{"x":`, 401, unauthorized},
		{"空", "Bearer ", `{"x":1}`, 401, unauthorized},
		{"別の方式", "Basic " + encode(good), `{"x":1}`, 401, unauthorized},
		{"短い", "Bearer " + encode(good)[:63], `{"x":1}`, 401, unauthorized},
		{"長い", "Bearer " + encode(good) + "A", `{"x":1}`, 401, unauthorized},
		{"使えない文字", "Bearer " + encode(good)[:63] + "=", `{"x":1}`, 401, unauthorized},
		{"期限切れ", "Bearer " + encode(makeToken(keyA, 7, 42, time.Now().Add(-time.Second))), `{"x":1}`, 401, expired},
		{"ない番号の鍵", "Bearer " + encode(makeToken(keyA, 8, 42, later)), `{"x":1}`, 401, unauthorized},
		{"番号と鍵の食い違い", "Bearer " + encode(makeToken(keyA, 0, 42, later)), `{"x":1}`, 401, unauthorized},
		{"全部 0 の鍵", "Bearer " + encode(makeToken(strings.Repeat("0", 64), 8, 42, later)), `{"x":1}`, 401, unauthorized},
		{"負の番号", "Bearer " + encode(makeToken(keyA, 7, -1, later)), `{"x":1}`, 401, unauthorized},
		{"全部 0", "Bearer " + strings.Repeat("A", 64), `{"x":1}`, 401, unauthorized},
		{"全部 1", "Bearer " + strings.Repeat("_", 64), `{"x":1}`, 401, unauthorized},
	}
	for _, tt := range tests {
		if status, out := s.me(t, tt.auth, tt.body); status != tt.status || out != tt.want {
			t.Errorf("%s: got %d %s, want %d %s", tt.name, status, out, tt.status, tt.want)
		}
	}
	// どの 1 ビットを変えても通らない。2 か所を同じように変えて、打ち消し合うことも狙う。
	forged := func(b []byte) {
		t.Helper()
		if status, out := s.me(t, "Bearer "+encode(b), `{"x":1}`); status != 401 || out != unauthorized {
			t.Errorf("改ざんしたトークン %x が通りました: %d %s", b, status, out)
		}
	}
	for bit := range 48 * 8 {
		b := append([]byte{}, good...)
		b[bit/8] ^= 1 << (bit % 8)
		forged(b)
		if other := bit + 64; bit >= 128 && other < 48*8 {
			b[other/8] ^= 1 << (other % 8)
			forged(b)
		}
	}
	if status, _ := s.post(t, "/login", `{"id":1,"seconds":0}`); status != 500 {
		t.Errorf("0 秒のトークン: %d", status)
	}
	if status, _ := s.post(t, "/open", ``); status != 200 {
		t.Errorf("/open: %d", status)
	}

	// 分析ログには、確かめたプレイヤーの ID だけが入る。
	lines := strings.Split(strings.TrimSpace(s.stdout(t)), "\n")
	if !strings.Contains(lines[len(lines)-2], `Z","player":"42","data":{}}`) || !strings.Contains(lines[len(lines)-1], `Z","data":{}}`) {
		t.Errorf("ログの player が違います: %q", lines[len(lines)-2:])
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// 鍵がないか、形が違えば、起動しない。
func TestTokenKeys(t *testing.T) {
	t.Parallel()
	needDocker(t)
	image, err := toolchain.Image(build(t, authSource))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { toolchain.RemoveImage(image) })
	for _, keys := range []string{"", "1:", "1", keyA, ":" + keyA, "256:" + keyA, "1:" + keyA[1:], "1:" + keyA[1:] + "g", "1:" + keyA + "0", "1:" + keyA + ",", "1:" + keyA + ",1:" + keyB, "1;" + keyA} {
		t.Run(keys[:min(len(keys), 5)], func(t *testing.T) {
			t.Parallel()
			out, err := exec.Command("docker", "run", "--rm", "--platform", "linux/amd64", "--network=none", "-e", "TOKEN_KEYS="+keys, image).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "環境変数 TOKEN_KEYS に") {
				t.Errorf("%q で起動しました: %s", keys, out)
			}
			if len(keys) > 10 && strings.Contains(string(out), keys[5:]) {
				t.Errorf("エラーに鍵が出ています: %s", out)
			}
		})
	}
}

func TestSHA256(t *testing.T) {
	t.Parallel()
	needDocker(t)
	tl := startTool(t)
	var inputs [][]byte
	for n := range 300 {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*7 + n)
		}
		inputs = append(inputs, b)
	}
	inputs = append(inputs, make([]byte, 100000))
	hash := func(name string, tl *tool, op byte) {
		t.Helper()
		for i, r := range tl.call(t, op, inputs...) {
			sum := sha256.Sum256(inputs[i])
			if want := hex.EncodeToString(sum[:]); string(r.data) != want {
				t.Errorf("%s, %d バイト: got %s, want %s", name, len(inputs[i]), r.data, want)
			}
		}
	}
	hash("そのまま", tl, 'h')
	hash("専用の命令を使わない", tl, 'H')
	// Mac の Docker では専用の命令が使えないので、対応している CPU をまねる QEMU の上でも動かす。
	qemu := startTool(t, "qemu-x86_64", "-cpu", "max")
	if r := qemu.call(t, 's', nil)[0]; string(r.data) != "1" {
		t.Error("QEMU で、専用の命令が見つかりません")
	}
	hash("QEMU", qemu, 'h')
	for _, r := range tl.call(t, 'x', []byte{0x89, 0xab, 0xcd, 0xef, 0x9a, 0xf0, 0x0f, 0xa9}) {
		if string(r.data) != "a90ff09aefcdab89" {
			t.Errorf("16 進: %s", r.data)
		}
	}
}
