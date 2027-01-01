// go-net は、1 接続に 1 goroutine を使う、Go らしい作りのサーバー。
package main

import (
	"log"
	"net"
	"os"
	"sync"
	"time"

	"zuno/bench/goapi"
)

type work struct {
	h   goapi.Handler
	out []byte
}

func main() {
	goapi.Profile()
	pool := sync.Pool{New: func() any {
		w := &work{out: make([]byte, 0, 1<<16)}
		w.h.Init()
		return w
	}}
	l, err := net.Listen("tcp", ":"+os.Getenv("PORT"))
	if err != nil {
		log.Fatal(err)
	}
	for {
		conn, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			defer conn.Close()
			buf := make([]byte, 4096)
			have := 0
			for {
				if have == len(buf) {
					buf = append(buf, make([]byte, len(buf))...)
				}
				n, err := conn.Read(buf[have:])
				if err != nil {
					return
				}
				have += n
				w := pool.Get().(*work)
				w.out = w.out[:0]
				w.h.Now = time.Now().UTC()
				off, used := 0, 0
				for off < have {
					w.out, used = w.h.Handle(buf[off:have], w.out)
					if used <= 0 {
						break
					}
					off += used
				}
				if len(w.h.Log) > 0 { // レスポンスより先に書く
					if _, err := os.Stdout.Write(w.h.Log); err != nil {
						log.Fatal(err)
					}
					w.h.Log = w.h.Log[:0]
				}
				if len(w.out) > 0 {
					_, err = conn.Write(w.out)
				}
				pool.Put(w)
				if err != nil || used < 0 {
					return
				}
				have = copy(buf, buf[off:have])
			}
		}()
	}
}
