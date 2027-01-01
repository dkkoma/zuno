"""MySQL を使う API 1 回あたりの、命令数とシステムコールを数える。zuno と Go のどちらにも使える。

bench/mysql.sh で MySQL を準備し、bench/dbload を 1 度動かして、プレイヤーを作っておく。
使い方: db.py サーバー [表示する行数]
環境変数 API=draw (既定) draw10 home で、測る API を選ぶ。ANNOTATE に関数名を並べると、命令ごとの回数も出す。
CONNS は同時に送る人数 (既定 8)。MySQL の接続は 8 本なので、8 より多いと列に並ぶ。
RETURNS=1 なら、CPU が関数の戻り先の予測を外すはずの回数も出す。
"""
import base64, bisect, collections, hashlib, hmac, os, re, socket, struct, subprocess, sys, time

server = sys.argv[1]
API = os.environ.get("API", "draw")
CONNS, ROUNDS = int(os.environ.get("CONNS") or 8), 2 if API == "draw10" else 5
KEY = bytes(range(32))
run = str(time.time_ns())
env = {"PORT": "9000", "TOKEN_KEYS": "1:" + KEY.hex(), "MASTER_FILE": "/g/gacha.json", "MYSQL_HOST": os.environ["MYSQL_HOST"], "GOMAXPROCS": "1",
       "MYSQL_USER": "zuno", "MYSQL_PASSWORD": "zuno", "MYSQL_DATABASE": "zuno", "MYSQL_CONNECTIONS": "8"}
path, body = {"draw": ("/gacha/draw", '{"banner_id":1,"count":1}'), "draw10": ("/gacha/draw", '{"banner_id":1,"count":10}'), "home": ("/home", "{}")}[API]

def token(i):
    b = struct.pack("<QQ", int(time.time() + 3600) << 8 | 1, 7000000000000000000 + i * 12345678901)
    return base64.urlsafe_b64encode(b + hmac.new(KEY, b, hashlib.sha256).digest()).decode()

tokens = [token(i) for i in range(CONNS)]

def request(i, n):
    return (f"POST {path} HTTP/1.1\r\nHost: game.example.com\r\nUser-Agent: GodotEngine/4.4 (Android)\r\nAccept: */*\r\n"
            "Content-Type: application/json\r\nX-Forwarded-For: 203.0.113.10\r\nX-Forwarded-Proto: https\r\n"
            "X-Cloud-Trace-Context: 105445aa7843bc8bf206b12000100000/1\r\n"
            f"Authorization: Bearer {tokens[i]}\r\nIdempotency-Key: {n}\r\nContent-Length: {len(body)}\r\n\r\n{body}").encode()

def measure(flags, log):
    """起動して慣らした後、CONNS 人が同時に ROUNDS 回送る。その間に log に増えた分を返す。"""
    out = open(log, "wb")
    qemu = subprocess.Popen(["qemu-x86_64", *flags, server], env=env, stdout=subprocess.DEVNULL, stderr=out)
    for _ in range(600):
        try:
            conns = [socket.create_connection(("127.0.0.1", 9000)) for _ in range(CONNS)]
            break
        except OSError:
            time.sleep(0.05)
    def ask(n):
        for i, c in enumerate(conns):
            c.sendall(request(i, f"{run[-9:]}{os.path.basename(log)}{n}"))
        for c in conns:
            data = c.recv(65536)
            assert data.startswith(b"HTTP/1.1 200"), data
    for n in range(2):
        ask(n)
    time.sleep(0.3)
    begin = os.path.getsize(log)
    for n in range(2, 2 + ROUNDS):
        ask(n)
    time.sleep(0.05)
    end = os.path.getsize(log)
    qemu.kill()
    qemu.wait()
    with open(log, "rb") as f:
        f.seek(begin)
        return f.read(end - begin)

N = CONNS * ROUNDS
symbols = []
for line in subprocess.check_output(["x86_64-linux-gnu-nm", "-C", server], text=True, stderr=subprocess.DEVNULL).splitlines():
    f = line.split(None, 2)
    if len(f) == 3 and f[1] in "tT" and not f[2].startswith(".L"):
        symbols.append((int(f[0], 16), f[2]))
symbols.sort()
addresses = [a for a, _ in symbols]
trace = [int(pc, 16) for pc in re.findall(rb"\[[0-9a-f]+/([0-9a-f]+)/", measure(["-one-insn-per-tb", "-d", "exec,nochain"], "/tmp/t"))]
per_pc = collections.Counter(trace)
counts = collections.Counter()
for pc, n in per_pc.items():
    i = bisect.bisect_right(addresses, pc) - 1
    counts[symbols[i][1] if i >= 0 else "?"] += n
total = sum(counts.values())
print(f"{os.path.basename(server)} {API}: 1 回あたり {total / N:.0f} 命令")
for name, n in counts.most_common(int(sys.argv[2]) if len(sys.argv) > 2 else 30):
    print(f"  {n / N:8.0f}  {n / total:5.1%}  {name}")
text = measure(["-strace"], "/tmp/s").decode(errors="replace")
calls = collections.Counter(re.findall(r"^\d+ (\w+)\(", text, re.M))
print(f"システムコール: 1 回あたり {sum(calls.values()) / N:.1f} 回  " + "  ".join(f"{k} {v / N:.2f}" for k, v in calls.most_common(8)))
if "RETURNS" in os.environ:
    from returns import returns
    returns(server, trace, N, lambda pc: symbols[max(bisect.bisect_right(addresses, pc) - 1, 0)][1])
if "ANNOTATE" in os.environ:
    from annotate import annotate
    annotate(server, per_pc, N, os.environ["ANNOTATE"].split())
