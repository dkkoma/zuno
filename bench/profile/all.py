"""見本の API 全部について、1 回あたりの命令数と、実行時の検査の数を数える。

どの API にも共通して残っている手間を探すための道具。1 つの API だけで多いものと、区別できるようにする。
検査は、失敗したときの行き先 (rt_panic を呼ぶ場所) へ飛ぶ命令を数える。行き先にある文から、種類とソースの行が分かる。

使い方: 先に bench/mysql.sh、次に bench/all.sh。
環境変数 VALUES=1 なら、代わりに、数と日付を文字に直した回数と、そのうち同じ値をもう一度直した回数を数える。
"""
import base64, bisect, collections, hashlib, hmac, json, os, re, socket, statistics, struct, subprocess, sys, time

where = sys.argv[1]
N = 10
run = str(time.time_ns())[-10:]
VALUES = "VALUES" in os.environ
WATCH = ("zn_rt_format_u63", "zn_rt_put_date") # 直す値は、2 番目の引数 (rsi) にある

class Server:
    def __init__(self, name):
        self.name, self.path = name, f"{where}/{name}"
        self.result = {}
        self.disassemble()
        env = {"PORT": "9000", "TOKEN_KEYS": "1:" + bytes(range(32)).hex(), "MASTER_FILE": where + "/gacha.json",
               "MYSQL_HOST": os.environ["MYSQL_HOST"], "MYSQL_USER": "zuno", "MYSQL_PASSWORD": "zuno",
               "MYSQL_DATABASE": "mail" if name == "mail" else "zuno", "MYSQL_CONNECTIONS": "1"}
        self.log = f"/tmp/{name}.trace"
        self.watch = {a: n for a, n in self.symbols if n in WATCH}
        flags = ["-d", "cpu,nochain", "-dfilter", ",".join(f"{a:#x}+1" for a in self.watch)] if VALUES else ["-d", "exec,nochain"]
        self.qemu = subprocess.Popen(["qemu-x86_64", "-one-insn-per-tb", *flags, self.path], env=env, stdout=subprocess.DEVNULL, stderr=open(self.log, "wb"))
        for _ in range(600):
            try:
                self.conn = socket.create_connection(("127.0.0.1", 9000))
                break
            except OSError:
                time.sleep(0.05)
        self.conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        self.keys = 0

    def disassemble(self):
        text = subprocess.check_output(["x86_64-linux-gnu-objdump", "-d", "-M", "intel", "--no-show-raw-insn", self.path], text=True)
        self.symbols, code = [], []
        for line in text.splitlines():
            if m := re.match(r"([0-9a-f]+) <(.+)>:$", line):
                if not m[2].startswith(".L"):
                    self.symbols.append((int(m[1], 16), m[2]))
            elif m := re.match(r"\s+([0-9a-f]+):\t(\S+)\s*(.*)", line):
                code.append((int(m[1], 16), m[2], m[3]))
        self.addresses = [a for a, _ in self.symbols]
        data = open(self.path, "rb").read()
        sections = subprocess.check_output(["x86_64-linux-gnu-objdump", "-h", self.path], text=True)
        size, vma, off = (int(x, 16) for x in re.search(r"\.rodata\s+(\w+)\s+(\w+)\s+\w+\s+(\w+)", sections).groups())
        traps = {}
        for a, b, c in zip(code, code[1:], code[2:]):
            if c[1] == "jmp" and "<rt_panic>" in c[2] and a[1] == "lea" and b[1] == "mov":
                at = int(re.search(r"# ([0-9a-f]+)", a[2])[1], 16) - vma + off
                traps[a[0]] = data[at:at + int(b[2].split(",")[1], 16)].decode().strip()
        self.checks = {}
        for pc, op, rest in code:
            if op[0] == "j" and (m := re.match(r"([0-9a-f]+)", rest)) and int(m[1], 16) in traps:
                self.checks[pc] = (op, traps[int(m[1], 16)])
        self.text = {pc: (op, rest) for pc, op, rest in code}

    def ask(self, path, body="{}", token=""):
        self.keys += 1
        body = body.encode()
        auth = f"Authorization: Bearer {token}\r\nIdempotency-Key: {run}{self.keys}\r\n" if token else ""
        self.conn.sendall((f"POST {path} HTTP/1.1\r\nHost: game.example.com\r\nUser-Agent: GodotEngine/4.4 (Android)\r\nAccept: */*\r\n"
                           "Content-Type: application/json\r\nX-Forwarded-For: 203.0.113.10\r\nX-Forwarded-Proto: https\r\n"
                           "X-Cloud-Trace-Context: 105445aa7843bc8bf206b12000100000/1\r\n"
                           f"{auth}Content-Length: {len(body)}\r\n\r\n").encode() + body)
        data = b""
        while True:
            data += self.conn.recv(65536)
            head, sep, rest = data.partition(b"\r\n\r\n")
            if sep and len(rest) >= int(re.search(rb"(?i)content-length: *(\d+)", head)[1]):
                break
        assert head.startswith(b"HTTP/1.1 200"), (path, data)
        return json.loads(rest or b"{}")

    def measure(self, label, requests):
        """requests は (path, body, token) の並び。最初の 2 つは慣らし。"""
        for r in requests[:2]:
            self.ask(*r)
        time.sleep(0.1)
        begin = os.path.getsize(self.log)
        for r in requests[2:]:
            self.ask(*r)
        time.sleep(0.1)
        end, n = os.path.getsize(self.log), len(requests) - 2
        with open(self.log, "rb") as f:
            f.seek(begin)
            text = f.read(end - begin)
        if VALUES:
            return self.repeats(label, text, n)
        pcs = collections.Counter(int(x, 16) for x in re.findall(rb"\[[0-9a-f]+/([0-9a-f]+)/", text))
        functions, checks = collections.Counter(), collections.Counter()
        for pc, count in pcs.items():
            functions[self.symbols[bisect.bisect_right(self.addresses, pc) - 1][1]] += count / n
            if pc in self.checks:
                checks[" ".join(self.checks[pc])] += count / n
        self.result[label] = {"total": sum(pcs.values()) / n, "functions": functions, "checks": checks}

    def repeats(self, label, text, n):
        calls = {name: [] for name in WATCH}
        for rsi, rip in re.findall(rb"RSI=(\w+) .*?RIP=(\w+)", text, re.S):
            if int(rip, 16) in self.watch:
                calls[self.watch[int(rip, 16)]].append(int(rsi, 16))
        line = f"{label:16}"
        for name, title in zip(WATCH, ("数", "日付")):
            v = calls[name] # 1 回ごとの呼び出しの数は同じなので、等分すれば 1 回ずつに分かれる
            per = [v[i * len(v) // n:(i + 1) * len(v) // n] for i in range(n)]
            line += f"  {title} {len(v) / n:4.1f} 回 (同じ値 {sum(len(x) - len(set(x)) for x in per) / n:4.1f} 回)"
        print(line, flush=True)

    def close(self):
        self.qemu.kill()
        self.qemu.wait()

result = {}
turns = range(N + 2)

s = Server("bench")
key = struct.pack("<Qq", int(time.time() + 3600) << 8 | 1, 12345678901)
key = base64.urlsafe_b64encode(key + hmac.new(bytes(range(32)), key, hashlib.sha256).digest()).decode()
s.measure("/add", [("/add", '{"a":"12345678901","b":"987654321"}')] * (N + 2))
items = ",".join('{"id":"%d","name":"伝説の剣 No.%d","count":%d,"rare":true}' % (9007199254740993 + i, i, i * 7) for i in range(10))
s.measure("/items", [("/items", '{"items":[' + items + "]}")] * (N + 2))
s.measure("/play", [("/play", '{"stage":12,"score":"123456","combo":34}', key)] * (N + 2))
s.close()
result |= s.result

s = Server("gacha")
device = lambda i: f"device-{run}-{i:04d}-0123456789abcdef"
s.measure("/register", [("/register", json.dumps({"device_key": device(i), "name": "勇者"}, ensure_ascii=False)) for i in turns])
s.measure("/login", [("/login", json.dumps({"device_key": device(i)})) for i in turns])
players = [s.ask("/login", json.dumps({"device_key": device(i)}))["token"] for i in turns]
s.measure("/banners", [("/banners",)] * (N + 2))
s.measure("/bonus", [("/bonus", "{}", p) for p in players])
s.measure("/gacha/draw 1", [("/gacha/draw", '{"banner_id":1,"count":1}', p) for p in players])
s.measure("/gacha/draw 10", [("/gacha/draw", '{"banner_id":1,"count":10}', p) for p in players])
s.measure("/home", [("/home", "{}", p) for p in players])
s.close()
result |= s.result

s = Server("mail")
s.measure("/join", [("/join", json.dumps({"name": f"勇者{run}{i:02d}"}, ensure_ascii=False)) for i in turns])
me = s.ask("/join", json.dumps({"name": f"魔王{run}"}, ensure_ascii=False))["token"]
s.measure("/mail/send", [("/mail/send", json.dumps({"to": f"魔王{run}", "title": "どうぞお使いください", "gems": 1}, ensure_ascii=False), me)] * (N + 2))
s.measure("/mail/list", [("/mail/list", "{}", me)] * (N + 2))
mails = [m["mail_id"] for m in s.ask("/mail/list", "{}", me)["mails"]]
s.measure("/mail/open", [("/mail/open", json.dumps({"mail_id": m}), me) for m in mails])
s.measure("/mail/delete", [("/mail/delete", json.dumps({"mail_id": m}), me) for m in mails])
s.measure("/leave", [("/leave", "{}", s.ask("/join", json.dumps({"name": f"村人{run}{i:02d}"}, ensure_ascii=False))["token"]) for i in turns])
s.close()
result |= s.result
if VALUES:
    sys.exit()

def table(title, which, name, rows):
    """行は種類、列は API。共通して多いものが上に来るように、全体に占める割合の合計で並べる。"""
    m = collections.defaultdict(collections.Counter)
    for api, r in result.items():
        for k, v in r[which].items():
            m[name(k)][api] += v
    share = lambda d: [100 * d[api] / r["total"] for api, r in result.items()]
    print(f"\n{title}\n  本数  中央%  " + " ".join(f"{api[-7:]:>7}" for api in result))
    for k, d in sorted(m.items(), key=lambda x: -sum(share(x[1])))[:rows]:
        print(f"{sum(v >= 0.5 for v in d.values()):6} {statistics.median(share(d)):6.1f}  " + " ".join(f"{d[api]:7.0f}" for api in result) + f"  {k}")

kind = lambda k: re.sub(r"\d+ 個", "", k.split("実行時エラー: ")[-1])
print("全体           " + " ".join(f"{r['total']:7.0f}" for r in result.values()))
table("検査の種類", "checks", kind, 20)
table("検査のあるファイル", "checks", lambda k: k.split()[1].split(":")[0], 20)
table("関数", "functions", lambda k: k, 60)
