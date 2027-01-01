// go-net-db は、1 接続に 1 goroutine を使う、ガチャの Go 版。
// SQL の組み立てと MySQL の通信は手書きで、go-epoll-db と同じもの。
package main

import (
	"log"
	"net"
	"os"
	"strconv"
	"time"

	"zuno/bench/goapi"
)

type worker struct {
	d  *goapi.Draw
	db net.Conn
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	goapi.Profile()
	count, err := strconv.Atoi(os.Getenv("MYSQL_CONNECTIONS"))
	check(err)
	master := goapi.LoadMaster()
	free := make(chan *worker, count)
	for range count {
		c, err := net.Dial("unix", os.Getenv("MYSQL_HOST"))
		check(err)
		check(goapi.Login(c, os.Getenv("MYSQL_USER"), os.Getenv("MYSQL_PASSWORD"), os.Getenv("MYSQL_DATABASE")))
		free <- &worker{goapi.NewDraw(master), c}
	}
	l, err := net.Listen("tcp", ":"+os.Getenv("PORT"))
	check(err)
	for {
		conn, err := l.Accept()
		check(err)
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
				for have > 0 {
					w := <-free
					d := w.d
					used, err := d.Parse(buf[:have])
					if used == 0 || err != nil {
						free <- w
						if err != nil {
							return
						}
						break
					}
					have = copy(buf, buf[used:have])
					d.Start(time.Now().UTC())
					for len(d.SQL) > 0 {
						_, err := w.db.Write(d.SQL)
						check(err)
						for {
							n, err := w.db.Read(d.RX[len(d.RX):cap(d.RX)])
							check(err)
							d.RX = d.RX[:len(d.RX)+n]
							if d.Next() {
								break
							}
						}
					}
					if len(d.Log) > 0 {
						_, err := os.Stdout.Write(d.Log)
						check(err)
					}
					_, err = conn.Write(d.Out)
					free <- w
					if err != nil {
						return
					}
				}
			}
		}()
	}
}
