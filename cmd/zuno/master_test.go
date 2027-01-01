package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zuno/internal/toolchain"
)

const masterSource = `
struct Prize { item_id: i32 ref Item, weight: i32 }
struct Group { name: str, prizes: [Prize; ..3] }
master Item { id: i32 key, name: str }
master Banner { id: i32 key, starts: Instant, day: GameDay, groups: [Group; ..2], main: Prize }
master Text { lang: str key, id: i64 key, body: str }

api /ping () { }
api /item (id: i32) -> { item: Item } {
  let item = Item.get(id) else fail NoItem
  return { item }
}
api /items (from: i32) -> { count: i32, items: [Item; ..4096] } {
  let all = Item.all()
  let mut items: [Item; ..4096] = []
  let mut i = from
  while i < all.len && i < from + 4096 {
    items.push(all[i])
    i = i + 1
  }
  return { count: all.len, items }
}
api /text (lang: str, id: i64) -> { text: Text } {
  let text = Text.get(lang, id) else fail NoText
  return { text }
}
api /texts (lang: str) -> { texts: [Text; ..65536] } { return { texts: Text.list(lang) } }
api /banner (id: i32) -> { banner: Banner } {
  let banner = Banner.get(id) else fail NoBanner
  return { banner }
}
api /copy (id: i32) -> { mine: i32, master: i32 } {
  let banner = Banner.get(id) else fail NoBanner
  let mut prize = banner.main
  prize.weight = prize.weight + 1
  let mut groups = banner.groups
  groups[0].prizes[0].weight = 99
  let again = Banner.get(id) else fail NoBanner
  return { mine: prize.weight + groups[0].prizes[0].weight, master: again.main.weight + again.groups[0].prizes[0].weight }
}
`

const goodMaster = `{
  "Item": [{"id": 2, "name": "盾"}, {"id": 1, "name": "剣\n"}],
  "Text": [],
  "Banner": [{"id": 5, "starts": "2027-01-01T04:00:00+09:00", "day": "2027-01-01",
    "groups": [{"name": "R", "prizes": [{"item_id": 1, "weight": 10}, {"item_id": 2, "weight": 20}]}],
    "main": {"item_id": 2, "weight": 1}}]
}
`

