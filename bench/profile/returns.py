"""CPU が、関数の戻り先の予測を外すはずの回数を数える。

CPU は call のたびに戻り先を内部に積み、ret のときに 1 つ取り出して、先回りして進む。
実行した命令の記録から同じことを真似て、実際の行き先と比べる。スタックを取り替えると外れやすい。
間接の jmp と call は、同じ場所から前回と同じ所へ飛んだかどうかだけを見る (本物はもっと賢い)。
"""
import collections, re, subprocess

def returns(server, trace, n, name, depth=16):
    kinds, after, before = {}, {}, None
    for line in subprocess.check_output(["x86_64-linux-gnu-objdump", "-d", "--no-show-raw-insn", server], text=True).splitlines():
        m = re.match(r"\s*([0-9a-f]+):\s+(\w+)\s*(\S*)", line)
        if not m:
            continue
        after[before] = before = int(m[1], 16)  # 1 つ前の命令の、次の番地
        if m[2] in ("call", "ret", "jmp"):
            kinds[int(m[1], 16)] = (m[2], m[3].startswith("*"))
    stack = collections.deque(maxlen=depth)
    last, wrong, total = {}, collections.Counter(), 0
    for i in range(len(trace) - 1):
        kind = kinds.get(trace[i])
        if not kind:
            continue
        op, indirect = kind
        to = trace[i + 1]
        if op == "ret":
            total += 1
            if not stack or stack.pop() != to:
                wrong["ret", name(trace[i]), name(to)] += 1
        elif indirect:
            if last.get(trace[i], to) != to:
                wrong["間接 " + op, name(trace[i]), name(to)] += 1
            last[trace[i]] = to
        if op == "call":
            stack.append(after[trace[i]])
    print(f"戻り先の予測: 1 回あたり {total / n:.1f} 回戻り、{sum(c for k, c in wrong.items() if k[0] == 'ret') / n:.1f} 回外れる")
    for (op, a, b), c in wrong.most_common(25):
        print(f"  {c / n:6.2f}  {op}  {a} -> {b}")
