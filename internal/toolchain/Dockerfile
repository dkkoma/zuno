# 開発とテストに使う道具。生成したプログラムには入らない。
#   binutils: アセンブラとリンカ
#   zstd:     自作の zstd が正しいかを、本家と比べる
#   qemu-user, python3: 命令数を数える (bench/profile)。新しい CPU の命令のテストにも使う
FROM debian:stable-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends binutils-x86-64-linux-gnu zstd qemu-user python3 \
 && rm -rf /var/lib/apt/lists/*
