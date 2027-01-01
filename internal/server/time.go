package server

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // どの機械でコンパイルしても、同じ時差の表を使うため

	"zuno/internal/syntax"
)

// zone は、タイムゾーン name の番号を返す。初めてなら表に加える。
func (g *generator) zone(pos syntax.Pos, name string) (int, error) {
	for i, have := range g.zones {
		if have == name {
			return i, nil
		}
	}
	if _, err := time.LoadLocation(name); err != nil || name == "" || name == "Local" {
		return 0, syntax.Errorf(pos, "タイムゾーン %q はありません。\"Asia/Tokyo\" のように書きます", name)
	}
	g.zones = append(g.zones, name)
	return len(g.zones) - 1, nil
}

// times は、日付とタイムゾーンを使う関数を作る。使っていなければ、何も加えない。
func (g *generator) times() error {
	// local(t, "Asia/Tokyo") の名前を、表の番号に置き換える。
	var failed error
	needs := map[string]bool{"game_day": true, "day_start": true, "today": true}
	for _, fn := range g.file.Funcs {
		delete(needs, fn.Name) // 自分で定義していれば、そちらを使う
	}
	if c := g.file.Config; c != nil && c.Zone != "" {
		needs = nil
	}
	visit := func(call *syntax.Call) {
		if needs[call.Name] && !call.Method && failed == nil {
			failed = syntax.Errorf(call.Pos, "%s を使うには、config { game_day { zone: \"Asia/Tokyo\", reset: 04:00 } } のような設定が必要です", call.Name)
		}
		if call.Name != "local" || call.Method || len(call.Args) != 2 || failed != nil {
			return
		}
		name, ok := call.Args[1].(*syntax.StringLit)
		if !ok {
			failed = syntax.Errorf(call.Args[1].Position(), "タイムゾーンは \"Asia/Tokyo\" のように直接書きます")
			return
		}
		i, err := g.zone(name.Pos, name.Value)
		failed = err
		call.Args[1] = &syntax.IntLit{Typed: syntax.Typed{Pos: name.Pos}, Value: int64(i)}
	}
	for _, fn := range g.file.Funcs {
		syntax.EachCall(fn.Body, visit)
	}
	for _, api := range g.file.APIs {
		syntax.EachCall(api.Body, visit)
	}
	if failed != nil {
		return failed
	}

	if g.file.Calls["local"] {
		g.p("fn local(t: Instant, zone: i64) -> LocalTime {")
		g.p("  let clock = rt_ms(t) + rt_offset(zone, t)")
		g.p("  let day = rt_floor_div(clock, RT_DAY_MS)")
		g.p("  let rest = (clock - day * RT_DAY_MS) / 1000")
		g.p("  let p = rt_scratch + 64")
		g.p("  rt_put_date(p, day)")
		g.p("  let mut v: LocalTime = uninit()")
		g.p("  v.year = rt_read_2digits(p) * 100 + rt_read_2digits(p + 2)")
		g.p("  v.month = rt_read_2digits(p + 5)")
		g.p("  v.day = rt_read_2digits(p + 8)")
		g.p("  v.hour = rest / 3600")
		g.p("  v.minute = rest / 60 %% 60")
		g.p("  v.second = rest %% 60")
		g.p("  v.weekday = weekday(day)")
		g.p("  return v")
		g.p("}")
	}
	if c := g.file.Config; c != nil && c.Zone != "" {
		i, err := g.zone(c.ZonePos, c.Zone)
		if err != nil {
			return err
		}
		g.p("fn game_day(t: Instant) -> GameDay { return rt_zone_day(%d, t, %d) }", i, c.Reset*1000)
		g.p("fn day_start(day: GameDay) -> Instant { return rt_zone_start(%d, day, %d) }", i, c.Reset*1000)
		g.p("fn today() -> GameDay { return game_day(now()) }")
	}

	g.p("fn rt_zone_count() -> i64 { return %d }", len(g.zones))
	g.p("fn rt_zone_text(i: i64) -> str {")
	for i, name := range g.zones {
		g.p("  if i == %d { return %q }", i, zoneText(name))
	}
	g.p("  return \"\"")
	g.p("}")
	return nil
}

// zoneText は、時差の表を「開始,時差;」の並びで返す。単位はミリ秒。
// 1970 年から 2100 年まで。その後は、最後の時差が続くものとする。
func zoneText(name string) string {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err) // zone で確かめてある
	}
	var out strings.Builder
	t := time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).In(loc)
	_, last := t.Zone()
	fmt.Fprintf(&out, "%d,%d;", int64(-1<<62), last*1000)
	for {
		_, end := t.ZoneBounds()
		if end.IsZero() || end.Year() > 2100 {
			return out.String()
		}
		if !end.After(t) { // うるう年の 12 月 31 日には、同じ時刻が返ることがある
			end = t.AddDate(0, 0, 1)
		}
		t = end
		// 時差の変わらない区切り (年の変わり目など) は書かない。
		if _, offset := t.Zone(); offset != last {
			start, _ := t.ZoneBounds()
			fmt.Fprintf(&out, "%d,%d;", start.UnixMilli(), offset*1000)
			last = offset
		}
	}
}

var localTime = &syntax.Struct{Name: "LocalTime"}

func init() {
	for _, name := range []string{"year", "month", "day", "hour", "minute", "second", "weekday"} {
		localTime.Fields = append(localTime.Fields, &syntax.Field{Name: name, Expr: &syntax.TypeExpr{Name: "i32"}})
	}
}
