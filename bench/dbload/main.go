//go:build linux

// dbload は、MySQL を使う API の速さを比べる。サーバーを CPU 1 個に固定して起動し、
// 1 接続に 1 人のプレイヤーが、返事を待ってはすぐ次を送る。
//
//	dbload [-t 秒] [-n 周] [-c 接続数] [-db MySQL の接続数] サーバー...
//
// 名前=パス の形なら、結果にその名前を出す。
package main

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"zuno/bench/goapi"
	"zuno/bench/pmu"
)

var (
	seconds = flag.Float64("t", 2, "1 回の計測時間 (秒)")
	rounds  = flag.Int("n", 3, "繰り返す回数")
	conns   = flag.Int("c", 64, "接続数")
	dbConns = flag.Int("db", 16, "MySQL の接続数")
	apis    = flag.String("api", "draw,draw10,home", "測る API")
)

const tokenKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

func check(err error) {
	if err != nil {
		panic(err)
	}
}

var bodies = map[string][2]string{
	"draw":   {"/gacha/draw", `{"banner_id":1,"count":1}`},
	"draw10": {"/gacha/draw", `{"banner_id":1,"count":10}`},
	"home":   {"/home", `{}`},
}

type result struct {
	rps, user, sys, mysql, p50, p99 float64
	pmu                             pmu.Values // 1 リクエストあたり。読めないものは -1
}

