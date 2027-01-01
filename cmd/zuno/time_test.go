package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var testZones = []string{
	"UTC", "Asia/Tokyo", "America/New_York", "Europe/London",
	"Australia/Lord_Howe", // 夏時間が 30 分だけずれる
	"America/Sao_Paulo",   // 0 時に切り替わり、0 時のない日がある
	"Pacific/Apia",        // 2011-12-30 が丸ごとない
	"Asia/Kathmandu", "Africa/Casablanca", "America/St_Johns", "Asia/Tehran",
}

// startOf は、zone の時計が day の reset 以降を初めて指す瞬間を、区切りを順に見て求める。
func startOf(loc *time.Location, day int64, reset time.Duration) int64 {
	clock := day*86400000 + reset.Milliseconds()
	for t := time.UnixMilli(clock - 2*86400000).In(loc); ; {
		_, offset := t.Zone()
		_, end := t.ZoneBounds()
		if !end.IsZero() && !end.After(t) { // うるう年の 12 月 31 日には、同じ時刻が返ることがある
			end = t.Add(time.Hour)
		}
		at := max(clock-int64(offset)*1000, t.UnixMilli())
		if end.IsZero() || at < end.UnixMilli() {
			return at
		}
		t = end
	}
}

// 暦とタイムゾーンの計算を、Go と比べる。
func TestTimeZones(t *testing.T) {
	t.Parallel()
	needDocker(t)
	var src strings.Builder
	src.WriteString(`config { game_day { zone: "Asia/Tokyo", reset: 04:00 } }
api /ping () { }
api /days (from: GameDay, list: [GameDay; ..2000]) -> { same: [GameDay; ..2000], numbers: [i32; ..2000], weekdays: [i32; ..2000] } {
  let mut numbers: [i32; ..2000] = []
  let mut weekdays: [i32; ..2000] = []
  let mut i = 0
  while i < list.len {
    numbers.push(list[i] - from)
    weekdays.push(weekday(list[i]))
    i = i + 1
  }
  return { same: list, numbers, weekdays }
}
api /starts (zone: i64, reset: i64, days: [GameDay; ..2000]) -> { at: [Instant; ..2000] } {
  let mut at: [Instant; ..2000] = []
  let mut i = 0
  while i < days.len {
    at.push(rt_zone_start(zone, days[i], reset))
    i = i + 1
  }
  return { at }
}
api /in (zone: i64, reset: i64, at: [Instant; ..1000]) -> { days: [GameDay; ..1000], local: [LocalTime; ..1000] } {
  let mut days: [GameDay; ..1000] = []
  let mut list: [LocalTime; ..1000] = []
  let mut i = 0
  while i < at.len {
    days.push(rt_zone_day(zone, at[i], reset))
    list.push(pick(zone, at[i]))
    i = i + 1
  }
  return { days, local: list }
}
api /tokyo (at: Instant, day: GameDay) -> { day: GameDay, start: Instant, next: GameDay, days: i64, past: bool, left: i64, later: Instant } {
  return { day: game_day(at), start: day_start(day), next: day + 1, days: day - game_day(at), past: at < day_start(day), left: day_start(day) - at, later: at + 1d + 2h - 3m + 4s }
}
fn pick(zone: i64, t: Instant) -> LocalTime {
`)
	for i, name := range testZones {
		fmt.Fprintf(&src, "  if zone == %d { return local(t, %q) }\n", i, name)
	}
	src.WriteString("  return local(t, \"UTC\")\n}\n")
	s := startSys(t, src.String())

	call := func(t *testing.T, path string, in, out any) {
		t.Helper()
		body, _ := json.Marshal(in)
		status, got := s.post(t, path, string(body))
		if status != 200 {
			t.Fatalf("%s: %d %.200s", path, status, got)
		}
		if err := json.Unmarshal([]byte(got), out); err != nil {
			t.Fatalf("%v: %.200s", err, got)
		}
	}
	date := func(day int64) string { return time.Unix(day*86400, 0).UTC().Format("2006-01-02") }
	rng := rand.New(rand.NewPCG(5, 6))

	t.Run("暦", func(t *testing.T) {
		const first, last = -719162, 2932896 // 0001-01-01 から 9999-12-31
		var days []int64
		for day := int64(-29220); day < 48000; day++ { // 1890 年から 2101 年は全部の日
			days = append(days, day)
		}
		for range 20000 {
			days = append(days, first+rng.Int64N(last-first+1))
		}
		days = append(days, first, last)
		for len(days) > 0 {
			part := days[:min(2000, len(days))]
			days = days[len(part):]
			var in struct {
				From string   `json:"from"`
				List []string `json:"list"`
			}
			in.From = "1970-01-01"
			for _, d := range part {
				in.List = append(in.List, date(d))
			}
			var out struct {
				Same              []string
				Numbers, Weekdays []int64
			}
			call(t, "/days", in, &out)
			for i, d := range part {
				if out.Same[i] != in.List[i] || out.Numbers[i] != d || out.Weekdays[i] != int64(time.Unix(d*86400, 0).UTC().Weekday()) {
					t.Fatalf("%s: %s %d %d", in.List[i], out.Same[i], out.Numbers[i], out.Weekdays[i])
				}
			}
		}
	})

	for zone, name := range testZones {
		t.Run(name, func(t *testing.T) {
			loc, err := time.LoadLocation(name)
			if err != nil {
				t.Fatal(err)
			}
			// 切り替わりの前後と、ばらばらの時刻と日を調べる。
			var around []int64
			for at := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).In(loc); ; {
				_, end := at.ZoneBounds()
				if end.IsZero() || end.Year() > 2100 {
					break
				}
				if !end.After(at) {
					end = at.Add(25 * time.Hour)
				}
				at = end
				around = append(around, at.UnixMilli())
			}
			rng.Shuffle(len(around), func(i, j int) { around[i], around[j] = around[j], around[i] })
			for _, reset := range []time.Duration{0, 4 * time.Hour, 2*time.Hour + 30*time.Minute, 23*time.Hour + 59*time.Minute} {
				var in struct {
					Zone  int      `json:"zone"`
					Reset int64    `json:"reset"`
					Days  []string `json:"days,omitempty"`
					At    []int64  `json:"at,omitempty"`
				}
				in.Zone, in.Reset = zone, reset.Milliseconds()
				var days []int64
				for _, at := range around[:min(len(around), 300)] {
					for d := int64(-2); d <= 2; d++ {
						days = append(days, at/86400000+d)
					}
				}
				for len(days) < 2000 {
					days = append(days, rng.Int64N(47000))
				}
				for _, d := range days {
					in.Days = append(in.Days, date(d))
				}
				var starts struct{ At []int64 }
				call(t, "/starts", in, &starts)
				for i, d := range days {
					if want := startOf(loc, d, reset); starts.At[i] != want {
						t.Fatalf("%s の %v の始まり: got %v, want %v", date(d), reset, time.UnixMilli(starts.At[i]).In(loc), time.UnixMilli(want).In(loc))
					}
				}

				in.Days = nil
				for _, at := range around[:min(len(around), 100)] {
					in.At = append(in.At, at-1, at, at+1, at-rng.Int64N(86400000), at+rng.Int64N(86400000))
				}
				for i := range 200 {
					in.At = append(in.At, starts.At[i]-1, starts.At[i])
				}
				for len(in.At) < 1000 {
					in.At = append(in.At, rng.Int64N(47000*86400000))
				}
				var got struct {
					Days  []string
					Local []struct{ Year, Month, Day, Hour, Minute, Second, Weekday int }
				}
				call(t, "/in", in, &got)
				for i, ms := range in.At {
					at := time.UnixMilli(ms).In(loc)
					l := got.Local[i]
					if have := [7]int{l.Year, l.Month, l.Day, l.Hour, l.Minute, l.Second, l.Weekday}; have != [7]int{at.Year(), int(at.Month()), at.Day(), at.Hour(), at.Minute(), at.Second(), int(at.Weekday())} {
						t.Fatalf("local(%v) = %v", at, have)
					}
					day := ms/86400000 + 3
					for startOf(loc, day, reset) > ms {
						day--
					}
					if got.Days[i] != date(day) {
						t.Fatalf("%v の日付 (%v 区切り): got %s, want %s", at, reset, got.Days[i], date(day))
					}
				}
			}
		})
	}

	t.Run("計算と読み書き", func(t *testing.T) {
		const body = `{"at":%s,"day":"2027-01-10"}`
		// 2027-01-09 03:59:59.5 (東京) は、まだゲーム内の 1 月 8 日。
		const want = `{"day":"2027-01-08","start":1799521200000,"next":"2027-01-11","days":"2","past":true,"left":"86400","later":1799528223500}`
		for _, at := range []string{"1799434799500", `"1799434799500"`, `"2027-01-09T03:59:59.5+09:00"`, `"2027-01-08T18:59:59.500Z"`, `"2027-01-08T18:59:59.5004Z"`, `"2027-01-08 13:59:59.50-05:00"`} {
			if status, got := s.post(t, "/tokyo", fmt.Sprintf(body, at)); status != 200 || got != want {
				t.Errorf("%s: %d\n got %s\nwant %s", at, status, got, want)
			}
		}
		if _, got := s.post(t, "/tokyo", fmt.Sprintf(body, `"2027-01-09T04:00+09:00"`)); !strings.Contains(got, `"day":"2027-01-09"`) {
			t.Error(got)
		}
		for _, bad := range []string{
			`"2027-01-09T03:59:59"`, `"2027-01-09"`, `"2027-02-29T00:00:00Z"`, `"2027-13-01T00:00:00Z"`, `"2027-01-09T24:00:00Z"`, `"2027-01-09T00:60:00Z"`,
			`"2027-01-09T00:00:60Z"`, `"2027-01-09T00:00:00.Z"`, `"2027-01-09T00:00:00+9:00"`, `"2027-01-09T00:00:00Zx"`, `"2027-01-09T00:00:00+24:00"`,
			`"0000-01-01T00:00:00Z"`, `"0001-01-01T00:00:00+00:01"`, `"9999-12-31T23:59:59-00:01"`, `253402300800000`, `-62135596800001`, `1.5`, `true`, `null`, `""`, `"20a7-01-09T00:00:00Z"`,
			`"2027/01/09T00:00:00Z"`, `"2027-01-09T00:00:00é"`,
		} {
			if status, got := s.post(t, "/tokyo", fmt.Sprintf(body, bad)); status != 400 {
				t.Errorf("%s: %d %s", bad, status, got)
			}
		}
		for _, bad := range []string{`"2027-1-10"`, `"2027-01-32"`, `"2100-02-29"`, `"0000-12-31"`, `"2027-01-100"`, `20270110`, `"２０２７-"`, `""`, `"2027-00-10"`, `"2027-01-00"`, `"-027-01-01"`} {
			if status, got := s.post(t, "/tokyo", `{"at":0,"day":`+bad+`}`); status != 400 {
				t.Errorf("%s: %d %s", bad, status, got)
			}
		}
		// 範囲の外に出る計算は、おかしな日付を返さずに止まる。
		if status, got := s.post(t, "/tokyo", `{"at":0,"day":"9999-12-31"}`); status != 500 {
			t.Errorf("9999-12-31 の次の日: %d %s", status, got)
		}
	})
}

