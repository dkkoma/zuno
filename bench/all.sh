#!/bin/sh
# 見本の API 全部について、命令数と、残っている検査や変換を数える。先に bench/mysql.sh。
#   bench/all.sh            検査と関数ごとの命令数
#   VALUES=1 bench/all.sh   同じ値を何度も文字に直していないか
set -e
cd "$(dirname "$0")/.."
out=build/all/$(date +%s)
rm -rf build/all
mkdir -p "$out"
for f in examples/gacha examples/mail bench/bench; do
  go run ./cmd/zuno build $f.zn >/dev/null
  mv "build/$(basename $f)" "$out/"
done
cp examples/gacha.json "$out/"
{ echo "DROP DATABASE IF EXISTS mail; CREATE DATABASE mail; GRANT ALL ON mail.* TO zuno; USE mail;" # 計測用の MySQL の中だけ
  go run ./cmd/zuno schema examples/mail.zn
} | docker exec -i -e MYSQL_PWD=zuno zuno-bench-mysql mysql -uroot
docker run --rm --network none -v zuno-bench-sock:/s -v "$PWD/$out:/b:ro" -v "$PWD/bench/profile:/p:ro" \
  -e MYSQL_HOST=/s/mysqld.sock ${VALUES:+-e VALUES=1} zuno-tools:1 python3 /p/all.py /b
