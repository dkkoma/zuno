//go:build linux

// probe は、計測に使うマシンの素性を調べる。CPU の機種、実際の周波数、CPU 内部の数字が読めるか。
package main

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"zuno/bench/pmu"
)

var sink uint64

// multiply は、前の答えを使う掛け算を n 回続ける。最近の Intel と AMD では 1 回 3 クロックかかる。
//
//go:noinline
func multiply(n int) uint64 {
	x := uint64(3)
	for range n / 8 {
		x *= x
		x *= x
		x *= x
		x *= x
		x *= x
		x *= x
		x *= x
		x *= x
	}
	return x
}

func main() {
	info, _ := os.ReadFile("/proc/cpuinfo")
	seen := map[string]bool{}
	for line := range strings.Lines(string(info)) {
		key, value, _ := strings.Cut(line, ":")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if seen[key] {
			continue
		}
		seen[key] = true
		switch key {
		case "model name", "cache size", "cpu family", "model", "stepping", "cpu MHz":
			fmt.Printf("%s: %s\n", key, value)
		case "flags":
			flags := strings.Fields(value)
			for _, f := range []string{"sha_ni", "avx2", "bmi2", "adx", "hypervisor"} {
				fmt.Printf("%s: %t\n", f, slices.Contains(flags, f))
			}
		}
	}
	fmt.Println("CPU の数:", runtime.NumCPU())
	if b, err := os.ReadFile("/sys/devices/system/cpu/cpu0/topology/thread_siblings_list"); err == nil {
		fmt.Print("CPU 0 と本体を分け合う CPU: ", string(b))
	}

	const n = 100_000_000
	var ghz []float64
	for range 7 {
		begin := time.Now()
		sink += multiply(n)
		ghz = append(ghz, 3*n/float64(time.Since(begin).Nanoseconds()))
	}
	slices.Sort(ghz)
	if runtime.GOARCH == "amd64" {
		fmt.Printf("実際の周波数 (掛け算の速さから): %.2f GHz (最小 %.2f、最大 %.2f)\n", ghz[3], ghz[0], ghz[6])
	}

	c, err := pmu.Open(os.Getpid())
	if err != nil {
		fmt.Println("CPU 内部の数字: 読めない:", err)
		return
	}
	before := c.Read()
	sink += multiply(n)
	after := c.Read()
	for i := range after {
		after[i] = (after[i] - before[i]) / n
	}
	fmt.Println("CPU 内部の数字: 読める。掛け算 1 回あたり", after.Line())
}
