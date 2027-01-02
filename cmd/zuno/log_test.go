package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const logSource = `
event Drawn { n: i64, items: [{ id: i64, name: str }; ..2], pad: str }
event Tick { }
api /ping () { }
api /draw (n: i64, twice: bool) -> { n: i64 } {
  log Drawn { n, items: [{ id: 9007199254740993, name: "剣\n\"" }], pad: "" }
  tick(twice)
  require n >= 0 else fail Negative
  return { n }
}
fn tick(on: bool) { if on { log Tick {} } }
api /pad (n: i64, size: i32) -> { n: i64 } {
  print("調査用")
  let mut pad = "x"
  for _ in 0..24 {
    if pad.len < size { pad = pad + pad }
  }
  log Drawn { n, items: [], pad }
  return { n }
}
`

type logLine struct {
	Event, ID string
	Time      string
	Data      struct {
		N     string
		Items []struct{ ID, Name string }
		Pad   string
	}
}

func parseLog(t *testing.T, out string) (lines []logLine) {
	t.Helper()
	ids := map[string]bool{}
	for _, text := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if text == "" {
			continue
		}
		var line logLine
		if err := json.Unmarshal([]byte(text), &line); err != nil {
			t.Fatalf("ログが JSON ではありません: %v %.200q", err, text)
		}
		if len(line.ID) != 32 || ids[line.ID] {
			t.Fatalf("ID が不正か重複しています: %.200q", text)
		}
		ids[line.ID] = true
		lines = append(lines, line)
	}
	return lines
}

func (s *server) stdout(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("docker", "logs", s.container).Output() // 標準エラー出力は入らない
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestLog(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, logSource)
	s.post(t, "/draw", `{"n":1,"twice":false}`)
	s.post(t, "/draw", `{"n":-1,"twice":true}`) // 失敗したら、ログも出ない
	s.post(t, "/draw", `{"n":2,"twice":true}`)
	if status, _ := s.post(t, "/pad", `{"n":3,"size":131072}`); status != 200 {
		t.Errorf("大きなログ: %d", status)
	}
	if status, _ := s.post(t, "/pad", `{"n":4,"size":262144}`); status != 500 {
		t.Errorf("大きすぎるログ: %d", status)
	}
	// 1 つの接続でまとめて届いても、順番どおりに全部出る。
	var batch strings.Builder
	for i := range 300 {
		batch.WriteString(request("/pad", fmt.Sprintf(`{"n":%d,"size":4096}`, 1000+i)))
	}
	if out, _ := s.raw(t, batch.String()); strings.Count(out, "200 OK") != 300 {
		t.Errorf("まとめて送った分のレスポンス: %d 個", strings.Count(out, "200 OK"))
	}

	lines := parseLog(t, s.stdout(t))
	if len(lines) != 304 {
		t.Fatalf("ログが %d 行です", len(lines))
	}
	first := lines[0]
	if first.Event != "Drawn" || first.Data.N != "1" || len(first.Data.Items) != 1 ||
		first.Data.Items[0].ID != "9007199254740993" || first.Data.Items[0].Name != "剣\n\"" {
		t.Errorf("中身が違います: %+v", first)
	}
	if when, err := time.Parse("2006-01-02T15:04:05.000000000Z", first.Time); err != nil || time.Since(when).Abs() > time.Minute {
		t.Errorf("時刻が違います: %s", first.Time)
	}
	if lines[1].Data.N != "2" || lines[2].Event != "Tick" || len(lines[3].Data.Pad) != 131072 {
		t.Errorf("順番が違います")
	}
	for i, line := range lines[4:] {
		if line.Data.N != fmt.Sprint(1000+i) {
			t.Fatalf("%d 番目が %s です", i, line.Data.N)
		}
	}
}

// 突然終了させても、成功と返したリクエストのログは必ず残っている。
func TestLogSurvivesKill(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, logSource)
	var mu sync.Mutex
	var wg sync.WaitGroup
	done := map[string]bool{}
	for c := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Transport: &http.Transport{}}
			for i := 0; ; i++ {
				n := fmt.Sprint(c*1000000 + i)
				resp, err := client.Post("http://"+s.addr+"/pad", "", strings.NewReader(`{"size":1000,"n":`+n+`}`))
				if err != nil {
					return
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(body) != `{"n":"`+n+`"}` {
					return
				}
				mu.Lock()
				done[n] = true
				mu.Unlock()
			}
		}()
	}
	time.Sleep(700 * time.Millisecond)
	exec.Command("docker", "kill", s.container).Run() // SIGKILL
	wg.Wait()
	if len(done) < 500 {
		t.Errorf("成功したリクエストが %d 件しかなく、確かめるには足りません", len(done))
	}
	// 書いている途中で終わると、最後の 1 行だけは切れることがある。その分は、まだ成功と返していない。
	out := s.stdout(t)
	for _, line := range parseLog(t, out[:strings.LastIndex(out, "\n")+1]) {
		delete(done, line.Data.N)
	}
	if len(done) > 0 {
		t.Errorf("成功と返したのに、ログのないリクエストが %d 件あります", len(done))
	}
}

