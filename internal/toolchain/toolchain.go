// Package toolchain は、Docker の中の GNU Binutils を呼び出す。
package toolchain

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

//go:embed Dockerfile
var dockerfile string

const image = "zuno-tools:1"

// Link はアセンブリから Linux x86-64 の実行ファイルを作り、output に置く。
func Link(asm, output string) error { return LinkAll(map[string]string{output: asm}) }

// LinkAll は、複数のプログラムを 1 つのコンテナでまとめて処理する。
// programs は、出力先からアセンブリへの対応。
func LinkAll(programs map[string]string) error {
	if err := ensureImage(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "zuno-link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	names := map[string]string{} // 出力先 -> 一時的な名前
	for output, asm := range programs {
		names[output] = fmt.Sprintf("app%d", len(names))
		if err := os.WriteFile(filepath.Join(dir, names[output]+".s"), []byte(asm), 0o644); err != nil {
			return err
		}
	}
	const script = `set -e
for s in *.s; do
  x86_64-linux-gnu-as "$s" -o "${s%.s}.o"
  x86_64-linux-gnu-ld -static "${s%.s}.o" -o "${s%.s}"
done`
	if _, err := docker(nil, "run", "--rm", "--network=none", "-v", dir+":/work", "-w", "/work", image, "sh", "-c", script); err != nil {
		return err
	}

	for output, name := range names {
		bin, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(output), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(output, bin, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// Run は実行ファイルだけを入れた空のコンテナ (scratch) を作り、実行する。
// port が空でなければ、手元のその番号をサーバー (コンテナの 8080 番) につなぐ。
func Run(binary, port string, stdout, stderr io.Writer) error {
	id, err := Image(binary)
	if err != nil {
		return err
	}
	defer RemoveImage(id)

	args := []string{"run", "--rm", "--platform", "linux/amd64"}
	if port != "" {
		// Ctrl+C はコンテナにも届く。zuno は、サーバーが終わるのを待つ。
		ignore := make(chan os.Signal, 1)
		signal.Notify(ignore, os.Interrupt)
		defer signal.Stop(ignore)
		// 鍵やパスワードは値を書かずに名前だけ渡す。コマンドの一覧に、鍵が見えないようにするため。
		for _, name := range []string{"TOKEN_KEYS", "MYSQL_HOST", "MYSQL_USER", "MYSQL_PASSWORD", "MYSQL_DATABASE", "MYSQL_CONNECTIONS", "TEST_NOW"} {
			args = append(args, "-e", name)
		}
		args = append(args, "-p", "127.0.0.1:"+port+":8080")
		if file := os.Getenv("MASTER_FILE"); file != "" {
			path, err := filepath.Abs(file)
			if err != nil {
				return err
			}
			// 動いている間の変更も見えるように、ファイルではなくフォルダごと見せる。
			args = append(args, "-v", filepath.Dir(path)+":/master:ro", "-e", "MASTER_FILE=/master/"+filepath.Base(path))
		}
	}
	cmd := exec.Command("docker", append(args, id)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	return cmd.Run()
}

// Image は、実行ファイルだけが入ったコンテナイメージを作り、その ID を返す。
func Image(binary string) (string, error) {
	dir, err := os.MkdirTemp("", "zuno-run-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	bin, err := os.ReadFile(binary)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "app"), bin, 0o755); err != nil {
		return "", err
	}
	const scratch = "FROM scratch\nCOPY app /app\nENTRYPOINT [\"/app\"]\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(scratch), 0o644); err != nil {
		return "", err
	}
	return docker(nil, "build", "-q", "--platform", "linux/amd64", dir)
}

// RemoveImage は、Image が作ったイメージを消す。
func RemoveImage(id string) { docker(nil, "rmi", id) }

// ensureImage は、開発用の道具が入ったイメージがなければ作る。
func ensureImage() error {
	if _, err := docker(nil, "image", "inspect", image); err == nil {
		return nil
	}
	fmt.Fprintln(os.Stderr, "初回のみ: 開発用のコンテナを準備しています...")
	_, err := docker(strings.NewReader(dockerfile), "build", "-q", "-t", image, "-")
	return err
}

func docker(stdin io.Reader, args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %w\n%s", args[0], err, errOut.String())
	}
	return strings.TrimSpace(out.String()), nil
}
