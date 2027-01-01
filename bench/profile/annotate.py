"""番地ごとの実行回数から、命令の種類別の集計と、指定した関数の命令ごとの回数を出す。"""
import collections, re, subprocess


def annotate(server, counts, N, names):
    text = subprocess.check_output(["x86_64-linux-gnu-objdump", "-d", "-Mintel", "--no-show-raw-insn", server], text=True)
    kinds = collections.Counter(); cur = ""; keep = collections.defaultdict(list)
    for line in text.splitlines():
        m = re.match(r"^[0-9a-f]+ <(.+)>:", line)
        if m:
            if not m.group(1).startswith(".L"): cur = m.group(1)
            continue
        m = re.match(r"^\s+([0-9a-f]+):\t(\S+)\s*(.*)", line)
        if not m: continue
        n = counts.get(int(m.group(1),16),0)
        if n:
            op = m.group(2); a = m.group(3)
            k = op
            if op == "mov": k = "mov 書く" if a.split(",")[0].endswith("]") else "mov 読む" if "[" in a else "mov 数" if re.search(r",(0x|-)", a) else "mov レジスタ"
            kinds[k] += n
            keep[cur].append("%7.1f  %s %s" % (n/N, op, a))
    t = sum(kinds.values())
    print("種類:", "  ".join("%s %.0f(%.0f%%)" % (k, n/N, 100*n/t) for k,n in kinds.most_common(28)))
    for name in names:
        print("==", name); print("\n".join(keep[name]))
