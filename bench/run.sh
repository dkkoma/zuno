#!/bin/sh
# zuno と Go を比べる。引数は bench/load にそのまま渡す。例: bench/run.sh -t 3
#
# Apple Silicon の Mac では、サーバーは x86-64 からの変換 (Rosetta) を通して動く。
# 変換の影響が入るので、数値は目安。x86-64 の Linux での計測は .github/workflows/measure.yml。
# サーバーは CPU 0、負荷をかける側は残りの CPU で動かす。権限は CPU 内部の数字を読むため。
set -e
cd "$(dirname "$0")/.."
out=build/compare/$(date +%s) # 毎回新しい場所に作る。共有フォルダの反映遅れを避けるため
rm -rf build/compare
mkdir -p "$out"
go run ./cmd/zuno build bench/bench.zn >/dev/null
mv build/bench "$out/zuno"
export CGO_ENABLED=0 GOOS=linux
GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o "$out/" ./bench/go-net ./bench/go-epoll
GOARCH=$(go env GOHOSTARCH) go build -o "$out/load" ./bench/load
docker run --rm --ulimit nofile=60000 --cap-add PERFMON --security-opt seccomp=unconfined -v "$PWD/$out:/b:ro" zuno-tools:1 \
  sh -c 'exec taskset -c 1-$(($(nproc) - 1)) /b/load "$@"' load "$@" /b/zuno /b/go-net /b/go-epoll
