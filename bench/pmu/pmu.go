//go:build linux

// Package pmu は、CPU が内部で数えている値 (命令数、クロック数など) を、Linux の perf_event_open で読む。
// 仮想マシンの多くでは、この機能が隠されていて使えない。
package pmu

import (
	"encoding/binary"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"syscall"
	"unsafe"
)

// Intel の Sapphire Rapids (143)、Emerald Rapids (207)、Granite Rapids (173, 174)
var modern = regexp.MustCompile(`GenuineIntel\ncpu family\t: 6\nmodel\t\t: (143|207|173|174)\n`)

type event struct {
	name   string
	kind   uint32 // perf_event.h の PERF_TYPE_*。0 は共通、3 はキャッシュ、4 は CPU の機種ごとの番号
	config uint64
	kernel bool // カーネルの中を数える。false なら、プログラム自身の分
	intel  bool // Intel のサーバー用 CPU (Sapphire Rapids 以降) だけで使える
}

// 機種ごとの番号は、Intel が公開している表 (github.com/intel/perfmon) の値。
var events = [...]event{
	{"命令", 0, 1, false, false},
	{"クロック", 0, 0, false, false},
	{"カーネルのクロック", 0, 0, true, false},
	{"分岐予測ミス", 0, 5, false, false},
	{"L1 データミス", 3, 0x10000, false, false},
	{"L1 命令ミス", 3, 0x10001, false, false},
	{"計算が止まったクロック", 4, 0x40004a3, false, true},      // CYCLE_ACTIVITY.STALLS_TOTAL
	{"うちデータ待ち", 4, 0x50021a6, false, true},          // EXE_ACTIVITY.BOUND_ON_LOADS
	{"うち L2 より遠くのデータ待ち", 4, 0x50005a3, false, true}, // CYCLE_ACTIVITY.STALLS_L2_MISS
	{"命令が届くのを待ったクロック", 4, 0x480, false, true},       // ICACHE_DATA.STALLS
}

// Values は、events と同じ並びの値。読めないものは -1。
type Values [len(events)]float64

// attr は perf_event_attr の最初の版 (64 バイト)。
type attr struct {
	kind, size           uint32
	config               uint64
	period, sample, read uint64
	flags                uint64
	wakeup, breakpoint   uint32
	address              uint64
}

type Counters struct{ files [len(events)][]int }

// Open は、プロセスの全てのスレッドについて数え始める。命令数とクロックが読めなければ失敗にする。
func Open(pid int) (*Counters, error) {
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, err
	}
	info, _ := os.ReadFile("/proc/cpuinfo")
	c := &Counters{}
	for i, e := range events {
		if e.intel && !modern.Match(info) {
			continue
		}
		for _, t := range threads {
			tid, err := strconv.Atoi(t.Name())
			if err != nil {
				return nil, err
			}
			const inherit, excludeUser, excludeKernel, excludeHypervisor = 1 << 1, 1 << 4, 1 << 5, 1 << 6
			exclude := uint64(excludeKernel)
			if e.kernel {
				exclude = excludeUser
			}
			// read = 3: 数えるべきだった時間と、実際に数えた時間も返す
			a := attr{kind: e.kind, size: 64, config: e.config, read: 3, flags: inherit | exclude | excludeHypervisor}
			fd, _, errno := syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&a)), uintptr(tid), ^uintptr(0), ^uintptr(0), 8, 0)
			if errno != 0 {
				if i < 2 {
					c.Close()
					return nil, fmt.Errorf("%s: %w", e.name, errno)
				}
				break // 他のものだけを数える
			}
			c.files[i] = append(c.files[i], int(fd))
		}
	}
	return c, nil
}

// Read は、数え始めてからの合計を返す。
func (c *Counters) Read() (v Values) {
	for i := range v {
		v[i] = -1
	}
	if c == nil {
		return v
	}
	for i, files := range c.files {
		if len(files) > 0 {
			v[i] = 0
		}
		for _, fd := range files {
			var b [24]byte
			if n, err := syscall.Read(fd, b[:]); err != nil || n != len(b) {
				continue
			}
			n, enabled, running := binary.NativeEndian.Uint64(b[:]), binary.NativeEndian.Uint64(b[8:]), binary.NativeEndian.Uint64(b[16:])
			if running > 0 { // 数える場所が足りず交代で数えたときは、時間の割合で補う
				v[i] += float64(n) * float64(enabled) / float64(running)
			}
		}
	}
	return v
}

func (c *Counters) Close() {
	if c == nil {
		return
	}
	for _, files := range c.files {
		for _, fd := range files {
			syscall.Close(fd)
		}
	}
}

// Per は、1 回あたりの値にする。
func (v Values) Per(n float64) Values {
	for i := range v {
		if v[i] >= 0 {
			v[i] /= n
		}
	}
	return v
}

// Line は、1 回あたりの値を 1 行にする。1 つも読めていなければ空。
func (v Values) Line() string {
	if v[0] <= 0 {
		return ""
	}
	out := fmt.Sprintf("1 クロックに %.2f 命令", v[0]/v[1])
	for i, e := range events {
		if v[i] >= 0 {
			out += fmt.Sprintf("、%s %.*f", e.name, map[bool]int{true: 2}[v[i] < 100], v[i])
		}
	}
	return out
}