// 壊れたマスターデータでは、どこがおかしいかを伝えて、起動しない。
func TestMasterCheck(t *testing.T) {
	t.Parallel()
	needDocker(t)
	replace := func(old, new string) string {
		if strings.Count(goodMaster, old) != 1 {
			t.Fatalf("%q は 1 か所だけのはずです", old)
		}
		return strings.Replace(goodMaster, old, new, 1)
	}
	tests := []struct{ name, data, want string }{
		{"正しい", goodMaster, ""},
		{"空", "", ":1: JSON の形"},
		{"途中で終わる", goodMaster[:100], "JSON の形"},
		{"後に余計なもの", goodMaster + "x", "JSON の形"},
		{"知らない項目", replace(`"id": 2, `, `"id": 2, "prise": 3, `), `:2: Item: 知らない項目 "prise" があります`},
		{"足りない項目", replace(`"day": "2027-01-01",`, ``), ":6: Banner: 足りない項目があります"},
		{"中の足りない項目", replace(`{"item_id": 2, "weight": 1}`, `{"item_id": 2}`), ":6: Banner: 足りない項目があります"},
		{"型違い", replace(`"weight": 20`, `"weight": "20x"`), ":5: Banner: JSON の形が正しくないか、型が違います"},
		{"i32 の範囲", replace(`"weight": 20`, `"weight": 2147483648`), ":5: Banner: JSON の形"},
		{"ない日付", replace(`"2027-01-01",`, `"2027-02-29",`), ":4: Banner: JSON の形"},
		{"時差のない時刻", replace(`+09:00`, ``), ":4: Banner: JSON の形"},
		{"多すぎる要素", replace(`{"item_id": 2, "weight": 20}`, `{"item_id": 2, "weight": 20}, {"item_id": 2, "weight": 20}, {"item_id": 2, "weight": 20}`), ":5: Banner: JSON の形"},
		{"宣言のない master", replace(`"Text"`, `"Texts"`), ":3: master Texts は宣言されていません"},
		{"master の不足", replace(`"Text": [],`, ``), "Text がありません"},
		{"master の重複", replace(`"Text": [],`, `"Text": [], "Text": [],`), ":3: Text: 2 回あります"},
		{"key の重複", replace(`"id": 2, `, `"id": 1, `), "Item: key 1 の行が 2 つあります"},
		{"2 つの key の重複", replace(`"Text": []`, `"Text": [{"lang":"ja","id":7,"body":""},{"lang":"en","id":7,"body":""},{"lang":"ja","id":7,"body":"b"}]`), "Text: key ja, 7 の行が 2 つあります"},
		{"ref の先がない", replace(`{"item_id": 2, "weight": 1}`, `{"item_id": 3, "weight": 1}`), "Banner: item_id の 3 が Item にありません"},
		{"奥の ref の先がない", replace(`"item_id": 1,`, `"item_id": -1,`), "Banner: item_id の -1 が Item にありません"},
		{"配列でない", replace(`"Text": []`, `"Text": {}`), ":3: Text: JSON の形"},
	}
	dir := t.TempDir()
	app, err := os.ReadFile(build(t, masterSource))
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("app", string(app), 0o755)
	for i, tt := range tests {
		write(fmt.Sprintf("%d.json", i), tt.data, 0o644)
	}
	script := fmt.Sprintf(`cd /data
for i in $(seq 0 %d); do MASTER_FILE=/data/$i.json ./app check > $i.out 2>&1; echo "code=$?" >> $i.out; done
MASTER_FILE=/data/none.json ./app check > none.out 2>&1
./app check > unset.out 2>&1
true`, len(tests)-1)
	if out, err := exec.Command("docker", "run", "--rm", "--network=none", "-v", dir+":/data", "zuno-tools:1", "sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	read := func(name string) string { return string(must(os.ReadFile(filepath.Join(dir, name)))) }
	for i, tt := range tests {
		got := read(fmt.Sprintf("%d.out", i))
		if tt.want == "" {
			if got != "code=0\n" {
				t.Errorf("%s: %s", tt.name, got)
			}
		} else if !strings.Contains(got, tt.want) || !strings.HasSuffix(got, "code=1\n") {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
	if got := read("none.out"); !strings.Contains(got, "/data/none.json: ファイルを開けません (errno 2)") {
		t.Error(got)
	}
	if got := read("unset.out"); !strings.Contains(got, "環境変数 MASTER_FILE に") {
		t.Error(got)
	}
}

type textRow struct {
	Lang string `json:"lang"`
	ID   string `json:"id"`
	Body string `json:"body"`
}
type itemRow struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
}

// たくさんの行をばらばらの順で入れて、引いた結果を確かめる。
func TestMasterLookup(t *testing.T) {
	t.Parallel()
	needDocker(t)
	rng := rand.New(rand.NewPCG(8, 9))
	items := map[int32]string{2: "盾", 1: "剣", -2147483648: "最小", 2147483647: "最大"}
	for len(items) < 65536 {
		items[int32(rng.Uint32())] = fmt.Sprint("i", len(items))
	}
	var data struct {
		Item   []itemRow
		Text   []textRow
		Banner json.RawMessage
	}
	for id, name := range items {
		data.Item = append(data.Item, itemRow{id, name})
	}
	langs := []string{"", "e", "en", "en-US", "ja", "日本語", "\x01", "z\"\\"}
	texts := map[textRow]bool{}
	for range 5001 {
		row := textRow{langs[rng.IntN(len(langs)-1)], fmt.Sprint(int64(rng.Uint64()) >> rng.IntN(60)), ""}
		if !texts[row] {
			texts[row] = true
			row.Body = row.Lang + row.ID
			data.Text = append(data.Text, row)
		}
	}
	data.Banner = json.RawMessage(goodMaster[strings.Index(goodMaster, `"Banner": `)+10 : strings.LastIndex(goodMaster, "}")])
	dir := t.TempDir()
	write := func() {
		if err := os.WriteFile(filepath.Join(dir, "m.json"), must(json.Marshal(data)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write()
	bin := build(t, masterSource)
	s := startBinary(t, bin, "volume:"+dir, "MASTER_FILE=/data/m.json")

	slices.SortFunc(data.Item, func(a, b itemRow) int { return int(int64(a.ID)-int64(b.ID)) >> 1 })
	for from := 0; from < len(data.Item); from += 4096 {
		var out struct {
			Count int
			Items []itemRow
		}
		_, got := s.post(t, "/items", fmt.Sprintf(`{"from":%d}`, from))
		if err := json.Unmarshal([]byte(got), &out); err != nil || out.Count != 65536 || !slices.Equal(out.Items, data.Item[from:from+4096]) {
			t.Fatalf("%d 行目から違います: %v %.200s", from, err, got)
		}
	}
	for range 300 {
		row := data.Item[rng.IntN(len(data.Item))]
		for _, id := range []int32{row.ID, row.ID + 1} {
			name, ok := items[id]
			want := `{"error":"NoItem"}`
			if ok {
				want = fmt.Sprintf(`{"item":{"id":%d,"name":"%s"}}`, id, name)
			}
			if _, got := s.post(t, "/item", fmt.Sprintf(`{"id":%d}`, id)); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
	}
	for _, lang := range append(langs, "f", "ja ") {
		var want []textRow
		for _, row := range data.Text {
			if row.Lang == lang {
				want = append(want, row)
			}
		}
		slices.SortFunc(want, func(a, b textRow) int {
			var x, y int64
			fmt.Sscan(a.ID, &x)
			fmt.Sscan(b.ID, &y)
			if x < y {
				return -1
			}
			return 1
		})
		var have struct{ Texts []textRow }
		_, got := s.post(t, "/texts", `{"lang":`+string(must(json.Marshal(lang)))+`}`)
		if err := json.Unmarshal([]byte(got), &have); err != nil || !slices.Equal(have.Texts, want) {
			t.Errorf("%q: %v got %d 行, want %d 行", lang, err, len(have.Texts), len(want))
		}
		for _, row := range want[:min(len(want), 30)] {
			body := string(must(json.Marshal(row)))
			if _, got := s.post(t, "/text", body[:strings.Index(body, `,"body"`)]+"}"); got != `{"text":`+strings.ReplaceAll(body, `\u0001`, `\u0001`)+"}" {
				t.Fatalf("got %s, want %s", got, body)
			}
		}
	}
	// 写しを変更しても、共有しているマスターデータは変わらない。
	for range 3 {
		if _, got := s.post(t, "/copy", `{"id":5}`); got != `{"mine":101,"master":11}` {
			t.Error(got)
		}
	}
	if _, got := s.post(t, "/banner", `{"id":5}`); got != `{"banner":{"id":5,"starts":1798743600000,"day":"2027-01-01","groups":[{"name":"R","prizes":[{"item_id":1,"weight":10},{"item_id":2,"weight":20}]}],"main":{"item_id":2,"weight":1}}}` {
		t.Error(got)
	}

	// 上限を 1 行でも超えたら断る。
	extra := int32(0)
	for items[extra] != "" {
		extra++
	}
	data.Item = append(data.Item, itemRow{extra, "多い"})
	write()
	image := must(toolchain.Image(bin))
	defer toolchain.RemoveImage(image)
	out, err := exec.Command("docker", "run", "--rm", "--platform", "linux/amd64", "-v", dir+":/data:ro", "-e", "MASTER_FILE=/data/m.json", image, "check").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Item: 行が 65536 個を超えました") {
		t.Errorf("%v %s", err, out)
	}
}

const reloadSource = `
config { client { min_version: 1.2.0 } }
master Item { id: i32 key, name: str }
table Lock { id: i64 key, n: i32 }
api /ping () { }
api /all () -> { first: str, same: bool, version: str } {
  let items = Item.all()
  let mut same = items.len > 0
  let mut i = 0
  while i < items.len {
    let item = Item.get(items[i].id) else fail Broken
    same = same && item.name == items[0].name
    i = i + 1
  }
  return { first: items[0].name, same, version: master_version() }
}
api /slow (id: i64) -> { before: str, after: str, version: str } {
  let a = Item.get(1) else fail Broken
  let row = Lock.lock(id) else fail NoRow
  let b = Item.get(1) else fail Broken
  return { before: a.name, after: b.name, version: master_version() }
}
api /poll () { rt_master_checked = -1000000 }
api /state () -> { old: i32, kb: i64 } {
  let mut n = 0
  let mut p = rt_master_old
  while p != 0 {
    n = n + 1
    p = load64(p + 8)
  }
  let path = "/proc/self/stat" + "m "
  store8(str_ptr(path) + path.len - 1, 0)
  let fd = syscall(2, str_ptr(path), 0, 0, 0, 0, 0)
  let buf = alloc(200)
  let got = syscall(0, fd, buf, 200, 0, 0, 0)
  syscall(3, fd, 0, 0, 0, 0, 0)
  let mut kb = 0
  let mut i = 0
  while load8(buf + i) != ' ' {
    kb = kb * 10 + load8(buf + i) - '0'
    i = i + 1
  }
  return { old: n, kb: kb * 4 }
}
`

// 動いている間の差し替え。途中のリクエストは、始めたときの版を最後まで使う。
func TestMasterReload(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, strings.ReplaceAll(strings.Split(reloadSource, "api /poll")[0], "\n\n", "\n"))
	db.sql(t, "INSERT INTO `Lock` VALUES (1, 0)")
	// Mac の一時フォルダでの置き換えは、コンテナに伝わらないことがある。Linux の中で書く。
	docker := func(stdin string, args ...string) string {
		cmd := exec.Command("docker", args...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	volume := docker("", "volume", "create")
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", volume).Run() })
	writer := docker("", "run", "-d", "--rm", "--network=none", "-v", volume+":/data", "zuno-tools:1", "sleep", "600")
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", writer).Run() })
	// 本番と同じように、別の名前で書いてから、名前を変えて置き換える。
	put := func(data string) {
		docker(data, "exec", "-i", writer, "sh", "-c", "cat > /data/tmp && mv /data/tmp /data/m.json")
	}
	version := func(name string, rows int) string {
		var out strings.Builder
		out.WriteString(`{"Item":[`)
		for i := range rows {
			fmt.Fprintf(&out, `{"id":%d,"name":"%s"},`, rows-i, name)
		}
		return strings.TrimSuffix(out.String(), ",") + "]}"
	}
	put(version("v1", 3000))
	s := startSys(t, reloadSource, db.env("volume:"+volume, "MASTER_FILE=/data/m.json")...)

	type answer struct {
		First, Before, After, Version string
		Same                          bool
		header                        string
		status                        int
	}
	call := func(path, body string) (a answer) {
		req := must(http.NewRequest("POST", "http://"+s.addr+path, strings.NewReader(body)))
		req.Header.Set("App-Version", "1.2.0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		json.NewDecoder(resp.Body).Decode(&a)
		a.header, a.status = resp.Header.Get("Master-Version"), resp.StatusCode
		return
	}
	poll := func() { call("/poll", ""); call("/ping", "") }
	gaveUp := false // 一度だめなら、後は待たない
	wait := func(what string, ok func() bool) {
		t.Helper()
		if gaveUp {
			return
		}
		for start := time.Now(); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Since(start) > 4*time.Second {
				t.Errorf("待っても変わりません: %s", what)
				gaveUp = true
				return
			}
			poll()
		}
	}
	until := func(name string) {
		t.Helper()
		wait(name, func() bool { return call("/all", "").First == name })
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(warnings(s.container))
		}
	})
	first := call("/all", "")
	if first.First != "v1" || !first.Same || first.Version != first.header || len(first.header) != 16 {
		t.Fatalf("%+v", first)
	}

	t.Run("途中のリクエスト", func(t *testing.T) {
		done := make(chan error, 1)
		go func() {
			_, err := db.Exec(db.name, "BEGIN; SELECT * FROM `Lock` WHERE id = 1 FOR UPDATE; SELECT SLEEP(3); COMMIT")
			done <- err
		}()
		time.Sleep(700 * time.Millisecond)
		slow := make(chan answer, 1)
		go func() { slow <- call("/slow", `{"id":1}`) }()
		time.Sleep(300 * time.Millisecond)
		put(version("v2", 3000))
		until("v2")
		if now := call("/all", ""); now.First != "v2" || !now.Same || now.Version == first.Version || now.Version != now.header {
			t.Errorf("差し替わりません: %+v", now)
		}
		poll() // 使っている版が、片付けられないことも確かめる
		if _, got := s.version(t, "/state", "1.2.0"); !strings.Contains(got, `"old":1`) {
			t.Errorf("使っている版が片付けられました: %s", got)
		}
		if a := <-slow; a.Before != "v1" || a.After != "v1" || a.Version != first.Version || a.header != first.header {
			t.Errorf("途中で版が変わりました: %+v (始めは %s)", a, first.Version)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
		poll()
		if _, got := s.version(t, "/state", "1.2.0"); !strings.Contains(got, `"old":0`) {
			t.Errorf("使い終わった版が残っています: %s", got)
		}
	})

	t.Run("壊れたファイル", func(t *testing.T) {
		before := call("/all", "")
		for i, bad := range []string{`{"Item":[{"id":1,"name":"bad"},{"id":1,"name":"bad"}]}`, `{"Item":[{"id":1,`, ``} {
			put(bad)
			wait(bad, func() bool { return strings.Count(warnings(s.container), "前の版を使い続けます") > i })
			poll()
			poll()
			if now := call("/all", ""); now != before {
				t.Errorf("壊れたファイルで変わりました: %+v", now)
			}
			if n := strings.Count(warnings(s.container), "前の版を使い続けます"); n != i+1 {
				t.Errorf("知らせは 1 つの問題に 1 回のはずです: %d 回 (%d 個目)", n, i+1)
			}
		}
		docker("", "exec", writer, "rm", "/data/m.json")
		poll()
		if now := call("/all", ""); now != before {
			t.Errorf("ファイルがなくなって変わりました: %+v", now)
		}
		put(version("v3", 10))
		until("v3")
		if now := call("/all", ""); now.First != "v3" {
			t.Errorf("直したファイルに変わりません: %+v", now)
		}
	})

	t.Run("混雑中の差し替え", func(t *testing.T) {
		var stop atomic.Bool
		var wg sync.WaitGroup
		var count atomic.Int64
		seen := sync.Map{}
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					a := call("/all", "")
					b := call("/slow", `{"id":1}`)
					if !a.Same || a.Version != a.header || a.status != 200 || b.Before != b.After || b.Version != b.header || b.status != 200 {
						t.Errorf("版が混ざりました: %+v %+v", a, b)
						return
					}
					if old, ok := seen.LoadOrStore(a.Version, a.First); ok && old != a.First {
						t.Errorf("同じ版で中身が違います: %v %v", old, a.First)
					}
					count.Add(1)
				}
			}()
		}
		for i := range 30 {
			put(version(fmt.Sprint("w", i), 500+i))
			until(fmt.Sprint("w", i))
		}
		stop.Store(true)
		wg.Wait()
		n := 0
		seen.Range(func(any, any) bool { n++; return true })
		if n < 20 || count.Load() < 100 {
			t.Errorf("確かめた量が足りません: %d 版、%d 回", n, count.Load())
		}
		if strings.Contains(warnings(s.container), "panic") || strings.Contains(warnings(s.container), "異常") {
			t.Error(warnings(s.container))
		}
	})

	t.Run("メモリを返す", func(t *testing.T) {
		kb := func() (n int64) {
			poll()
			_, got := s.version(t, "/state", "1.2.0")
			var out struct{ KB string }
			if err := json.Unmarshal([]byte(got), &out); err != nil {
				t.Fatal(err, got)
			}
			fmt.Sscan(out.KB, &n)
			return n
		}
		put(version("big0", 60000))
		until("big0")
		start := kb()
		for i := range 10 {
			put(version(fmt.Sprint("big", i+1), 60000))
			until(fmt.Sprint("big", i+1))
		}
		if end := kb(); end > start+1000 {
			t.Errorf("差し替えるたびにメモリが増えます: %d KB から %d KB", start, end)
		}
	})

	t.Run("自動で気づく", func(t *testing.T) {
		put(version("auto", 5))
		for start := time.Now(); call("/all", "").First != "auto"; time.Sleep(100 * time.Millisecond) {
			if time.Since(start) > 7*time.Second {
				t.Fatal("ファイルの変更に気づきません")
			}
		}
	})
}

// warnings は、標準エラー出力の中身を返す。
func warnings(id string) string {
	var out strings.Builder
	cmd := exec.Command("docker", "logs", id)
	cmd.Stderr = &out
	cmd.Run()
	return out.String()
}

// version は、App-Version を付けて呼ぶ。空なら付けない。
func (s *server) version(t *testing.T, path, version string) (int, string) {
	t.Helper()
	req := must(http.NewRequest("POST", "http://"+s.addr+path, nil))
	if version != "" {
		req.Header.Set("App-Version", version)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			return resp.StatusCode, out.String()
		}
	}
}

// 古いアプリには、更新を促す。
func TestAppVersion(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, "config { client { min_version: 1.4.10 } }\napi /ping () { }\n")
	for version, want := range map[string]int{
		"1.4.10": 200, "1.4.11": 200, "1.5.0": 200, "2.0.0": 200, "10.0.0": 200, "65535.65535.65535": 200,
		"": 426, "1.4.9": 426, "1.3.99": 426, "0.9.99": 426, "1.4": 426, "1.4.10.1": 426, "1.4.10-beta": 426, "v1.5.0": 426,
		"1..11": 426, "1.5.": 426, ".5.0": 426, "65536.0.0": 426, "99999999999999999999999.0.0": 426, "-1.5.0": 426, "...": 426, "a": 426,
	} {
		if status, out := s.version(t, "/ping", version); status != want || status == 426 && out != `{"error":"UpdateRequired"}` {
			t.Errorf("%q: %d %s", version, status, out)
		}
	}
	if status, _ := s.version(t, "/none", ""); status != 404 {
		t.Errorf("ないパスは 404 のはずです: %d", status)
	}
}

