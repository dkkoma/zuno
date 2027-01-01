#!/bin/sh
# MySQL を使うガチャを、zuno と Go で比べる。先に bench/mysql.sh。
#   bench/gacha.sh [dbload の引数]   本物の MySQL と、すぐ返事をする偽の MySQL (bench/mockdb) を順に相手にする
#   bench/gacha.sh pgo              Go 版の動きを記録し直して、各フォルダの default.pgo に置く。計測はしない
# default.pgo があると、go build がそれを使って最適化する (PGO)。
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
GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$out/" ./bench/go-epoll-db ./bench/go-net-db ./bench/go-epoll ./bench/go-net
(cd bench/go-std-db && GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "../../$out/go-std" .)
GOARCH=$host go build -o "$out/" ./bench/dbload ./bench/mockdb ./bench/load

# サーバーは CPU 0、負荷をかける側は残りの CPU で動かす。権限は CPU 内部の数字を読むため。
inside() {
  docker run --rm --ulimit nofile=60000 --cap-add PERFMON --security-opt seccomp=unconfined \
    --network container:zuno-bench-mysql --pid container:zuno-bench-mysql -v zuno-bench-sock:/s -v "$PWD/$out:/b" \
    -e MASTER_FILE=/b/gacha.json -e MYSQL_HOST=/s/mysqld.sock -e CPU_PROFILE="$profile" zuno-tools:1 \
    sh -c 'rest=1-$(($(nproc) - 1)); '"$1" sh "$@"
}
if [ "$1" = pgo ]; then
  for s in go-epoll-db go-net-db go-std go-epoll go-net; do
    profile=/b/$s.pgo
    case $s in
      go-epoll | go-net) inside 'taskset -c $rest /b/load -t 2.9 -n 1 /b/'$s ;;
      *) inside 'taskset -c $rest /b/dbload -t 2.8 -n 1 /b/'$s ;;
    esac >/dev/null
    test -s "$out/$s.pgo"
    dir=bench/$s
    [ $s = go-std ] && dir=bench/go-std-db
    cp "$out/$s.pgo" "$dir/default.pgo"
  done
  exit
fi
echo "== 本物の MySQL"
inside 'shift; taskset -c $rest /b/dbload "$@" /b/zuno /b/go-epoll-db /b/go-net-db /b/go-std' "$@"
echo
echo "== 偽の MySQL"
inside 'shift; export MYSQL_HOST=/tmp/mock.sock MOCK=1
  taskset -c $rest /b/mockdb $MYSQL_HOST & sleep 0.3
  taskset -c $rest /b/dbload "$@" /b/zuno /b/go-epoll-db /b/go-net-db' "$@"
