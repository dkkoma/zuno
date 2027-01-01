//go:build linux

// go-epoll-db は、MySQL との通信も含めて epoll を直接使う、ガチャの Go 版。
// zuno と同じく 1 スレッドで、MySQL を待つ間に他のリクエストを進める。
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

type fdIO int

func (f fdIO) Read(b []byte) (int, error)  { return syscall.Read(int(f), b) }
func (f fdIO) Write(b []byte) (int, error) { return syscall.Write(int(f), b) }

type worker struct {
	d      *goapi.Draw
	db     int
	client int
}

func main() {
	runtime.LockOSThread()
	debug.SetGCPercent(-1)
	goapi.Profile()
	port, err := strconv.Atoi(os.Getenv("PORT"))
	check(err)
	count, err := strconv.Atoi(os.Getenv("MYSQL_CONNECTIONS"))
	check(err)
	ep, err := syscall.EpollCreate1(0)
	check(err)
	add := func(fd int) {
		check(syscall.EpollCtl(ep, syscall.EPOLL_CTL_ADD, fd, &syscall.EpollEvent{Events: syscall.EPOLLIN, Fd: int32(fd)}))
	}

	master := goapi.LoadMaster()
	byDB := make([]*worker, 65536)
	var free []*worker
	for range count {
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		check(err)
		check(syscall.Connect(fd, &syscall.SockaddrUnix{Name: os.Getenv("MYSQL_HOST")}))
		check(goapi.Login(fdIO(fd), os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), os.Getenv("MYSQL_DATABASE")))
		check(syscall.SetNonblock(fd, true))
		add(fd)
		w := &worker{d: goapi.NewDraw(master), db: fd}
		byDB[fd] = w
		free = append(free, w)
	}

	l, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, 0)
	check(err)
	check(syscall.SetsockoptInt(l, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1))
	check(syscall.SetsockoptInt(l, syscall.IPPROTO_TCP, syscall.TCP_NODELAY, 1))
	check(syscall.Bind(l, &syscall.SockaddrInet4{Port: port}))
	check(syscall.Listen(l, 4096))
	add(l)

	events := make([]syscall.EpollEvent, 256)
	shared := make([]byte, 80<<10)
	partial := make([][]byte, 65536) // 途中まで届いた分と、空きを待つリクエスト
	done := make([]*worker, 0, count)
	logs := make([]byte, 0, 1<<20)
	queue := make([]int, 0, 65536)
	var now time.Time

	send := func(fd int, b []byte) { // 計測では、必ず一度で書ける大きさだけを扱う
		if n, errno := rawIO(syscall.SYS_WRITE, fd, b); errno != 0 || n != len(b) {
			log.Fatal("write: ", errno, n)
		}
	}
	// start は、リクエストが揃っていれば始める。
	start := func(fd int, in []byte) {
		w := free[len(free)-1]
		used, err := w.d.Parse(in)
		if err != nil {
			syscall.Close(fd)
			partial[fd] = nil
			return
		}
		if used == 0 {
			partial[fd] = append(partial[fd][:0], in...)
			return
		}
		if partial[fd] != nil {
			partial[fd] = partial[fd][:0]
		}
		free = free[:len(free)-1]
		w.client = fd
		w.d.Start(now)
		if len(w.d.SQL) == 0 {
			done = append(done, w)
			return
		}
		send(w.db, w.d.SQL)
	}
	flush := func() {
		if len(logs) > 0 {
			send(1, logs)
			logs = logs[:0]
		}
		for _, w := range done {
			send(w.client, w.d.Out)
			free = append(free, w)
		}
		done = done[:0]
	}

	for {
		n, err := rawWait(ep, events)
		if err == syscall.EINTR {
			continue
		}
		check(err)
		now = time.Now().UTC()
		for _, e := range events[:n] {
			fd := int(e.Fd)
			if w := byDB[fd]; w != nil {
				d := w.d
				n, errno := rawIO(syscall.SYS_READ, fd, d.RX[len(d.RX):cap(d.RX)])
				if errno == syscall.EAGAIN {
					continue
				}
				if errno != 0 || n == 0 {
					log.Fatal("MySQL: ", errno, n)
				}
				d.RX = d.RX[:len(d.RX)+n]
				if !d.Next() {
					continue
				}
				if len(d.SQL) > 0 {
					send(fd, d.SQL)
					continue
				}
				logs = append(logs, d.Log...)
				done = append(done, w)
				continue
			}
			if fd == l {
				for {
					c, _, err := syscall.Accept4(l, syscall.SOCK_NONBLOCK)
					if err != nil {
						break
					}
					add(c)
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
			if len(free) == 0 {
				partial[fd] = append(partial[fd][:0], shared[:have+n]...)
				queue = append(queue, fd)
				continue
			}
			start(fd, shared[:have+n])
		}
		flush()
		used := 0
		for used < len(queue) && len(free) > 0 {
			fd := queue[used]
			used++
			start(fd, shared[:copy(shared, partial[fd])])
		}
		if used > 0 {
			queue = queue[:copy(queue, queue[used:])]
			flush()
		}
	}
}
