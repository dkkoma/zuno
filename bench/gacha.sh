#!/bin/sh
# MySQL を使うガチャを、zuno と Go で比べる。先に bench/mysql.sh。
#   bench/gacha.sh [dbload の引数]   本物の MySQL と、すぐ返事をする偽の MySQL (bench/mockdb) を順に相手にする
# 目標: go-epoll-db (手書き) とは自分の計算のクロックが同等、go-std (普通の Go) には大きく勝つ。docs/design.md の 1 章
set -e
cd "$(dirname "$0")/.."
out=build/compare-db/$(date +%s) # 毎回新しい場所に作る。共有フォルダの反映遅れを避けるため
rm -rf build/compare-db
mkdir -p "$out"
go run ./cmd/zuno build examples/gacha.zn >/dev/null
mv build/gacha "$out/zuno"
cp examples/gacha.json "$out/"
export CGO_ENABLED=0 GOOS=linux
host=$(go env GOHOSTARCH)
GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$out/" ./bench/go-epoll-db ./bench/go-net-db
(cd bench/go-std-db && GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "../../$out/go-std" .)
GOARCH=$host go build -o "$out/" ./bench/dbload ./bench/mockdb

# サーバーは CPU 0、負荷をかける側は残りの CPU で動かす。権限は CPU 内部の数字を読むため。
inside() {
  docker run --rm --ulimit nofile=60000 --cap-add PERFMON --security-opt seccomp=unconfined \
    --network container:zuno-bench-mysql --pid container:zuno-bench-mysql -v zuno-bench-sock:/s -v "$PWD/$out:/b" \
    -e MASTER_FILE=/b/gacha.json -e MYSQL_HOST=/s/mysqld.sock zuno-tools:1 \
    sh -c 'rest=1-$(($(nproc) - 1)); '"$1" sh "$@"
}
echo "== 本物の MySQL"
inside 'shift; taskset -c $rest /b/dbload "$@" /b/zuno /b/go-epoll-db /b/go-net-db /b/go-std' "$@"
echo
echo "== 偽の MySQL"
inside 'shift; export MYSQL_HOST=/tmp/mock.sock MOCK=1
  taskset -c $rest /b/mockdb $MYSQL_HOST & sleep 0.3
  taskset -c $rest /b/dbload "$@" /b/zuno /b/go-epoll-db /b/go-net-db' "$@"
