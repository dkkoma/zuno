package main

import (
	"strings"
	"testing"
	"time"
)

// 古い冪等レコードは、少しずつ裏で消える。新しいものは残り、その間もリクエストに答える。
func TestClean(t *testing.T) {
	t.Parallel()
	db := newDatabase(t, dbSource)
	db.sql(t, `SET SESSION cte_max_recursion_depth = 10000;
INSERT INTO zuno_idempotency (player_id, idem_key, request, response, log, created_at)
  WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3500)
  SELECT 1, CONCAT('old', i), REPEAT('x', 32), '{}', '', NOW() - INTERVAL 73 HOUR FROM n;
INSERT INTO zuno_idempotency (player_id, idem_key, request, response, log, created_at)
  VALUES (1, 'recent', REPEAT('x', 32), '{}', '', NOW() - INTERVAL 71 HOUR)`)
	s := startDB(t, db, "MYSQL_CONNECTIONS=1")
	s.post(t, "/join", `{"id":1,"name":"a","vip":false,"total":0}`)
	const want = `{"gems":999997}`
	stop := time.Now().Add(10 * time.Second)
	for {
		if status, out := s.as(t, 1, "now", "/buy", `{"item_id":1}`); status != 200 || out != want {
			t.Fatalf("%d %s", status, out)
		}
		got := db.sql(t, "SELECT CAST(idem_key AS CHAR) FROM zuno_idempotency ORDER BY idem_key LIMIT 3")
		if got == "now\nrecent" {
			break
		}
		if time.Now().After(stop) {
			t.Fatalf("消えません: %s", got)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if prog, err := compileSource("a.zn", "config { idempotent { keep: 2h } }\n"+dbSource, false); err != nil || !strings.Contains(prog.asm, "7200") {
		t.Error("keep の時間が使われていません", err)
	}
	if _, err := compileSource("a.zn", "config { idempotent { keep: 30s } }\n"+dbSource, false); err == nil || !strings.Contains(err.Error(), "1m から") {
		t.Error(err)
	}
}
