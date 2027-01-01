# SDK の試験 (TestGodot) で使う、画面なしの Godot。作らなければ、その試験は飛ばされる。
#
#   docker build -t zuno-godot:1 internal/sdk
FROM debian:trixie-slim
ARG VERSION=4.8-stable
RUN apt-get update -qq && apt-get install -y -qq --no-install-recommends libfontconfig1 ca-certificates curl unzip \
 && arch=$(uname -m | sed 's/aarch64/arm64/') \
 && curl -sSfLo /tmp/godot.zip "https://github.com/godotengine/godot/releases/download/$VERSION/Godot_v${VERSION}_linux.$arch.zip" \
 && unzip -q /tmp/godot.zip -d /tmp && mv "/tmp/Godot_v${VERSION}_linux.$arch" /usr/local/bin/godot \
 && rm -rf /tmp/godot.zip /var/lib/apt/lists/*
