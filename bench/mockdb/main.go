// mockdb は、決まった返事をすぐに返すだけの、偽の MySQL。
// 本物の MySQL が先に限界になると、サーバーの差が見えなくなる。これを相手にして、サーバーだけの速さを測る。
//
//	mockdb ソケットの場所
package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"log"
	"net"
	"os"
	"runtime"
)

func packet(out []byte, seq *byte, body ...byte) []byte {
	*seq++
	out = append(out, byte(len(body)), byte(len(body)>>8), byte(len(body)>>16), *seq)
	return append(out, body...)
}

func text(values ...string) (b []byte) {
	for _, v := range values {
		b = append(append(b, byte(len(v))), v...)
	}
	return b
}

var (
	ok     = []byte{0, 1, 0, 2, 0, 0, 0}
	end    = []byte{254, 0, 0, 2, 0, 0, 0}
	column = append(text("def", "zuno", "Player", "Player", "player_id", "player_id"), 0x0c, 0x3f, 0, 20, 0, 0, 0, 8, 3, 0x50, 0, 0, 0)
)

func main() {
	os.Remove(os.Args[1])
	l, err := net.Listen("unix", os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go serve(c)
	}
}

func serve(c net.Conn) {
	defer c.Close()
	runtime.LockOSThread() // 本物と同じく、接続 1 本に 1 スレッド
	seq := byte(255)
	hello := append([]byte{10}, "8.4.0-mock\x00\x01\x00\x00\x0012345678\x00\xff\xff\xff\x02\x00\xff\xff\x15\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00901234567890\x00caching_sha2_password\x00"...)
	c.Write(packet(nil, &seq, hello...))
	buf := make([]byte, 1<<20)
	have := 0
	login := true
	var out []byte
	for {
		n, err := c.Read(buf[have:])
		if err != nil {
			if err != io.EOF {
				log.Print(err)
			}
			return
		}
		have += n
		if have < 4 {
			continue
		}
		size := 4 + int(binary.LittleEndian.Uint32(buf)&0xffffff)
		if have < size {
			continue
		}
		have = 0
		out = out[:0]
		if login {
			login = false
			seq = buf[3]
			out = packet(out, &seq, 1, 3)
			out = packet(out, &seq, ok...)
			c.Write(out)
			continue
		}
		seq = 0
		for sql := range bytes.SplitSeq(buf[5:size], []byte(";")) {
			if !bytes.HasPrefix(sql, []byte("SELECT")) {
				out = packet(out, &seq, ok...)
				continue
			}
			i := bytes.LastIndex(sql, []byte("id`="))
			id := sql[i+4:]
			if k := bytes.IndexByte(id, ' '); k > 0 {
				id = id[:k]
			}
			list, _, _ := bytes.Cut(sql[len("SELECT "):], []byte(" FROM "))
			columns := bytes.Count(list, []byte(",")) + 1
			rows := []string{"1", "2", "3", "4"}
			if bytes.Contains(list, []byte("`name`")) {
				rows = rows[:1]
			}
			out = packet(out, &seq, byte(columns))
			for range columns {
				out = packet(out, &seq, column...)
			}
			for _, item := range rows {
				var row [8]string
				n := 0
				for name := range bytes.SplitSeq(list, []byte(",")) {
					switch string(name) {
					case "`name`":
						row[n] = "勇者"
					case "`gems`":
						row[n] = "1999999999"
					case "`item_id`":
						row[n] = item
					case "`count`":
						row[n] = "12345"
					default: // `id` か `player_id`
						row[n] = string(id)
					}
					n++
				}
				out = packet(out, &seq, text(row[:n]...)...)
			}
			out = packet(out, &seq, end...)
		}
		c.Write(out)
	}
}
