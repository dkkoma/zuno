# zuno

ゲームの HTTP POST API サーバーに特化した、小さなプログラミング言語。
コンパイラは Go(標準ライブラリのみ)、ランタイムは zuno 自身で書いてあり、
`api` を書いたファイル 1 つから、外部依存のない Linux x86-64 の実行ファイル 1 つができる。

学習と趣味のための実験で、本番で使える段階ではない。暗号の実装も、専門家の確認を受けていない。

## 使い方

必要なもの: Go と Docker。道具(アセンブラとリンカ)は、最初の実行時にコンテナとして作られる。

```
go run ./cmd/zuno run examples/gacha.zn      # 使い捨ての MySQL を用意し、localhost:18080 で動かす
go run ./cmd/zuno build examples/gacha.zn    # build/gacha を作る
go run ./cmd/zuno schema examples/gacha.zn   # テーブルを作る SQL
go run ./cmd/zuno cost examples/gacha.zn     # api ごとの、往復、行の数、応答の大きさの上限
go run ./cmd/zuno sdk examples/gacha.zn      # Godot から呼ぶための GDScript
go run ./cmd/zuno asm examples/hello.zn      # アセンブリを見る
```

| 見本 | 内容 |
|---|---|
| `examples/hello.zn` `fizzbuzz.zn` `count.zn` | 言語の基本 |
| `examples/gacha.zn` | ガチャ。認証、マスターデータ、冪等性、分析ログ |
| `examples/mail.zn` | プレゼントボックス。検索、ページ送り、省略できる値、削除 |

## 動かすときの環境変数

| 名前 | 中身 |
|---|---|
| `PORT` | 待ち受ける番号 |
| `MYSQL_HOST` | `IP アドレス:番号` か、`/` で始まるソケットの場所 |
| `MYSQL_USER` `MYSQL_PASSWORD` `MYSQL_DATABASE` | 接続先 |
| `MYSQL_CONNECTIONS` | MySQL の接続数。既定は 16 |
| `TOKEN_KEYS` | 認証の鍵。`番号:16 進 64 文字`。カンマで複数書ける |
| `MASTER_FILE` | マスターデータの JSON |
| `TEST_NOW` | 起動したときの時刻。開催前のイベントを試すため |

## 中を読む順番

1. `cmd/zuno/main.go` の `compileSource`: 全体の流れ
2. `internal/syntax`: 文字の並びを、構文木にする
3. `internal/server`: `api` や `table` から、専用の JSON パーサや SQL を作る
4. `internal/check`: 型の検査
5. `internal/codegen`: アセンブリにする
6. `internal/runtime/*.zn`: サーバー、MySQL との通信、JSON、zstd、暗号

設計の理由と計測の結果は [docs/design.md](docs/design.md) にある。

言語が禁止していることの一覧と、Go・Rust ではいつ気づくか、実行時の検査の差は [docs/constraints.md](docs/constraints.md) にある。

## テストと計測

```
go test ./...                 # 全部。Docker を使う。1 分弱
bench/run.sh                  # CPU だけの API を Go と比べる
bench/mysql.sh                # 計測用の MySQL を準備する
bench/gacha.sh                # MySQL を使うガチャを Go と比べる
bench/all.sh                  # 見本の API 全部で、残っている検査や変換を数える
bench/soak.sh 5m              # でたらめなリクエストを流し続け、メモリの増え方を見る
```

Mac では変換を通すので、時間は目安になる。本物の x86-64 の値は、GitHub Actions の `measure` を手動で動かして測る。

## コミットの分け方

何を良くしたのかを後から見分けられるように、**言語の改善**と**処理の改善**は別のコミットにし、メッセージの先頭に印を付ける。両方が必要な変更も、2 つに分ける。

| | 印 | 中身 |
|---|---|---|
| 言語の改善 | `言語:` | 書けること・書けないこと、型、コンパイルのときの検査 |
| | `コンパイラ:` | 同じプログラムから、より良い命令を作る |
| 処理の改善 | `ランタイム:` | HTTP、MySQL との通信、JSON など、どのアプリも使う部品の書き方 |
| | `アプリ:` | 見本のロジック、テーブルの形、呼び方のチューニング |
| どちらでもない | `道具:` `計測:` `テスト:` `文書:` | `zuno cost` などのコマンド、計測、テスト、設計の記録 |

迷ったら、「アプリのコードを 1 文字も変えず、どんなアプリにも効くか」と「言語が知っていることを使っているか」で決める。両方に当てはまれば言語の改善とする。
速さが変わったコミットには、本文に前後の命令数を書く。
