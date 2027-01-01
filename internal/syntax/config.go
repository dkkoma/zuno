package syntax

import "strconv"

// config は「config { game_day { zone: "Asia/Tokyo", reset: 04:00 } client { min_version: 1.4.0 } }」の
// { から後を読む。
func (p *parser) config(c *Config) error {
	if _, err := p.expect("{"); err != nil {
		return err
	}
	return p.list("}", func() error {
		group, err := p.expect(tokIdent)
		if err != nil {
			return err
		}
		if _, err := p.expect("{"); err != nil {
			return err
		}
		given := map[string]bool{}
		err = p.list("}", func() error {
			name, err := p.expect(tokIdent)
			if err != nil {
				return err
			}
			if _, err := p.expect(":"); err != nil {
				return err
			}
			given[name.text] = true
			switch group.text + "." + name.text {
			case "game_day.zone":
				zone, err := p.expect(tokString)
				c.Zone, c.ZonePos = zone.text, zone.pos
				return err
			case "game_day.reset":
				pos := p.cur().pos
				parts, err := p.numbers(":", 2)
				if err != nil || parts[0] > 23 || parts[1] > 59 {
					return Errorf(pos, "日付が変わる時刻は 04:00 のように書きます")
				}
				c.Reset = parts[0]*3600 + parts[1]*60
				return nil
			case "client.min_version":
				pos := p.cur().pos
				parts, err := p.numbers(".", 3)
				if err != nil || parts[0] > 65535 || parts[1] > 65535 || parts[2] > 65535 {
					return Errorf(pos, "版は 1.4.0 のように書きます")
				}
				c.MinVersion = parts[0]<<32 | parts[1]<<16 | parts[2]
				return nil
			case "idempotent.keep":
				pos := p.cur().pos
				keep, err := p.expect(tokInt)
				if err != nil {
					return err
				}
				if c.Keep, err = strconv.ParseInt(keep.text, 10, 64); err != nil || c.Keep < 60 || c.Keep > 366*86400 {
					return Errorf(pos, "取っておく期間は 3d のように書きます。1m から 366d までです")
				}
				return nil
			}
			return Errorf(name.pos, "config に %s の %s という設定はありません", group.text, name.text)
		})
		if err == nil && group.text == "game_day" && !(given["zone"] && given["reset"]) {
			err = Errorf(group.pos, "game_day には zone と reset の両方が必要です")
		}
		return err
	})
}

// numbers は、sep で区切られた n 個の整数を読む。
func (p *parser) numbers(sep tokenKind, n int) ([]int64, error) {
	var list []int64
	for i := range n {
		if i > 0 {
			if _, err := p.expect(sep); err != nil {
				return nil, err
			}
		}
		tok, err := p.expect(tokInt)
		if err != nil {
			return nil, err
		}
		v, err := strconv.ParseInt(tok.text, 10, 64)
		if err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, nil
}
