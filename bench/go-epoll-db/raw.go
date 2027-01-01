//go:build linux

package main

import (
	"syscall"
	"unsafe"
)

// Go の通常のシステムコールは、呼ぶたびにスケジューラへ知らせる分の
// コストがかかる。待たされないと分かっているものは Raw 版で省く。

func rawIO(call uintptr, fd int, b []byte) (int, syscall.Errno) {
	n, _, errno := syscall.RawSyscall(call, uintptr(fd), uintptr(unsafe.Pointer(unsafe.SliceData(b))), uintptr(len(b)))
	return int(n), errno
}

func rawWait(ep int, events []syscall.EpollEvent) (int, error) {
	// まず待たずに調べ、何もなければ普通に待つ。
	n, _, errno := syscall.RawSyscall6(syscall.SYS_EPOLL_PWAIT, uintptr(ep), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), 0, 0, 0)
	if errno == 0 && n > 0 {
		return int(n), nil
	}
	return syscall.EpollWait(ep, events, -1)
}