// DB の列、ログ、リクエストの途中で変わらない now() を確かめる。
func TestTimeInDB(t *testing.T) {
	t.Parallel()
	const src = `
config { game_day { zone: "Asia/Tokyo", reset: 04:00 } }
table Visit { id: i64 key, day: GameDay key, at: Instant }
table Row { id: i64 key, n: i32 }
event Visited { at: Instant, day: GameDay, list: [Instant; ..2] }
api /ping () { }
api /visit (id: i64, day: GameDay, at: Instant) {
  Visit.insert({ id, day, at }) else fail Already
  log Visited { at, day, list: [at, now()] }
}
api /visits (id: i64, days: [GameDay; ..3]) -> { visits: [Visit; ..3] } {
  return { visits: Visit.get_all(id, days) }
}
api /get (id: i64, day: GameDay) -> { visit: Visit } {
  let mut visit = Visit.lock(id, day) else fail NoVisit
  visit.at = visit.at + 1
  return { visit }
}
api /wait (id: i64) -> { before: Instant, after: Instant, today: GameDay } {
  let before = now()
  let row = Row.lock(id) else fail NoRow
  return { before, after: now(), today: today() }
}`
	db := newDatabase(t, src)
	s := startBinary(t, build(t, src), db.env()...)
	db.sql(t, "INSERT INTO `Row` VALUES (1, 0)")

	if status, got := s.post(t, "/visit", `{"id":1,"day":"2027-01-01","at":"2026-12-31T19:00:00.123Z"}`); status != 200 || got != `{}` {
		t.Errorf("%d %s", status, got)
	}
	if status, got := s.post(t, "/visit", `{"id":1,"day":"1969-12-31","at":-1}`); status != 200 || got != `{}` {
		t.Errorf("%d %s", status, got)
	}
	if status, got := s.post(t, "/visits", `{"id":1,"days":["2027-01-01","2027-01-02","1969-12-31"]}`); status != 200 || got != `{"visits":[{"id":"1","day":"1969-12-31","at":-1},{"id":"1","day":"2027-01-01","at":1798743600123}]}` {
		t.Errorf("%d %s", status, got)
	}
	if status, got := s.post(t, "/get", `{"id":1,"day":"2027-01-01"}`); status != 200 || got != `{"visit":{"id":"1","day":"2027-01-01","at":1798743601123}}` {
		t.Errorf("%d %s", status, got)
	}
	if got := strings.Join(strings.Fields(db.sql(t, "SELECT * FROM Visit ORDER BY day")), " "); !strings.Contains(got, "1 1969-12-31 1969-12-31 23:59:59.999 1 2027-01-01 2026-12-31 19:00:01.123") {
		t.Errorf("DB の中身: %s", got)
	}
	if out := s.stdout(t); !strings.Contains(out, `"data":{"at":"2026-12-31T19:00:00.123Z","day":"2027-01-01","list":["2026-12-31T19:00:00.123Z","20`) {
		t.Errorf("ログ: %s", out)
	}

	// 行を 1 秒待っても、now() は始めた時刻のまま。その間に別のリクエストが来ても変わらない。
	done := make(chan error, 1)
	go func() {
		_, err := db.Exec(db.name, "BEGIN; SELECT * FROM `Row` WHERE id = 1 FOR UPDATE; SELECT SLEEP(1.5); COMMIT")
		done <- err
	}()
	time.Sleep(500 * time.Millisecond)
	stop := make(chan bool)
	var others sync.WaitGroup
	others.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				s.post(t, "/get", `{"id":9,"day":"2027-01-01"}`)
			}
		}
	})
	start := time.Now()
	_, got := s.post(t, "/wait", `{"id":1}`)
	took := time.Since(start)
	close(stop)
	others.Wait() // サーバーを片付ける前に、送りかけを終わらせる
	var out struct {
		Before, After int64
		Today         string
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatal(err, got)
	}
	if out.Before != out.After || took < 300*time.Millisecond || time.UnixMilli(out.Before).Sub(start).Abs() > 250*time.Millisecond {
		t.Errorf("now() が変わりました: %s (%v 待ち、開始 %d)", got, took, start.UnixMilli())
	}
	if want := time.UnixMilli(out.Before).UTC().Add(5 * time.Hour).Format("2006-01-02"); out.Today != want {
		t.Errorf("today() = %s, want %s", out.Today, want)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// 作った順に大きくなり、作った時刻が入っている。
func TestTimeID(t *testing.T) {
	t.Parallel()
	needDocker(t)
	s := startServer(t, `api /ids () -> { ids: [i64; ..1000], now: Instant } {
  let mut ids: [i64; ..1000] = []
  for _ in 0..1000 { ids.push(new_time_id()) }
  return { ids, now: now() }
}`)
	last := int64(0)
	for range 20 {
		_, body := s.post(t, "/ids", `{}`)
		var out struct {
			IDs []string
			Now int64
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.IDs) != 1000 {
			t.Fatal(err, body)
		}
		for i, text := range out.IDs {
			id, err := strconv.ParseInt(text, 10, 64)
			if err != nil || id <= last {
				t.Fatalf("%d 個目: %s は %d より大きくありません", i, text, last)
			}
			last = id
			if made := id>>21 + 1577836800000; made < out.Now || made > out.Now+5 {
				t.Fatalf("時刻が違います: %d と %d", made, out.Now)
			}
		}
	}
}
