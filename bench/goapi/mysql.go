package goapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
)

// Login は、MySQL に接続した直後の認証を済ませる。Unix ソケット専用。
func Login(c io.ReadWriter, user, password, database string) error {
	buf := make([]byte, 1<<16)
	seq := byte(0)
	read := func() ([]byte, error) {
		if _, err := io.ReadFull(c, buf[:4]); err != nil {
			return nil, err
		}
		n := int(buf[0]) | int(buf[1])<<8 | int(buf[2])<<16
		seq = buf[3]
		p := buf[4 : 4+n]
		_, err := io.ReadFull(c, p)
		if err == nil && p[0] == 255 {
			err = errors.New(string(p[3:]))
		}
		return p, err
	}
	write := func(b []byte) error {
		seq++
		_, err := c.Write(append([]byte{byte(len(b)), byte(len(b) >> 8), byte(len(b) >> 16), seq}, b...))
		return err
	}
	p, err := read()
	if err != nil {
		return err
	}
	q := p[1+bytes.IndexByte(p[1:], 0)+1+4:]
	nonce := append(append([]byte{}, q[:8]...), q[27:39]...)
	scramble := func() []byte {
		a := sha256.Sum256([]byte(password))
		b := sha256.Sum256(a[:])
		m := sha256.Sum256(append(b[:], nonce...))
		for i := range a {
			a[i] ^= m[i]
		}
		return a[:]
	}
	var b []byte
	b = binary.LittleEndian.AppendUint32(b, 0x10ba20f) // zuno と同じ機能の組み合わせ
	b = binary.LittleEndian.AppendUint32(b, 0x1000000)
	b = append(b, 255)
	b = append(b, make([]byte, 23)...)
	b = append(append(b, user...), 0, 32)
	b = append(b, scramble()...)
	b = append(append(b, database...), 0)
	b = append(append(b, "caching_sha2_password"...), 0)
	if err := write(b); err != nil {
		return err
	}
	for {
		p, err := read()
		if err != nil {
			return err
		}
		switch {
		case p[0] == 0:
			err := writeQuery(c, "SET SESSION sql_mode='STRICT_ALL_TABLES,NO_ENGINE_SUBSTITUTION', time_zone='+00:00', innodb_lock_wait_timeout=5, transaction_isolation='READ-COMMITTED', autocommit=1")
			if err != nil {
				return err
			}
			_, err = read()
			return err
		case p[0] == 254:
			copy(nonce, p[len("caching_sha2_password")+2:][:20])
			if err := write(scramble()); err != nil {
				return err
			}
		case p[0] == 1 && p[1] == 4:
			if err := write(append([]byte(password), 0)); err != nil {
				return err
			}
		}
	}
}

func writeQuery(c io.Writer, sql string) error {
	n := len(sql) + 1
	_, err := c.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), 0, 3}, sql...))
	return err
}

// Exec は、行を返さない SQL を 1 つずつ実行する。計測の準備に使う。
func Exec(c io.ReadWriter, queries ...string) error {
	buf := make([]byte, 1<<16)
	for _, sql := range queries {
		if err := writeQuery(c, sql); err != nil {
			return err
		}
		n, err := c.Read(buf)
		if err != nil {
			return err
		}
		if buf[4] != 0 {
			return errors.New(sql[:min(len(sql), 80)] + ": " + string(buf[7:n]))
		}
	}
	return nil
}

// rows は、MySQL から届いたデータを、前から 1 つずつ読む。
type rows struct {
	b    []byte
	bad  bool // エラーか、知らない形
	more bool // まだ全部届いていない
}

func (r *rows) packet() []byte {
	if r.bad || r.more {
		return nil
	}
	if len(r.b) < 4 {
		r.more = true
		return nil
	}
	n := int(binary.LittleEndian.Uint32(r.b) & 0xffffff)
	if len(r.b) < 4+n {
		r.more = true
		return nil
	}
	p := r.b[4 : 4+n]
	r.b = r.b[4+n:]
	if n == 0 || p[0] == 255 {
		r.bad = true
		return nil
	}
	return p
}

// ok は、行を返さない文の返事を読む。
func (r *rows) ok() {
	if p := r.packet(); p != nil && p[0] != 0 {
		r.bad = true
	}
}

// columns は、列の説明を読み飛ばす。
func (r *rows) columns(n int) {
	if p := r.packet(); p != nil && int(p[0]) != n {
		r.bad = true
	}
	for range n {
		r.packet()
	}
}

// row は次の行を返す。終わりなら nil。
func (r *rows) row() []byte {
	p := r.packet()
	if p != nil && p[0] == 254 {
		return nil
	}
	return p
}

func field(row []byte) (value, rest []byte) { // 250 バイトまでの値だけを扱う
	n := int(row[0])
	return row[1 : 1+n], row[1+n:]
}

func number(b []byte) int64 {
	neg := len(b) > 0 && b[0] == '-'
	if neg {
		b = b[1:]
	}
	v := int64(0)
	for _, c := range b {
		v = v*10 + int64(c-'0')
	}
	if neg {
		return -v
	}
	return v
}
