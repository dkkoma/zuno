//go:build linux

// go-epoll は、Go の標準の通信処理を通さず、epoll を直接使うサーバー。
// zuno と同じく 1 スレッドで動き、待っている接続はバッファを持たない。
package main

import (
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"zuno/bench/goapi"
)

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	runtime.LockOSThread()
	debug.SetGCPercent(-1) // 起動後は割り当てをしないので、GC を止める
	goapi.Profile()
	port, err := strconv.Atoi(os.Getenv("PORT"))
	check(err)
	l, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, 0)
	check(err)
	check(syscall.SetsockoptInt(l, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1))
	check(syscall.SetsockoptInt(l, syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1))
	check(syscall.Bind(l, &syscall.SockaddrInet4{Port: port}))
	check(syscall.Listen(l, 4096))
	ep, err := syscall.EpollCreate1(0)
	check(err)
	check(syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, l, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(l)}))

	var h goapi.Handler
	h.Init()
	type reply struct{ fd, start, end int }
	var waiting []reply // ログを書き終わるまで、送るのを待たせているもの
	events := make([]syscall.EpollEvent, 256)
	shared := make([]byte, 80<<10)
	out := make([]byte, 0, 1<<20)
	partial := make([][]byte, 65536) // 途中まで届いた分
	for {
		n, err := rawWait(ep, events)
		if err == syscall.EINTR {
			continue
		}
		check(err)
		h.Now = time.Now().UTC()
		out = out[:0]
		for _, e := range events[:n] {
			fd := int(e.Fd)
			if fd == l {
				for {
					c, _, err := syscall.Accept4(l, syscall.SOCK_NONBLOCK)
					if err != nil {
						break
					}
					check(syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, c, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(c)}))
				}
				continue
			}
			have := copy(shared, partial[fd])
			n, errno := rawIO(syscall.SYS_READ, fd, shared[have:])
			if errno == syscall.EAGAIN {
				continue
			}
			if errno != 0 || n == 0 {
				partial[fd] = nil
				syscall.Close(fd)
				continue
			}
			have += n
			if len(waiting) == 0 {
				out = out[:0]
			}
			start, logged := len(out), len(h.Log)
			off, used := 0, 0
			for off < have {
				out, used = h.Handle(shared[off:have], out)
				if used <= 0 {
					break
				}
				off += used
			}
			if len(h.Log) > logged && used >= 0 {
				waiting = append(waiting, reply{fd, start, len(out)})
			} else if len(out) > start {
				// 計測では必ず一度で書ける大きさだけを扱う。
				if n, errno := rawIO(syscall.SYS_WRITE, fd, out[start:]); errno != 0 || n != len(out)-start {
					used = -1
				}
			}
			if used < 0 {
				partial[fd] = nil
				syscall.Close(fd)
				continue
			}
			if off < have {
				partial[fd] = append(partial[fd][:0], shared[off:have]...)
			} else if partial[fd] != nil {
				partial[fd] = nil
			}
		}
		if len(h.Log) > 0 { // zuno と同じく、まとめて書いてから送る
			for rest := h.Log; len(rest) > 0; {
				n, errno := rawIO(syscall.SYS_WRITE, 1, rest)
				if errno != 0 {
					log.Fatal(errno)
				}
				rest = rest[n:]
			}
			h.Log = h.Log[:0]
			for _, r := range waiting {
				if n, errno := rawIO(syscall.SYS_WRITE, r.fd, out[r.start:r.end]); errno != 0 || n != r.end-r.start {
					syscall.Close(r.fd)
				}
			}
			waiting = waiting[:0]
		}
	}
}
