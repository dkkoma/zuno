package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"zuno/internal/toolchain"
)

// 見本のプレゼントボックスが、書いてあるとおりに動く。
func TestMail(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../examples/mail.zn")
	if err != nil {
		t.Fatal(err)
	}
	db := newDatabase(t, string(src))
	prog, err := compileSource("mail.zn", string(src), false)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "app")
	if err := toolchain.Link(prog.asm, bin); err != nil {
		t.Fatal(err)
	}
	s := startBinary(t, bin, db.env("MYSQL_CONNECTIONS=2")...)

	tokens := map[string]string{}
	call := func(who, key, path, body string) string {
		t.Helper()
		head := ""
		if who != "" {
			head = "Authorization: Bearer " + tokens[who] + "\r\n"
		}
		if key != "" {
			head += "Idempotency-Key: " + key + "\r\n"
		}
		out, _ := s.raw(t, fmt.Sprintf("POST %s HTTP/1.1\r\n%sConnection: close\r\nContent-Length: %d\r\n\r\n%s", path, head, len(body), body))
		_, reply, _ := strings.Cut(out, "\r\n\r\n")
		return reply
	}
	check := func(what, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s: got %.300s, want %.300s", what, got, want)
		}
	}
	for _, who := range []string{"a", "b"} {
		tokens[who] = regexp.MustCompile(`"token":"(.*?)"`).FindStringSubmatch(call("", "", "/join", `{"name":"`+who+`"}`))[1]
	}
	check("同じ名前", call("", "", "/join", `{"name":"a"}`), `{"error":"NameTaken"}`)
	check("送る", call("a", "1", "/mail/send", `{"to":"b","title":"どうぞ","gems":60}`), `{}`)
	check("再送", call("a", "1", "/mail/send", `{"to":"b","title":"どうぞ","gems":60}`), `{}`)
	check("足りない", call("a", "2", "/mail/send", `{"to":"b","title":"もっと","gems":41}`), `{"error":"NotEnoughGems"}`)
	check("相手がいない", call("a", "3", "/mail/send", `{"to":"c","title":""}`), `{"error":"UnknownPlayer"}`)
	check("多すぎる", call("a", "4", "/mail/send", `{"to":"b","title":"","gems":1001}`), `{"error":"BadRequest"}`)
	for i := range 24 {
		check("手紙だけ", call("a", fmt.Sprint("t", i), "/mail/send", fmt.Sprintf(`{"to":"b","title":"%d"}`, i)), `{}`)
	}

	titles := func(reply string) (list []string, last string) {
		for _, m := range regexp.MustCompile(`"mail_id":"(\d+)","title":"(.*?)"`).FindAllStringSubmatch(reply, -1) {
			list, last = append(list, m[2]), m[1]
		}
		return
	}
	first, last := titles(call("b", "", "/mail/list", `{}`))
	next, gift := titles(call("b", "", "/mail/list", `{"before":"`+last+`"}`))
	check("新しい順", strings.Join(append(first, next...), " "), "23 22 21 20 19 18 17 16 15 14 13 12 11 10 9 8 7 6 5 4 3 2 1 0 どうぞ")
	open := `{"mail_id":"` + gift + `"}`
	check("開ける", call("b", "1", "/mail/open", open), `{"gems":160}`)
	check("もう一度", call("b", "2", "/mail/open", open), `{"error":"AlreadyOpened"}`)
	check("贈り物がない", call("b", "3", "/mail/open", `{"mail_id":"`+last+`"}`), `{"error":"NoGift"}`)
	check("他人の手紙", call("a", "5", "/mail/open", open), `{"error":"UnknownMail"}`)
	db.sql(t, "UPDATE Mail SET opened = NULL, expires = '2020-01-01' WHERE mail_id = "+gift)
	check("期限切れ", call("b", "6", "/mail/open", open), `{"error":"Expired"}`)
	check("消す", call("b", "", "/mail/delete", open), `{}`)
	check("退会", call("b", "", "/leave", `{}`), `{}`)
	check("残った行", db.sql(t, "SELECT (SELECT COUNT(*) FROM Mail), GROUP_CONCAT(name), SUM(gems) FROM Player"), "0\ta\t40")
}
