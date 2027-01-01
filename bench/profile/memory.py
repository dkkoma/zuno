"""サーバー自身が使っているメモリを数える。使い方: memory.py 接続数 サーバー...

Rosetta を通すと、RSS には変換の分 (0x800000000000 以上の番地) と、起動時に 0 を書き込んだだけの
場所が含まれてしまう。そこで、ファイルから読んだページと、0 でない中身のあるページだけを数える。
変換なしで動くサーバーには、環境変数 NATIVE=1 を付ける。
"""
import os,socket,subprocess,sys,time
from rss import mem
n=int(sys.argv[1]); out=[]
import resource; resource.setrlimit(resource.RLIMIT_NOFILE,(60000,60000))
req=b'POST /add HTTP/1.1\r\nHost: game.example.com\r\nContent-Type: application/json\r\nContent-Length: 33\r\n\r\n{"a":"12345678901","b":"98765432"}'
body=b'{"a":"12345678901","b":"98765432"}'
req=b'POST /add HTTP/1.1\r\nHost: game.example.com\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n'%len(body)+body
for s in sys.argv[2:]:
    p=subprocess.Popen([s],env={"PORT":"9000","GOMAXPROCS":"1","TOKEN_KEYS":"1:"+bytes(range(32)).hex()},stdout=subprocess.DEVNULL)
    for _ in range(200):
        try: c=socket.create_connection(("127.0.0.1",9000)); break
        except OSError: time.sleep(.02)
    time.sleep(.2); m0=mem(p.pid); cs=[]
    for i in range(n):
        c=socket.create_connection(("127.0.0.1",9000)); c.sendall(req); assert c.recv(4096).startswith(b"HTTP/1.1 200"); cs.append(c)
    m1=mem(p.pid); print(f"{os.path.basename(s):14} 起動直後 {m0[0]:7} KiB (全体 {m0[1]})   +{n} 接続 {m1[0]:7} KiB (全体 {m1[1]})")
    p.kill(); p.wait()
    for c in cs: c.close()
