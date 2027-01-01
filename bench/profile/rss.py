"""サーバー自身が使っているメモリを数える部品。

単独で動かすと、PID のメモリと、開いているファイルの数を、秒ごとに書き続ける: rss.py PID 秒
"""
import os,re,struct,sys,time
def mem(pid):
    """ファイルから読んだページと、0 でない中身のあるページを数える (KiB)。"""
    total=0; rss=0; zero=bytes(4096)
    fd=open(f"/proc/{pid}/mem","rb",0); pm=open(f"/proc/{pid}/pagemap","rb",0); cur=None
    for l in open(f"/proc/{pid}/smaps"):
        m=re.match(r"^([0-9a-f]+)-([0-9a-f]+) (\S+) \S+ \S+ (\d+)",l)
        if m: cur=(int(m[1],16),int(m[2],16),m[3],int(m[4]),l.split()[5] if len(l.split())>5 else "")
        elif l.startswith("Rss:"):
            v=int(l.split()[1]); rss+=v
            if "NATIVE" not in os.environ and cur[0]>=0x800000000000: continue
            if v==0 or "[v" in cur[4]: continue
            if cur[3] and "w" not in cur[2]: total+=v; continue
            for at in range(cur[0],cur[1],1<<20):
                size=min(1<<20,cur[1]-at)
                pm.seek(at//4096*8); flags=struct.unpack(f"<{size//4096}Q",pm.read(size//4096*8))
                for k,f in enumerate(flags):
                    if f>>63:
                        fd.seek(at+k*4096)
                        try: total+=4*(fd.read(4096)!=zero)
                        except OSError: pass # 調べている間に、OS へ返された
    return total,rss
if __name__=="__main__":
    while True:
        try: total,rss=mem(sys.argv[1]); files=len(os.listdir(f"/proc/{sys.argv[1]}/fd"))
        except (FileNotFoundError,ProcessLookupError): sys.exit("サーバーがいません")
        print(time.strftime("%H:%M:%S"),f"{total:7} KiB (全体 {rss})  ファイル {files}",flush=True)
        time.sleep(float(sys.argv[2]))
