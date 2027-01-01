"""1 リクエストあたりの実行命令数を、関数ごとに数える。

QEMU に 1 命令ずつ記録させる。32 接続から同時に送ることを 3 回繰り返し、平均を取る。
使い方: profile.py サーバー [/add | /items | /play]
"""
import base64, bisect, collections, hashlib, hmac, os, re, socket, struct, subprocess, sys, time

server, path = sys.argv[1], sys.argv[2]
CONNS, ROUNDS = 32, 3
N = CONNS * ROUNDS
if path == "/add":
    body = '{"a":"12345678901","b":"987654321"}'
elif path == "/play":
    body = '{"stage":12,"score":"123456","combo":34}'
else:
    body = '{"items":[' + ",".join(
        '{"id":"%d","name":"伝説の剣 No.%d","count":%d,"rare":%s}' % (9007199254740993 + i, i, i * 7, "true" if i % 3 == 0 else "false")
        for i in range(10)) + "]}"
body = body.encode()
KEY = bytes(range(32))
token = struct.pack("<Qq", int(time.time() + 3600) << 8 | 1, 12345678901)
token = base64.urlsafe_b64encode(token + hmac.new(KEY, token, hashlib.sha256).digest()).decode()
auth = f"Authorization: Bearer {token}\r\n" if path == "/play" else ""
request = (f"POST {path} HTTP/1.1\r\nHost: game.example.com\r\nUser-Agent: GodotEngine/4.4 (Android)\r\nAccept: */*\r\n"
           "Content-Type: application/json\r\nX-Forwarded-For: 203.0.113.10\r\nX-Forwarded-Proto: https\r\n"
           "X-Cloud-Trace-Context: 105445aa7843bc8bf206b12000100000/1\r\n"
           f"{auth}Content-Length: {len(body)}\r\n\r\n").encode() + body

symbols = []
for line in subprocess.check_output(["x86_64-linux-gnu-nm", "-C", server], text=True).splitlines():
    f = line.split(None, 2)
    if len(f) == 3 and f[1] in "tT" and not f[2].startswith(".L"):
        symbols.append((int(f[0], 16), f[2]))
symbols.sort()
addresses = [a for a, _ in symbols]

log = "/tmp/trace"
qemu = subprocess.Popen(["qemu-x86_64", "-one-insn-per-tb", "-d", "exec,nochain", "-D", log, server],
                        env={"PORT": "9000", "GOMAXPROCS": "1", "TOKEN_KEYS": "1:" + KEY.hex()}, stdout=subprocess.DEVNULL)
for _ in range(200):
    try:
        conns = [socket.create_connection(("127.0.0.1", 9000)) for _ in range(CONNS)]
        break
    except OSError:
        time.sleep(0.05)

def ask():
    for conn in conns:
        conn.sendall(request)
    for conn in conns:
        data = conn.recv(65536)
        assert data.startswith(b"HTTP/1.1 200"), data

for _ in range(2):
    ask()
time.sleep(0.3)
start = os.path.getsize(log)
for _ in range(ROUNDS):
    ask()
time.sleep(0.3)
end = os.path.getsize(log)
qemu.kill()

counts = collections.Counter()
per_pc = collections.Counter()
with open(log, "rb") as f:
    f.seek(start)
    for m in re.finditer(rb"\[[0-9a-f]+/([0-9a-f]+)/", f.read(end - start)):
        pc = int(m.group(1), 16)
        per_pc[pc] += 1
        i = bisect.bisect_right(addresses, pc) - 1
        counts[symbols[i][1] if i >= 0 else "?"] += 1
total = sum(counts.values())
print(f"{os.path.basename(server)} {path}: 1 リクエストあたり {total / N:.0f} 命令")
for name, n in counts.most_common(int(sys.argv[3]) if len(sys.argv) > 3 else 22):
    print(f"  {n / N:8.0f}  {n / total:5.1%}  {name}")
if "ANNOTATE" in os.environ:  # 空白で区切った関数名。命令ごとの回数も出す
    from annotate import annotate
    annotate(server, per_pc, N, os.environ["ANNOTATE"].split())
