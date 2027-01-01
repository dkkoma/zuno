// 200 本の接続から同時に /add を呼び、答えが他の接続と混ざらないことを確かめる。
// サーバーと同じネットワークの中で動かす。Mac からの中継は、同時に多く接続すると
// (Go の net/http が相手でも) 接続を切ることがあり、サーバーの誤りと区別できないため。
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

func main() {
	const conns = 200
	errs := make(chan error)
	for c := range conns {
		go func() { errs <- run(c) }()
	}
	code := 0
	for range conns {
		if err := <-errs; err != nil {
			fmt.Println(err)
			code = 1
		}
	}
	os.Exit(code)
}

func run(c int) error {
	client := &http.Client{Transport: &http.Transport{}}
	defer client.CloseIdleConnections()
	for i := range 100 {
		resp, err := client.Post("http://127.0.0.1:9000/add", "", strings.NewReader(fmt.Sprintf(`{"a":%d,"b":%d}`, c*1000, i)))
		if err != nil {
			return err
		}
		out, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if want := fmt.Sprintf(`{"sum":"%d"}`, c*1000+i); string(out) != want {
			return fmt.Errorf("got %q, want %q", out, want)
		}
	}
	return nil
}
