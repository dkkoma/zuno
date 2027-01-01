package main

import (
	"fmt"
	"strings"

	"zuno/internal/check"
)

// maxResponse は、応答の大きさの上限。server.zn の RT_MAX_RESPONSE と同じ。
const maxResponse = 262144

// costTable は、api ごとの仕事の量の上限を表にする。
func costTable(costs []check.Cost) string {
	if len(costs) == 0 {
		return "api がありません\n"
	}
	rows := [][]string{{"api", "往復", "読む行", "書く行", "応答 (バイト)"}}
	var notes []string
	texts := false
	for _, c := range costs {
		size := count(c.Bytes)
		if c.Texts > 0 {
			size += " + 文字列 " + count(c.Texts) + " 個"
			texts = true
		}
		rows = append(rows, []string{c.API.Path, count(c.Trips), count(c.Reads), count(c.Writes), size})
		for _, why := range c.Why {
			notes = append(notes, c.API.Path+" "+why)
		}
		if c.Bytes > maxResponse {
			notes = append(notes, fmt.Sprintf("%s 応答が %d バイトを超えることがあり、超えると 500 になります。リストの上限か、文字数の上限を減らします", c.API.Path, maxResponse))
		}
	}
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], width(cell))
		}
	}
	var out strings.Builder
	out.WriteString("リクエスト 1 つが成功したときの上限\n\n")
	for _, row := range rows {
		for i, cell := range row {
			space := strings.Repeat(" ", widths[i]-width(cell))
			switch i {
			case 0:
				out.WriteString(cell + space)
			case len(row) - 1:
				out.WriteString("  " + cell)
			default:
				out.WriteString("  " + space + cell)
			}
		}
		out.WriteString("\n")
	}
	if texts {
		out.WriteString("\n「+ 文字列」は、型から長さが決まらない文字列。その中身の分だけ、応答が大きくなる\n")
	}
	if notes != nil {
		out.WriteString("\n" + strings.Join(notes, "\n") + "\n")
	}
	return out.String()
}

func count(n int64) string {
	if n == check.Unknown {
		return "?"
	}
	return fmt.Sprint(n)
}

// width は、等幅の画面での幅。日本語は 2 文字分。
func width(s string) int {
	n := 0
	for _, r := range s {
		if n++; r > 0x7f {
			n++
		}
	}
	return n
}
