//go:build linux

// load は、サーバーを CPU 1 個に固定して起動し、負荷をかけて測る。
//
//	load [-t 秒] [-n 周] サーバー...
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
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
	"syscall"
	"time"

	"zuno/bench/pmu"
)

const conns = 64

var (
	seconds = flag.Float64("t", 1.5, "1 回の計測時間 (秒)")
	rounds  = flag.Int("n", 3, "繰り返す回数")
	idle    = flag.Int("idle", 5000, "メモリを測るときの、待っているだけの接続数")
)

type workload struct{ name, body, want string }

const tokenKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

// token は、1 時間使えるトークンを作る。
func token() string {
	b := binary.LittleEndian.AppendUint64(nil, uint64(time.Now().Unix()+3600)<<8|1)
	b = binary.LittleEndian.AppendUint64(b, 12345678901)
	key, err := hex.DecodeString(tokenKey)
	check(err)
	mac := hmac.New(sha256.New, key)
	mac.Write(b)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(b))
}

func workloads() []workload {
	var in, out []string
	total := 0
	for i := range 10 {
		id := 9007199254740993 + i
		in = append(in, fmt.Sprintf(`{"id":"%d","name":"伝説の剣 No.%d","count":%d,"rare":%t}`, id, i, i*7, i%3 == 0))
		out = append(out, fmt.Sprintf(`{"id":"%d","name":"伝説の剣 No.%d","count":%d,"rare":%t}`, id, i, i*14, i%3 == 0))
		total += i * 14
	}
	return []workload{
		{"/add", `{"a":"12345678901","b":"987654321"}`, `{"sum":"13333333222"}`},
		{"/items", `{"items":[` + strings.Join(in, ",") + `]}`, fmt.Sprintf(`{"items":[%s],"total":"%d"}`, strings.Join(out, ","), total)},
		{"/play", `{"stage":12,"score":"123456","combo":34}`, `{"stage":12,"total":"126856"}`},
	}
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

type result struct {
	rps, user, sys, p50, p99, p999 float64
	pmu                            pmu.Values // 1 リクエストあたり。読めないマシンでは 0
}

func main() {
	flag.Parse()
	loads := workloads()
	results := map[string][]result{}
	memory := map[string][3]int{}
	starts := map[string][]float64{}
	servers := flag.Args()
	for round := range *rounds {
		for i := range servers {
			path := servers[(i+round)%len(servers)] // 順番による有利不利をなくす
			cmd := exec.Command("taskset", "-c", "0", path)
			cmd.Env = append(os.Environ(), "PORT=9000", "GOMAXPROCS=1", "TOKEN_KEYS=1:"+tokenKey)
			logs, err := cmd.StdoutPipe() // 分析ログは、読み捨てる相手につなぐ
			check(err)
			cmd.Stderr = os.Stderr
			begin := time.Now()
			check(cmd.Start())
			go io.Copy(io.Discard, logs)
			for {
				if c, err := net.Dial("tcp", "127.0.0.1:9000"); err == nil {
					c.Close()
					break
				}
				if time.Since(begin) > 5*time.Second {
					cmd.Process.Kill()
					panic(path + " が起動しません")
				}
				time.Sleep(200 * time.Microsecond)
			}
			starts[path] = append(starts[path], time.Since(begin).Seconds()*1000)
			var mem [3]int
			mem[0] = rss(cmd.Process.Pid)
			for _, w := range loads {
				key := path + " " + w.name
				results[key] = append(results[key], run(cmd.Process.Pid, w))
			}
			mem[1] = rss(cmd.Process.Pid)
			if round == 0 {
				mem[2] = withIdle(cmd.Process.Pid, loads[0])
				memory[path] = mem
			}
			cmd.Process.Kill()
			cmd.Wait()
		}
	}

	for _, w := range loads {
		fmt.Printf("\n%s (リクエスト %d バイト、レスポンス %d バイト、%d 接続)\n", w.name, len(w.body), len(w.want), conns)
		fmt.Printf("%-12s %10s %14s %14s %8s %8s %8s\n", "", "req/s", "user us/req", "kernel us/req", "p50 us", "p99 us", "p999 us")
		for _, path := range servers {
			rs := results[path+" "+w.name]
			m := func(f func(result) float64) float64 {
				var v []float64
				for _, r := range rs {
					v = append(v, f(r))
				}
				slices.Sort(v)
				return v[len(v)/2]
			}
			fmt.Printf("%-12s %10.0f %14.2f %14.2f %8.0f %8.0f %8.0f\n", filepath.Base(path),
				m(func(r result) float64 { return r.rps }), m(func(r result) float64 { return r.user }), m(func(r result) float64 { return r.sys }),
				m(func(r result) float64 { return r.p50 }), m(func(r result) float64 { return r.p99 }), m(func(r result) float64 { return r.p999 }))
			var v pmu.Values
			for i := range v {
				v[i] = m(func(r result) float64 { return r.pmu[i] })
			}
			if v[0] > 0 {
				fmt.Printf("  %s\n", v.Line())
			}
		}
	}
	fmt.Printf("\nメモリ (RSS, KiB)\n%-12s %10s %10s %16s %12s\n", "", "起動直後", "負荷の後", fmt.Sprintf("+%d 接続", *idle), "起動 ms")
	for _, path := range servers {
		m := memory[path]
		slices.Sort(starts[path])
		fmt.Printf("%-12s %10d %10d %16d %12.1f\n", filepath.Base(path), m[0], m[1], m[2], starts[path][len(starts[path])/2])
	}
}

func request(w workload) []byte {
	auth := ""
	if w.name == "/play" {
		auth = "Authorization: Bearer " + token() + "\r\n"
	}
	return fmt.Appendf(nil, "POST %s HTTP/1.1\r\nHost: game.example.com\r\nUser-Agent: GodotEngine/4.4 (Android)\r\nAccept: */*\r\nContent-Type: application/json\r\nX-Forwarded-For: 203.0.113.10\r\nX-Forwarded-Proto: https\r\nX-Cloud-Trace-Context: 105445aa7843bc8bf206b12000100000/1\r\n%sContent-Length: %d\r\n\r\n%s", w.name, auth, len(w.body), w.body)
}

func run(pid int, w workload) result {
	req := request(w)
	lat := make([][]float64, conns)
	var wg sync.WaitGroup
	open := make([]net.Conn, conns)
	for i := range open {
		c, err := net.Dial("tcp", "127.0.0.1:9000")
		check(err)
		open[i] = c
	}
	counters, _ := pmu.Open(pid)
	defer counters.Close()
	u0, s0 := cpu(pid)
	begin := time.Now()
	deadline := begin.Add(time.Duration(*seconds * float64(time.Second)))
	for i, c := range open {
		wg.Go(func() {
			defer c.Close()
			buf := make([]byte, 1<<14)
			size := 0
			for now := time.Now(); now.Before(deadline); {
				_, err := c.Write(req)
				check(err)
				if size == 0 { // 最初の 1 回で中身を確かめ、以後は長さだけを見る
					n, err := c.Read(buf)
					check(err)
					if !strings.HasSuffix(string(buf[:n]), "\r\n\r\n"+w.want) {
						panic(fmt.Sprintf("想定外のレスポンス: %q", buf[:n]))
					}
					size = n
				} else if _, err := io.ReadFull(c, buf[:size]); err != nil {
					panic(err)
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
	all := slices.Concat(lat...)
	slices.Sort(all)
	n := float64(len(all))
	at := func(q float64) float64 { return all[int(q*n)] }
	for i := range inside {
		inside[i] /= n
	}
	return result{n / elapsed, (u1 - u0) / n * 1e6, (s1 - s0) / n * 1e6, at(0.5), at(0.99), at(0.999), inside}
}

// withIdle は、1 回ずつリクエストを送った後で待っている接続を増やし、メモリを測る。
func withIdle(pid int, w workload) int {
	var open []net.Conn
	buf := make([]byte, 4096)
	for range *idle {
		c, err := net.Dial("tcp", "127.0.0.1:9000")
		check(err)
		_, err = c.Write(request(w))
		check(err)
		_, err = c.Read(buf)
		check(err)
		open = append(open, c)
	}
	m := rss(pid)
	for _, c := range open {
		c.Close()
	}
	return m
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
	_, after, _ := strings.Cut(string(data), "VmRSS:")
	n, _ := strconv.Atoi(strings.Fields(after)[0])
	return n
}

func init() {
	lim := syscall.Rlimit{Cur: 60000, Max: 60000}
	syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
}
