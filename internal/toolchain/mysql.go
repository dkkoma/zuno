package toolchain

import (
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// mysqlImage は、開発とテストに使う MySQL。
const mysqlImage = "mysql:8.4"

// MySQL は、開発とテストのための使い捨ての MySQL。データはメモリにだけ置き、止めると消える。
type MySQL struct {
	Container string
	Addr      string // コンテナ同士でつなぐときの IP アドレス
}

// StartMySQL は MySQL を動かし、使えるようになるまで待つ。
func StartMySQL() (*MySQL, error) {
	id, err := docker(nil, "run", "-d", "--rm", "--tmpfs", "/var/lib/mysql",
		"-v", "/var/run/mysqld", // ソケットを、テストで他のコンテナから使う
		"-e", "MYSQL_ROOT_PASSWORD=zuno", "-e", "MYSQL_DATABASE=zuno", "-e", "MYSQL_USER=zuno", "-e", "MYSQL_PASSWORD=zuno",
		mysqlImage, "--performance-schema=OFF", "--innodb-buffer-pool-size=128M", "--max-connections=300", "--mysqlx=OFF")
	if err != nil {
		return nil, err
	}
	m := &MySQL{Container: id}
	// 準備中に 1 度だけ動く仮のサーバーは、ネットワークを使わない。TCP でつながれば本番のほう。
	for range 300 {
		if exec.Command("docker", "exec", id, "mysqladmin", "ping", "-h127.0.0.1", "-uroot", "-pzuno", "--silent").Run() == nil {
			m.Addr, err = docker(nil, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", id)
			return m, err
		}
		if running, err := docker(nil, "inspect", "-f", "{{.State.Running}}", id); err != nil || running != "true" {
			return nil, fmt.Errorf("MySQL が起動しません")
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.Stop()
	return nil, fmt.Errorf("MySQL の起動が終わりません")
}

// Stop は MySQL を止めて、データも消す。
func (m *MySQL) Stop() { docker(nil, "rm", "-f", "-v", m.Container) }

// Exec は SQL を実行し、結果の行をタブ区切りで返す。
func (m *MySQL) Exec(database, sql string) (string, error) {
	return docker(strings.NewReader(sql), "exec", "-i", "-e", "MYSQL_PWD=zuno", m.Container,
		"mysql", "-uroot", "--default-character-set=utf8mb4", "-N", "-B", database)
}
