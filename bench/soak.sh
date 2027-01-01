#!/bin/sh
# 長時間試験: でたらめなリクエストを流し続け、サーバーが使うメモリの増え方を見る。
# 使い方: bench/soak.sh 5m    (先に bench/mysql.sh)
#
# Mac から直接つなぐと、途中の Docker の中継が先に音を上げるので、全部をコンテナの中で動かす。
set -e
cd "$(dirname "$0")/.."
dir=build/soak
mkdir -p $dir
python3 -c '
text = open("cmd/zuno/db_test.go").read()
start = text.index("const dbSource = `") + len("const dbSource = `")
open("build/soak/soakapp.zn", "w").write(text[start:text.index("`", start)])'
go run ./cmd/zuno build $dir/soakapp.zn >/dev/null
mv build/soakapp $dir/app
GOOS=linux CGO_ENABLED=0 go test -c -o $dir/client ./cmd/zuno
{ echo "DROP DATABASE IF EXISTS soak; CREATE DATABASE soak; GRANT ALL ON soak.* TO zuno; USE soak;"
  go run ./cmd/zuno schema $dir/soakapp.zn
} | docker exec -i -e MYSQL_PWD=zuno zuno-bench-mysql mysql -uroot
# 更新の記録 (binlog) で、メモリに置いたディスクがいっぱいにならないように、消し続ける。
while sleep 5; do docker exec -e MYSQL_PWD=zuno zuno-bench-mysql mysql -uroot -e 'RESET BINARY LOGS AND GTIDS' || break; done & purge=$!
trap 'kill $purge' EXIT
docker run --rm --name zuno-soak --network container:zuno-bench-mysql -v zuno-bench-sock:/s -v "$PWD/$dir:/w:ro" -v "$PWD/bench/profile:/p:ro" \
  -e MYSQL_HOST=/s/mysqld.sock -e MYSQL_USER=zuno -e MYSQL_PASSWORD=zuno -e MYSQL_DATABASE=soak -e MYSQL_CONNECTIONS=4 \
  -e PORT=9100 -e TOKEN_KEYS=1:$(printf '00%.0s' $(seq 32)) -e PYTHONDONTWRITEBYTECODE=1 -e SOAK=${1:-1m} -e EVERY=${2:-5} zuno-tools:1 sh -c '
    /w/app > /dev/null & pid=$!
    sleep 1
    python3 /p/rss.py $pid $EVERY &
    ADDR=127.0.0.1:9100 /w/client -test.run "^TestRandomHTTP\$" -test.v -test.timeout 24h | grep -v "^=== "
    kill $pid; wait $pid; echo "サーバーの終了コード $?"'
