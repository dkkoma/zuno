#!/bin/sh
# 計測用の MySQL を準備する。データはメモリに置く。止めるには docker rm -fv zuno-bench-mysql
set -e
cd "$(dirname "$0")/.."
cpus=$(($(docker info --format "{{.NCPU}}") - 1)) # CPU 0 はサーバー用
docker rm -fv zuno-bench-mysql >/dev/null 2>&1 || true
docker run -d --rm --name zuno-bench-mysql --cpuset-cpus "1-$((cpus > 5 ? 5 : cpus))" --tmpfs /var/lib/mysql -v zuno-bench-sock:/var/run/mysqld \
  -e MYSQL_ROOT_PASSWORD=zuno -e MYSQL_DATABASE=zuno -e MYSQL_USER=zuno -e MYSQL_PASSWORD=zuno \
  mysql:8.4 --performance-schema=OFF --innodb-buffer-pool-size=512M --max-connections=300 --mysqlx=OFF >/dev/null
until docker exec zuno-bench-mysql mysqladmin ping -h127.0.0.1 -uroot -pzuno --silent >/dev/null 2>&1; do sleep 0.3; done
{ go run ./cmd/zuno schema examples/gacha.zn
  echo "GRANT RELOAD ON *.* TO zuno;" # 更新の記録 (binlog) を、計測のたびに消すため
} | docker exec -i -e MYSQL_PWD=zuno zuno-bench-mysql mysql -uroot zuno
