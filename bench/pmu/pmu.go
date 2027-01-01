//go:build linux

// Package pmu は、CPU が内部で数えている値 (命令数、クロック数など) を、Linux の perf_event_open で読む。
// 仮想マシンの多くでは、この機能が隠されていて使えない。
package pmu

import (
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

// Names は数えるものの名前。Values の並びと同じ。
var Names = [...]string{"命令", "クロック", "キャッシュミス", "分岐予測ミス"}

// Linux の perf_event.h の PERF_COUNT_HW_* の番号
var events = [len(Names)]uint64{1, 0, 3, 5}

type Values [len(Names)]float64

// attr は perf_event_attr の最初の版 (64 バイト)。
type attr struct {
	kind, size           uint32
	config               uint64
	period, sample, read uint64
	flags                uint64
	wakeup, breakpoint   uint32
	address              uint64
}

type Counters struct{ files [len(Names)][]int }

// Open は、プロセスの全てのスレッドについて、カーネルを除いた分を数え始める。
func Open(pid int) (*Counters, error) {
	threads, err := os.ReadDir(fmt.Sprintf("/proc/%d/task", pid))
	if err != nil {
		return nil, err
	}
	c := &Counters{}
	for i, event := range events {
		for _, t := range threads {
			tid, err := strconv.Atoi(t.Name())
			if err != nil {
				return nil, err
			}
			const inherit, excludeKernel, excludeHypervisor = 1 << 1, 1 << 5, 1 << 6
			// read = 3: 数えるべきだった時間と、実際に数えた時間も返す
			a := attr{size: 64, config: event, read: 3, flags: inherit | excludeKernel | excludeHypervisor}
			fd, _, errno := syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&a)), uintptr(tid), ^uintptr(0), ^uintptr(0), 8, 0)
			if errno != 0 {
				c.Close()
				return nil, fmt.Errorf("%s: %w", Names[i], errno)
			}
			c.files[i] = append(c.files[i], int(fd))
		}
	}
	return c, nil
}

// Read は、数え始めてからの合計を返す。c が nil なら全て 0。
func (c *Counters) Read() (v Values) {
	if c == nil {
		return v
	}
	for i, files := range c.files {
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

// Line は、1 リクエストあたりの値を 1 行にする。
func (v Values) Line() string {
	return fmt.Sprintf("命令 %.0f  クロック %.0f  1 クロックに %.2f 命令  キャッシュミス %.2f  分岐予測ミス %.2f", v[0], v[1], v[0]/v[1], v[2], v[3])
}