// 標準出力が詰まっている間はレスポンスを返さず、流れ始めたら 1 行も欠けずに続ける。
func TestLogBackpressure(t *testing.T) {
	t.Parallel()
	needDocker(t)
	dir := t.TempDir()
	bin, err := os.ReadFile(build(t, logSource))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app"), bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// 読み手は /go ができるまで読まない。
	const script = `/w/app | (while [ ! -e /go ]; do sleep 0.05; done; cat)`
	out, err := exec.Command("docker", "run", "-d", "-p", "127.0.0.1::8080", "-v", dir+":/w:ro", "zuno-tools:1", "sh", "-c", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", id).Run() })
	port, err := exec.Command("docker", "port", id, "8080").Output()
	if err != nil {
		t.Fatal(err)
	}
	s := &server{strings.Split(strings.TrimSpace(string(port)), "\n")[0], id}
	for range 100 {
		if resp, err := http.Post("http://"+s.addr+"/ping", "", nil); err == nil {
			resp.Body.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// パイプには 64 KiB しか入らないので、2 件目で詰まる。
	results := make(chan int, 10)
	for i := range 10 {
		go func() {
			resp, err := http.Post("http://"+s.addr+"/pad", "", strings.NewReader(fmt.Sprintf(`{"n":%d,"size":50000}`, i)))
			if err != nil {
				results <- 0
				return
			}
			resp.Body.Close()
			results <- resp.StatusCode
		}()
	}
	time.Sleep(500 * time.Millisecond)
	if n := len(results); n > 1 {
		t.Errorf("ログを書けないのに、%d 件のレスポンスを返しました", n)
	}
	exec.Command("docker", "exec", id, "touch", "/go").Run()
	for range 10 {
		if status := <-results; status != 200 {
			t.Errorf("再開後のレスポンス: %d", status)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(parseLog(t, s.stdout(t))); n != 10 {
		t.Errorf("ログが %d 行です", n)
	}
}

func TestTimeFormat(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startSys(t, `api /ping () { }
api /time (t: i64) -> { s: str } {
  let p = alloc(32)
  rt_format_time(p, t)
  return { s: make_str(p, 27) }
}`)
	for _, day := range []string{"1970-01-01", "1999-12-31", "2000-02-29", "2000-03-01", "2024-02-28", "2024-02-29", "2024-12-31", "2027-01-01", "2100-02-28", "2100-03-01", "2261-12-31"} {
		start, err := time.Parse("2006-01-02", day)
		if err != nil {
			t.Fatal(err)
		}
		for _, when := range []time.Time{start, start.Add(24*time.Hour - time.Microsecond), start.Add(13*time.Hour + 5*time.Minute + 9*time.Second + 45678*time.Microsecond)} {
			want := `{"s":"` + when.Format("2006-01-02T15:04:05.000000Z") + `"}`
			if _, got := s.post(t, "/time", fmt.Sprintf(`{"t":%d}`, when.UnixMicro())); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		}
	}
}

// ログの時刻は、now() と同じ瞬間を指す。秒、分、日、年が変わるときも、前の文字が残らない。
func TestLogTime(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, `
event Saw { at: Instant }
api /now () -> { at: Instant } {
  log Saw { at: now() }
  log Saw { at: now() }
  return { at: now() }
}`, "TEST_NOW=2027-12-31T23:59:58.995Z")
	for range 60 {
		s.post(t, "/now", "{}")
		time.Sleep(41 * time.Millisecond)
	}
	type line struct {
		Time string
		Data struct{ At string }
	}
	var times []string
	years := map[string]bool{}
	for _, text := range strings.Split(strings.TrimSpace(s.stdout(t)), "\n") {
		var l line
		if err := json.Unmarshal([]byte(text), &l); err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse("2006-01-02T15:04:05.000000000Z", l.Time)
		if err != nil || at.Format("2006-01-02T15:04:05.000Z") != l.Data.At {
			t.Fatalf("時刻が違います: %s", text)
		}
		years[l.Time[:4]] = true
		times = append(times, l.Time)
	}
	if len(times) != 120 || !years["2027"] || !years["2028"] {
		t.Fatalf("%d 行、年 %v", len(times), years)
	}
	tails := map[string]bool{}
	for i := 0; i < len(times); i += 2 {
		if times[i] != times[i+1] || i > 0 && times[i] <= times[i-1] {
			t.Errorf("1 つのリクエストの中で時刻が変わるか、次のリクエストで進んでいません: %s %s", times[i], times[i+1])
		}
		tails[times[i][26:29]] = true
	}
	if len(tails) < 20 { // ナノ秒の桁まで入っている
		t.Errorf("最後の 3 桁が %d 通りしかありません", len(tails))
	}
}