func main() {
	flag.Parse()
	key, err := hex.DecodeString(tokenKey)
	check(err)
	sock := os.Getenv("MYSQL_HOST")
	mock := os.Getenv("MOCK") != "" // bench/mockdb が相手
	db, err := net.Dial("unix", sock)
	check(err)
	check(goapi.Login(db, "zuno", "zuno", "zuno"))
	reset := func() {
		if mock {
			return
		}
		var players, items []string
		for i := range *conns {
			players = append(players, fmt.Sprintf("(%d,'勇者%d',2000000000)", player(i), i))
			for k := 1; k <= 4; k++ {
				items = append(items, fmt.Sprintf("(%d,%d,1)", player(i), k))
			}
		}
		check(goapi.Exec(db, "RESET BINARY LOGS AND GTIDS", "TRUNCATE TABLE Player", "TRUNCATE TABLE PlayerItem", "TRUNCATE TABLE zuno_idempotency",
			"INSERT INTO Player VALUES "+strings.Join(players, ","), "INSERT INTO PlayerItem VALUES "+strings.Join(items, ",")))
	}
	mysqld := findMySQL()
	names := strings.Split(*apis, ",")
	results := map[string][]result{}
	memory := map[string]int{}
	servers := flag.Args()
	for round := range *rounds {
		for i := range servers {
			server := servers[(i+round)%len(servers)]
			reset()
			_, path, ok := strings.Cut(server, "=")
			if !ok {
				path = server
			}
			cmd := exec.Command("taskset", "-c", "0", path)
			cmd.Env = append(os.Environ(), "PORT=9000", "GOMAXPROCS=1", "TOKEN_KEYS=1:"+tokenKey, "MYSQL_USER=zuno", "MYSQL_PASSWORD=zuno",
				"MYSQL_DATABASE=zuno", "MYSQL_CONNECTIONS="+strconv.Itoa(*dbConns))
			logs, err := cmd.StdoutPipe()
			check(err)
			cmd.Stderr = os.Stderr
			check(cmd.Start())
			go io.Copy(io.Discard, logs)
			for begin := time.Now(); ; time.Sleep(time.Millisecond) {
				if c, err := net.Dial("tcp", "127.0.0.1:9000"); err == nil {
					c.Close()
					break
				}
				if time.Since(begin) > 5*time.Second {
					cmd.Process.Kill()
					panic(path + " が起動しません")
				}
			}
			for _, name := range names {
				run(cmd.Process.Pid, mysqld, name, key, 0.3) // 慣らし
				results[server+" "+name] = append(results[server+" "+name], run(cmd.Process.Pid, mysqld, name, key, *seconds))
			}
			memory[server] = max(memory[server], rss(cmd.Process.Pid))
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	for _, name := range names {
		fmt.Printf("\n%s (%d 接続、MySQL %d 本)\n%-14s %8s %12s %12s %12s %8s %8s %10s   %s\n", name, *conns, *dbConns, "", "req/s", "user us/req", "kernel us/req", "MySQL us/req", "p50 us", "p99 us", "最大 RSS", "req/s の幅")
		for _, server := range servers {
			rs := results[server+" "+name]
			m := func(f func(result) float64) float64 {
				var v []float64
				for _, r := range rs {
					v = append(v, f(r))
				}
				slices.Sort(v)
				return (v[len(v)/2] + v[(len(v)-1)/2]) / 2
			}
			label, _, _ := strings.Cut(filepath.Base(server), "=")
			if a, _, ok := strings.Cut(server, "="); ok {
				label = a
			}
			fmt.Printf("%-14s %8.0f %12.2f %12.2f %12.1f %8.0f %8.0f %7d KiB   %.0f - %.0f\n", label, m(func(r result) float64 { return r.rps }),
				m(func(r result) float64 { return r.user }), m(func(r result) float64 { return r.sys }), m(func(r result) float64 { return r.mysql }),
				m(func(r result) float64 { return r.p50 }), m(func(r result) float64 { return r.p99 }), memory[server],
				slices.MinFunc(rs, byRPS).rps, slices.MaxFunc(rs, byRPS).rps)
			var v pmu.Values
			for i := range v {
				v[i] = m(func(r result) float64 { return r.pmu[i] })
			}
			if line := v.Line(); line != "" {
				fmt.Println("  " + line)
			}
		}
	}
}

func byRPS(a, b result) int { return cmp.Compare(a.rps, b.rps) }

func player(i int) int64 { return 7000000000000000000 + int64(i)*12345678901 }

func run(pid, mysqld int, name string, key []byte, seconds float64) result {
	path, body := bodies[name][0], bodies[name][1]
	lat := make([][]float64, *conns)
	var wg sync.WaitGroup
	unique := strconv.FormatInt(time.Now().UnixNano(), 36)
	open := make([]net.Conn, *conns)
	for i := range open {
		c, err := net.Dial("tcp", "127.0.0.1:9000")
		check(err)
		open[i] = c
	}
	counters, _ := pmu.Open(pid)
	defer counters.Close()
	u0, s0 := cpu(pid)
	m0, n0 := cpu(mysqld)
	begin := time.Now()
	deadline := begin.Add(time.Duration(seconds * float64(time.Second)))
	for i, c := range open {
		head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: game.example.com\r\nUser-Agent: GodotEngine/4.4 (Android)\r\nAccept: */*\r\nContent-Type: application/json\r\nX-Forwarded-For: 203.0.113.10\r\nX-Forwarded-Proto: https\r\nX-Cloud-Trace-Context: 105445aa7843bc8bf206b12000100000/1\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\nIdempotency-Key: ",
			path, goapi.Token(key, 1, player(i)), len(body))
		wg.Go(func() {
			defer c.Close()
			buf := make([]byte, 1<<15)
			req := make([]byte, 0, 1024)
			n := 0
			for now := time.Now(); now.Before(deadline); n++ {
				req = append(req[:0], head...)
				req = append(append(append(req, unique...), '-'), strconv.Itoa(n)...)
				req = append(append(req, "\r\n\r\n"...), body...)
				_, err := c.Write(req)
				check(err)
				got := 0
				for {
					k, err := c.Read(buf[got:])
					check(err)
					got += k
					if h := bytes.Index(buf[:got], []byte("\r\n\r\n")); h >= 0 {
						if !bytes.HasPrefix(buf, []byte("HTTP/1.1 200")) {
							panic(fmt.Sprintf("想定外のレスポンス: %q", buf[:got]))
						}
						_, after, _ := bytes.Cut(buf[:h+2], []byte("Content-Length:"))
						line, _, _ := bytes.Cut(after, []byte("\r"))
						size, err := strconv.Atoi(string(bytes.TrimSpace(line)))
						check(err)
						if got == h+4+size {
							break
						}
					}
				}
				next := time.Now()
				lat[i] = append(lat[i], float64(next.Sub(now).Nanoseconds())/1000)
				now = next
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(begin).Seconds()
	u1, s1 := cpu(pid)
	inside := counters.Read()
	m1, n1 := cpu(mysqld)
	all := slices.Concat(lat...)
	slices.Sort(all)
	n := float64(len(all))
	at := func(q float64) float64 { return all[int(q*n)] }
	return result{n / elapsed, (u1 - u0) / n * 1e6, (s1 - s0) / n * 1e6, (m1 - m0 + n1 - n0) / n * 1e6, at(0.5), at(0.99), inside.Per(n)}
}

func findMySQL() int {
	files, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, f := range files {
		if b, _ := os.ReadFile(f); slices.Contains([]string{"mysqld", "mockdb"}, strings.TrimSpace(string(b))) {
			n, _ := strconv.Atoi(strings.Split(f, "/")[2])
			return n
		}
	}
	panic("mysqld が見つかりません")
}

// cpu は、プロセスが使った CPU 時間 (秒) を、自分の計算とカーネルに分けて返す。
func cpu(pid int) (user, sys float64) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	check(err)
	f := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+2:]))
	u, _ := strconv.Atoi(f[11])
	s, _ := strconv.Atoi(f[12])
	return float64(u) / 100, float64(s) / 100
}

func rss(pid int) int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	check(err)
	_, after, _ := strings.Cut(string(data), "VmHWM:")
	n, _ := strconv.Atoi(strings.Fields(after)[0])
	return n
}
