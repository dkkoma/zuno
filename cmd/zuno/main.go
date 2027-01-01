// Command zuno は zuno 言語のコンパイラ。
package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"zuno/internal/check"
	"zuno/internal/codegen"
	"zuno/internal/runtime"
	"zuno/internal/sdk"
	apiserver "zuno/internal/server"
	"zuno/internal/syntax"
	"zuno/internal/toolchain"
)

const usage = `使い方:
  zuno asm   <file.zn>   アセンブリを表示する
  zuno build <file.zn>   build/ に Linux x86-64 の実行ファイルを作る
  zuno schema <file.zn>  table を MySQL に作るための SQL を表示する
  zuno cost  <file.zn>   api ごとに、MySQL との往復、行の数、応答の大きさの上限を表示する
  zuno sdk   <file.zn>   Godot から api を呼ぶための GDScript を表示する
  zuno run   <file.zn>   build した後、空のコンテナで実行する
                         (api があれば localhost:18080 で待ち受ける。番号は環境変数 PORT で変えられる)
`

func main() {
	if len(os.Args) != 3 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		// 実行したプログラムが失敗した場合は、その終了コードを引き継ぐ。
		var exit *exec.ExitError
		if os.Args[1] == "run" && errors.As(err, &exit) && err == error(exit) {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(command, path string) error {
	if command != "asm" && command != "build" && command != "run" && command != "schema" && command != "cost" && command != "sdk" {
		return fmt.Errorf("不明なコマンドです: %s\n%s", command, usage)
	}
	prog, err := compile(path)
	if err != nil {
		return err
	}
	switch command {
	case "asm":
		fmt.Print(prog.asm)
		return nil
	case "schema":
		fmt.Print(prog.schema)
		return nil
	case "cost":
		fmt.Print(costTable(prog.costs))
		return nil
	case "sdk":
		// 検査では構文木が書き換わるので、元の形をもう一度読む。
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		file, err := syntax.Parse(path, string(src), false)
		if err != nil {
			return err
		}
		fmt.Print(sdk.Godot(file))
		return nil
	}
	output := filepath.Join("build", strings.TrimSuffix(filepath.Base(path), ".zn"))
	if err := toolchain.Link(prog.asm, output); err != nil {
		return err
	}
	if command == "build" {
		fmt.Println(output)
		return nil
	}
	if prog.db && os.Getenv("MYSQL_HOST") == "" {
		fmt.Fprintln(os.Stderr, "MYSQL_HOST がないので、使い捨ての MySQL を準備しています (データは終わると消えます)...")
		db, err := toolchain.StartMySQL()
		if err != nil {
			return err
		}
		defer db.Stop()
		if _, err := db.Exec("zuno", prog.schema); err != nil {
			return err
		}
		for name, value := range map[string]string{"HOST": db.Addr, "USER": "zuno", "PASSWORD": "zuno", "DATABASE": "zuno"} {
			os.Setenv("MYSQL_"+name, value)
		}
		fmt.Fprintf(os.Stderr, "中を見るには: docker exec -it %.12s mysql -uroot -pzuno zuno\n", db.Container)
	}
	if prog.master && os.Getenv("MASTER_FILE") == "" {
		file := strings.TrimSuffix(path, ".zn") + ".json"
		if _, err := os.Stat(file); err != nil {
			return fmt.Errorf("環境変数 MASTER_FILE に、マスターデータの JSON ファイルの場所を入れてください (なければ %s を使います)", file)
		}
		os.Setenv("MASTER_FILE", file)
		fmt.Fprintln(os.Stderr, "マスターデータは", file, "を使います。書き換えると、動いたまま切り替わります")
	}
	port := ""
	if prog.server {
		if port = os.Getenv("PORT"); port == "" {
			port = "18080"
		}
		fmt.Fprintf(os.Stderr, "http://localhost:%s で待ち受けます。Ctrl+C で終わります\n", port)
	}
	if prog.token && os.Getenv("TOKEN_KEYS") == "" {
		key := make([]byte, 32)
		rand.Read(key)
		os.Setenv("TOKEN_KEYS", "1:"+hex.EncodeToString(key))
		fmt.Fprintln(os.Stderr, "TOKEN_KEYS がないので、今回だけの鍵を作りました。起動し直すと、前のトークンは使えません")
	}
	return toolchain.Run(output, port, os.Stdout, os.Stderr)
}

// program は、コンパイルの結果。
type program struct {
	asm    string
	server bool // api を持つか
	token  bool // 認証トークンを使うか
	db     bool // データベースを使うか
	master bool // マスターデータを使うか
	schema string
	costs  []check.Cost
}

// compile は、ソースファイルをアセンブリに変換する。
func compile(path string) (*program, error) {
	if filepath.Ext(path) != ".zn" {
		return nil, fmt.Errorf("%s: 拡張子が .zn のファイルを指定してください", path)
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return compileSource(path, string(src), false)
}

// compileSource の sys は、ランタイムの関数を直接呼べるようにするか。テストで使う。
func compileSource(path, src string, sys bool) (*program, error) {
	// 1. 文字の並び -> 構文木
	file, err := syntax.Parse(path, src, sys)
	if err != nil {
		return nil, err
	}
	server := len(file.APIs) > 0
	token, db := apiserver.UsesToken(file), apiserver.UsesDB(file)
	schema, master := apiserver.Schema(file), apiserver.UsesMaster(file)

	// 2. ランタイムを加える。api があれば、専用の JSON パーサなども生成する
	sources := [][2]string{{"runtime/core.zn", runtime.Core}}
	if server {
		for _, fn := range file.Funcs {
			if fn.Name == "main" {
				return nil, syntax.Errorf(fn.Pos, "api があるプログラムに main は書けません。起動するとサーバーになります")
			}
		}
		generated, err := apiserver.Generate(file)
		if err != nil {
			return nil, err
		}
		sources = append(sources, [2]string{"runtime/json.zn", runtime.JSON},
			[2]string{"runtime/log.zn", runtime.Log},
			[2]string{"runtime/crypto.zn", runtime.Crypto}, [2]string{"runtime/zstd.zn", runtime.Zstd},
			[2]string{"runtime/time.zn", runtime.Time}, [2]string{"runtime/master.zn", runtime.Master}, [2]string{"runtime/rsa.zn", runtime.RSA}, [2]string{"runtime/mysql.zn", runtime.MySQL}, [2]string{"runtime/worker.zn", runtime.Worker},
			[2]string{"runtime/server.zn", runtime.Server}, [2]string{"生成コード", generated})
	}
	for _, s := range sources {
		lib, err := syntax.Parse(s[0], s[1], true)
		if err != nil {
			return nil, err
		}
		file.Add(lib)
	}

	// 3. 意味の検査
	costs, err := check.File(file)
	if err != nil {
		return nil, err
	}
	// 4. 構文木 -> アセンブリ
	asm, err := codegen.LinuxAMD64(file)
	if err != nil {
		return nil, err
	}
	return &program{asm, server, token, db, master, schema, costs}, nil
}