// 見本のガチャで、朝 4 時をまたぐと開催が終わり、次の日のボーナスがもらえることを確かめる。
func TestGachaExample(t *testing.T) {
	t.Parallel()
	needDocker(t)
	src := string(must(os.ReadFile("../../examples/gacha.zn")))
	db := newDatabase(t, src)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "m.json"), must(os.ReadFile("../../examples/gacha.json")), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 8, 3, 59, 55, 0, time.FixedZone("", 9*3600))
	bin := build(t, src+"\napi /ping () { }\napi /clock () -> { now: Instant } { return { now: now() } }\n")
	s := startBinary(t, bin, db.env("volume:"+dir, "MASTER_FILE=/data/m.json", "TEST_NOW="+start.Format(time.RFC3339))...)

	key := strings.Repeat("k", 40)
	s.post(t, "/register", `{"device_key":"`+key+`","name":"勇者"}`)
	_, got := s.post(t, "/login", `{"device_key":"`+key+`"}`)
	token := strings.Split(got, `"`)[3]
	n := 0
	call := func(path, body string) string {
		n++
		req := must(http.NewRequest("POST", "http://"+s.addr+path, strings.NewReader(body)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", fmt.Sprint(n))
		resp := must(http.DefaultClient.Do(req))
		defer resp.Body.Close()
		var out json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	const draw = `{"banner_id":2,"count":1}`
	end := start.Add(5 * time.Second).UnixMilli()

	if got := call("/bonus", "{}"); got != fmt.Sprintf(`{"day":"2027-01-07","gems":9100,"next":%d}`, end) {
		t.Error(got)
	}
	if got := call("/bonus", "{}"); got != `{"error":"AlreadyReceived"}` {
		t.Error(got)
	}
	// 終わる直前までは引けて、終わった後は引けない。時刻は前後の /clock で挟んで決める。
	clock := func() int64 {
		var out struct{ Now int64 }
		_, got := s.post(t, "/clock", "{}")
		if err := json.Unmarshal([]byte(got), &out); err != nil {
			t.Fatal(err)
		}
		return out.Now
	}
	open, closed := 0, 0
	for closed < 5 {
		before := clock()
		got := call("/gacha/draw", draw)
		after := clock()
		switch {
		case after < end:
			open++
			if !strings.Contains(got, `"gems"`) {
				t.Fatalf("開催中なのに引けません: %s", got)
			}
		case before >= end:
			closed++
			if got != `{"error":"BannerClosed"}` {
				t.Fatalf("終わったのに引けました: %s", got)
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	if open == 0 {
		t.Error("開催中の確認ができていません")
	}
	if got := call("/bonus", "{}"); !strings.Contains(got, `"day":"2027-01-08"`) {
		t.Error(got)
	}
	if _, got := s.post(t, "/banners", "{}"); strings.Contains(got, "新年") || !strings.Contains(got, "いつもの") {
		t.Error(got)
	}

	// 3% : 17% : 80% で出ることを、大まかに確かめる。
	db.sql(t, "UPDATE Player SET gems = 2000000000")
	counts := map[string]int{}
	for range 300 {
		got := call("/gacha/draw", `{"banner_id":1,"count":10}`)
		for _, name := range []string{"伝説の剣", "銀の盾", "薬草"} {
			counts[name] += strings.Count(got, name)
		}
	}
	// 3000 回の平均は 90、510、2400。標準偏差の 5 倍まで許す。
	if a, b, c := counts["伝説の剣"], counts["銀の盾"], counts["薬草"]; a+b+c != 3000 || a < 43 || a > 137 || b < 407 || b > 613 {
		t.Errorf("確率が違います: %v", counts)
	}
}
