package codegen

// ここは、zuno では書けない (または書くと遅い) 部分だけを手書きした
// アセンブリ。残りのランタイムは internal/runtime にあり、zuno で書いてある。
//
// 名前の付け方: zn_ は zuno の関数、g_ は zuno のグローバル変数。

const startup = `.intel_syntax noprefix
.global _start

.text
# OS が最初に実行する場所。
_start:
  mov [rip + g_rt_start_sp], rsp    # 環境変数は、最初のスタックの上にある
  lea rax, [rsp - 4194304]          # 関数呼び出しの深さは 4 MiB 分まで
  mov [rip + g_rt_stack_limit], rax
  lea rax, [rip + rt_arena_memory]
  mov [rip + g_rt_arena_base], rax
  mov [rip + g_rt_arena], rax
  add rax, 4194304
  mov [rip + g_rt_arena_end], rax
  call zn_main
  xor edi, edi                      # 終了コード 0
  mov eax, 231                      # exit_group
  syscall

# アリーナから rax バイトを確保し、場所を rax に返す。
# 位置を進めるだけ。個別の解放はなく、リクエストごとに全体を巻き戻す。
rt_alloc:
  add rax, 7                        # 8 の倍数に切り上げる
  and rax, -8
  mov rcx, [rip + g_rt_arena]
  mov rdx, [rip + g_rt_arena_end]
  sub rdx, rcx
  cmp rax, rdx
  ja 1f
  add rax, rcx
  mov [rip + g_rt_arena], rax
  mov rax, rcx
  ret
1:
  lea rsi, [rip + rt_msg_memory]
  mov edx, offset rt_msg_memory_end - rt_msg_memory

# 実行時エラー。rsi と rdx のメッセージを標準エラー出力に書いて中断する。
rt_panic:
  mov edi, 2
  mov r8, rdx
  call zn_rt_write
  mov qword ptr [rip + g_rt_fail_name + 8], 0   # 名前なし = 内部エラー

# 実行を中断し、rt_try の直後に戻る。戻る場所がなければ終了する。
rt_throw:
  mov rsp, [rip + g_rt_catch]
  test rsp, rsp
  jz 1f
  mov eax, 1                        # true: 失敗した
  jmp rt_try_end
1:
  mov edi, 1                        # 終了コード 1
  mov eax, 231
  syscall

# rsi から rdi へ rdx バイトをコピーする。
# 前へずらす (rdi < rsi) なら、範囲が重なっていてもよい。
rt_copy:
  cmp rdx, 16
  jb 2f
  movdqu xmm1, [rsi + rdx - 16]     # 最後の 16 バイトは先に読んでおく
  lea r8, [rdi + rdx - 16]
1:
  movdqu xmm0, [rsi]
  movdqu [rdi], xmm0
  add rsi, 16
  add rdi, 16
  cmp rdi, r8
  jb 1b
  movdqu [r8], xmm1
  ret
2:
  cmp edx, 8
  jb 3f
  mov rax, [rsi]
  mov rcx, [rsi + rdx - 8]
  mov [rdi], rax
  mov [rdi + rdx - 8], rcx
  ret
3:
  cmp edx, 4
  jb 4f
  mov eax, [rsi]
  mov ecx, [rsi + rdx - 4]
  mov [rdi], eax
  mov [rdi + rdx - 4], ecx
  ret
4:
  test edx, edx                     # 1 から 3 バイト。先頭、中央、末尾で全部になる
  jz 5f
  movzx eax, byte ptr [rsi]
  movzx ecx, byte ptr [rsi + rdx - 1]
  mov r8d, edx
  shr r8d, 1
  movzx esi, byte ptr [rsi + r8]
  mov [rdi + r8], sil
  mov [rdi], al
  mov [rdi + rdx - 1], cl
5:
  ret

# rsi の r8 バイトを、rdi に 16 進の小文字で書く。8 バイト以上なら一度に何桁も計算する。
# 4 ビットずつを 1 バイトずつに分け、'0' を足し、10 以上の桁にだけ、'a' との差の 39 を足す。
.macro HEX_DIGITS r                 # xmm2: 0x0f の並び、xmm3: 9 の並び、xmm4: 39、xmm5: '0'
  movdqa xmm6, \r
  pcmpgtb xmm6, xmm3
  pand xmm6, xmm4
  paddb \r, xmm5
  paddb \r, xmm6
.endm
rt_hex:
  cmp r8, 8
  jb 3f
  movdqa xmm2, [rip + rt_x0f]
  movdqa xmm3, [rip + rt_x09]
  movdqa xmm4, [rip + rt_x27]
  movdqa xmm5, [rip + rt_x30]
  lea rcx, [rsi + r8 - 8]           # 最後の 8 バイト。端数は、前と重ねて書く
  movq xmm7, [rcx]
  lea rdx, [rdi + r8 * 2 - 16]
  lea rcx, [rsi + r8 - 16]
1:
  cmp rsi, rcx
  ja 2f
  movdqu xmm0, [rsi]
  movdqa xmm1, xmm0
  psrlw xmm1, 4
  pand xmm0, xmm2
  pand xmm1, xmm2
  HEX_DIGITS xmm0
  HEX_DIGITS xmm1
  movdqa xmm6, xmm1
  punpcklbw xmm1, xmm0
  punpckhbw xmm6, xmm0
  movdqu [rdi], xmm1
  movdqu [rdi + 16], xmm6
  add rsi, 16
  add rdi, 32
  jmp 1b
2:
  add rcx, 16                       # 元の終わり
  cmp rsi, rcx
  je 5f
  lea rax, [rcx - 8]
  cmp rsi, rax
  ja 7f
  movq xmm0, [rsi]                  # 残りが 8 バイト以上
  call 6f
  movdqu [rdi], xmm0
  cmp rdi, rdx
  je 5f
7:
  movdqa xmm0, xmm7
  call 6f
  movdqu [rdx], xmm0
5:
  ret
6:                                  # xmm0 の 8 バイトを 16 文字にする
  movdqa xmm1, xmm0
  psrlw xmm1, 4
  punpcklbw xmm1, xmm0
  pand xmm1, xmm2
  movdqa xmm0, xmm1
  HEX_DIGITS xmm0
  ret
3:                                  # 8 バイト未満は 1 バイトずつ
  lea rcx, [rip + rt_hex_digits]
4:
  test r8, r8
  jz 5b
  movzx eax, byte ptr [rsi]
  mov edx, eax
  shr eax, 4
  and edx, 15
  movzx eax, byte ptr [rcx + rax]
  movzx edx, byte ptr [rcx + rdx]
  mov [rdi], al
  mov [rdi + 1], dl
  inc rsi
  add rdi, 2
  dec r8
  jmp 4b

# ここから下は SIMD。16 バイトを一度に調べ、条件に合う場所をビットの並びで得る。
# どれも rdi から調べ始め、見つけた場所を rax に返す。16 バイト単位で読むので、
# データの後ろに余白が必要。必ず見つかるよう、サーバーは末尾に 0 を置いている。

# " か \ か、0x20 未満か、0x80 以上。符号付きで比べると、0x80 以上は負の数なので
# 「0x20 より小さい」の 1 回で両方を調べられる。
rt_scan_json:
  mov rax, rdi
  movdqa xmm3, [rip + rt_x20]
  movdqa xmm4, [rip + rt_quote]
  movdqa xmm5, [rip + rt_backslash]
1:
  movdqu xmm0, [rax]
  movdqa xmm1, xmm3
  movdqa xmm2, xmm0
  pcmpgtb xmm1, xmm0
  pcmpeqb xmm2, xmm4
  pcmpeqb xmm0, xmm5
  por xmm1, xmm2
  por xmm0, xmm1
  pmovmskb ecx, xmm0
  add rax, 16
  test ecx, ecx
  jz 1b
  bsf ecx, ecx
  lea rax, [rax + rcx - 16]
  ret

# 0x20 以下か、? (パスの終わり)。
rt_scan_path:
  movdqa xmm2, [rip + rt_question]
  jmp 9f
# 0x20 以下か、コロン。
rt_scan_name:
  movdqa xmm2, [rip + rt_colon]
9:
  mov rax, rdi
1:
  movdqu xmm0, [rax]
  movdqa xmm1, [rip + rt_x20]
  pminub xmm1, xmm0
  pcmpeqb xmm1, xmm0                # min(x, 0x20) == x なら 0x20 以下
  pcmpeqb xmm0, xmm2
  por xmm0, xmm1
  pmovmskb ecx, xmm0
  add rax, 16
  test ecx, ecx
  jz 1b
  bsf ecx, ecx
  lea rax, [rax + rcx - 16]
  ret

# 0x1f 以下。
rt_scan_line:
  mov rax, rdi
1:
  movdqu xmm0, [rax]
  movdqa xmm1, [rip + rt_x1f]
  pminub xmm1, xmm0
  pcmpeqb xmm1, xmm0
  pmovmskb ecx, xmm1
  add rax, 16
  test ecx, ecx
  jz 1b
  bsf ecx, ecx
  lea rax, [rax + rcx - 16]
  ret

# rsi から rdi へ最大 r8 バイトを、" と \ と 0x1f 以下の手前までコピーする。
# コピーした長さを rax に返す。書き込み先には 16 バイトの余白が必要。
rt_copy_plain:
  xor eax, eax
  movdqa xmm3, [rip + rt_x1f]
  movdqa xmm4, [rip + rt_quote]
  movdqa xmm5, [rip + rt_backslash]
1:
  cmp rax, r8
  jae 3f
  lea rcx, [rsi + rax]
  and ecx, 4095
  cmp ecx, 4080
  ja 4f                             # ページの境目。先のメモリは読めないかもしれない
  movdqu xmm0, [rsi + rax]
  movdqu [rdi + rax], xmm0
  movdqa xmm1, xmm3
  movdqa xmm2, xmm0
  pminub xmm1, xmm0
  pcmpeqb xmm1, xmm0
  pcmpeqb xmm2, xmm4
  pcmpeqb xmm0, xmm5
  por xmm1, xmm2
  por xmm0, xmm1
  pmovmskb ecx, xmm0
  test ecx, ecx
  jnz 2f
  add rax, 16
  jmp 1b
2:
  bsf ecx, ecx
  add rax, rcx
3:
  cmp rax, r8
  cmova rax, r8
  ret
4:
  movzx ecx, byte ptr [rsi + rax]   # 境目だけは 1 バイトずつ
  cmp ecx, 0x1f
  jbe 3b
  cmp ecx, '"'
  je 3b
  cmp ecx, 0x5c
  je 3b
  mov [rdi + rax], cl
  inc rax
  jmp 1b

.section .rodata
.balign 16
rt_x20: .fill 16, 1, 0x20
rt_x1f: .fill 16, 1, 0x1f
rt_quote: .fill 16, 1, 0x22
rt_backslash: .fill 16, 1, 0x5c
rt_colon: .fill 16, 1, 0x3a
rt_question: .fill 16, 1, 0x3f
rt_x0f: .fill 16, 1, 0x0f
rt_x09: .fill 16, 1, 9
rt_x27: .fill 16, 1, 39
rt_x30: .fill 16, 1, 0x30
rt_hex_digits: .ascii "0123456789abcdef"
rt_msg_memory: .ascii "実行時エラー: アリーナのメモリ上限を超えました\n"
rt_msg_memory_end:

.section .bss
.balign 4096
rt_arena_memory: .zero 4194304

.text
`

// try は、API を持つプログラムにだけ入る。
const try = `
# zn_rt_call(rax) を呼ぶ。最後まで進めば 0、途中で中断したら 1 を返す。
rt_try:
  push rbp
  push rbx
  push r12
  push r13
  push r14
  push r15
  mov [rip + g_rt_catch], rsp       # 中断したときに戻る場所
  mov rdi, rax
  call zn_rt_call
  xor eax, eax
rt_try_end:
  mov qword ptr [rip + g_rt_catch], 0
  pop r15
  pop r14
  pop r13
  pop r12
  pop rbx
  pop rbp
RETURN_FROM_TRY

# 今の続きを rdi の場所に覚え、rsi が指す別のスタックの続きから再開する。
# 関数は rbx, rbp, r12 から r15 を元に戻す約束なので、それだけを積んでおけばよい。
# 新しいスタックには、0 を 6 個と、最初に実行する番地を積んでおく。
rt_switch_stack:
  push rbp
  push rbx
  push r12
  push r13
  push r14
  push r15
  mov [rdi], rsp
  mov rsp, rsi
  pop r15
  pop r14
  pop r13
  pop r12
  pop rbx
  pop rbp
  pop rcx                           # ret を使わない理由は codegen.go の jumpBack
  jmp rcx

# C の約束で作られた関数 rdi(rsi, r8) を呼ぶ。相手は、スタックが 16 の倍数にそろっていると思っている。
rt_call_clock:
  mov rax, rdi
  mov rdi, rsi
  mov rsi, r8
  push rbp
  mov rbp, rsp
  and rsp, -16
  call rax
  cdqe                              # 結果は 32 ビット
  mov rsp, rbp
  pop rbp
  ret

# rsi の 32 バイトを、4 バイトごとに順番を逆にして rdi に書く。
rt_swap_words:
  movdqu xmm0, [rsi]
  movdqu xmm1, [rsi + 16]
.macro SWAP_WORDS r
  movdqa xmm2, \r                   # 2 バイトごとに入れ替えてから、その中を入れ替える
  psrlw xmm2, 8
  psllw \r, 8
  por \r, xmm2
  pshuflw \r, \r, 0xb1
  pshufhw \r, \r, 0xb1
.endm
  SWAP_WORDS xmm0
  SWAP_WORDS xmm1
  movdqu [rdi], xmm0
  movdqu [rdi + 16], xmm1
  ret

# base64 (URL 用) の 64 文字 rsi を、48 バイトに戻して rdi に書く。使えない文字があれば 1 を返す。
# 後ろに 2 バイト余分に書く。文字の種類ごとに「範囲に入るか」を調べ、値との差を足す。
.macro BASE64_RANGE low, high, diff # low より大きく、high より小さい文字
  movdqa xmm1, xmm0
  movdqa xmm2, [rip + \high]
  pcmpgtb xmm1, [rip + \low]
  pcmpgtb xmm2, xmm0
  pand xmm1, xmm2
  por xmm3, xmm1                    # xmm3: 使える文字の印
  pand xmm1, [rip + \diff]
  por xmm4, xmm1                    # xmm4: 値との差
.endm
.macro BASE64_ONE char, diff
  movdqa xmm1, xmm0
  pcmpeqb xmm1, [rip + \char]
  por xmm3, xmm1
  pand xmm1, [rip + \diff]
  por xmm4, xmm1
.endm
.macro BASE64_STORE off             # 下の 8 バイトにある 24 ビット 2 つを、6 バイトにする
  movq rax, xmm0
  mov ecx, eax
  shr rax, 32
  shl rcx, 24
  or rax, rcx
  shl rax, 16
  bswap rax
  mov [rdi + \off], rax
.endm
rt_unbase64:
  pcmpeqd xmm5, xmm5
  lea rdx, [rsi + 64]
1:
  movdqu xmm0, [rsi]
  pxor xmm3, xmm3
  pxor xmm4, xmm4
  BASE64_RANGE rt_b64_upper, rt_b64_upper_end, rt_b64_upper_diff
  BASE64_RANGE rt_b64_lower, rt_b64_lower_end, rt_b64_lower_diff
  BASE64_RANGE rt_b64_digit, rt_b64_digit_end, rt_b64_digit_diff
  BASE64_ONE rt_b64_minus, rt_b64_minus_diff
  BASE64_ONE rt_b64_under, rt_b64_under_diff
  pand xmm5, xmm3
  paddb xmm0, xmm4
  movdqa xmm1, xmm0                 # 6 ビット 2 つを 12 ビットに、それ 2 つを 24 ビットに
  pand xmm1, [rip + rt_b64_even]
  psllw xmm1, 6
  psrlw xmm0, 8
  por xmm0, xmm1
  pmaddwd xmm0, [rip + rt_b64_pair]
  BASE64_STORE 0
  psrldq xmm0, 8
  BASE64_STORE 6
  add rsi, 16
  add rdi, 12
  cmp rsi, rdx
  jb 1b
  pmovmskb ecx, xmm5
  xor eax, eax
  cmp ecx, 0xffff
  setne al
  ret

.section .rodata
.balign 16
rt_b64_upper: .fill 16, 1, 'A' - 1
rt_b64_upper_end: .fill 16, 1, 'Z' + 1
rt_b64_upper_diff: .fill 16, 1, -65
rt_b64_lower: .fill 16, 1, 'a' - 1
rt_b64_lower_end: .fill 16, 1, 'z' + 1
rt_b64_lower_diff: .fill 16, 1, -71
rt_b64_digit: .fill 16, 1, '0' - 1
rt_b64_digit_end: .fill 16, 1, '9' + 1
rt_b64_digit_diff: .fill 16, 1, 4
rt_b64_minus: .fill 16, 1, '-'
rt_b64_minus_diff: .fill 16, 1, 17
rt_b64_under: .fill 16, 1, '_'
rt_b64_under_diff: .fill 16, 1, -32
rt_b64_even: .fill 8, 2, 0x00ff
rt_b64_pair: .fill 4, 4, 0x00011000
.text

# CPU に SHA-256 専用の命令 (と、一緒に使う SSSE3、SSE4.1) があれば 1 を返す。
rt_cpu_has_sha:
  push rbx                          # cpuid は rbx を書き換える
  xor eax, eax
  cpuid
  cmp eax, 7                        # 調べられる項目の最大の番号
  jb 1f
  mov eax, 1
  cpuid
  and ecx, 0x80200
  cmp ecx, 0x80200
  jne 1f
  mov eax, 7
  xor ecx, ecx
  cpuid
  shr ebx, 29
  and ebx, 1
  mov eax, ebx
  pop rbx
  ret
1:
  xor eax, eax
  pop rbx
  ret

# 4 回分の計算をする。m は、混ぜ込む 16 バイト。
.macro SHA_ROUNDS i, m
  movdqu xmm0, [r8 + 16 * \i]
  paddd xmm0, \m
  sha256rnds2 xmm2, xmm1
  pshufd xmm0, xmm0, 0x0e
  sha256rnds2 xmm1, xmm2
.endm

# 次に混ぜ込む 16 バイトを、直前の 64 バイト (a が一番古い) から作って a に入れる。
.macro SHA_NEXT i, a, b, c, d
  sha256msg1 \a, \b
  movdqa xmm7, \d
  palignr xmm7, \c, 4
  paddd \a, xmm7
  sha256msg2 \a, \d
  SHA_ROUNDS \i, \a
.endm

# rdi の状態に、rsi の 64 バイトを混ぜ込む。r8 は定数の表。
# 命令の都合で、状態を [a b e f] と [c d g h] の組に並べ替えて計算する。
rt_sha_block:
  cmp qword ptr [rip + g_rt_sha_fast], 0
  je rt_sha_plain
  movdqu xmm1, [rdi]
  movdqu xmm2, [rdi + 16]
  pshufd xmm1, xmm1, 0xb1
  pshufd xmm2, xmm2, 0x1b
  movdqa xmm7, xmm1
  palignr xmm1, xmm2, 8
  pblendw xmm2, xmm7, 0xf0
  movdqa xmm8, xmm1
  movdqa xmm9, xmm2

  movdqa xmm0, [rip + rt_sha_swap]
  movdqu xmm3, [rsi]
  movdqu xmm4, [rsi + 16]
  movdqu xmm5, [rsi + 32]
  movdqu xmm6, [rsi + 48]
  pshufb xmm3, xmm0
  pshufb xmm4, xmm0
  pshufb xmm5, xmm0
  pshufb xmm6, xmm0
  SHA_ROUNDS 0, xmm3
  SHA_ROUNDS 1, xmm4
  SHA_ROUNDS 2, xmm5
  SHA_ROUNDS 3, xmm6
  SHA_NEXT 4, xmm3, xmm4, xmm5, xmm6
  SHA_NEXT 5, xmm4, xmm5, xmm6, xmm3
  SHA_NEXT 6, xmm5, xmm6, xmm3, xmm4
  SHA_NEXT 7, xmm6, xmm3, xmm4, xmm5
  SHA_NEXT 8, xmm3, xmm4, xmm5, xmm6
  SHA_NEXT 9, xmm4, xmm5, xmm6, xmm3
  SHA_NEXT 10, xmm5, xmm6, xmm3, xmm4
  SHA_NEXT 11, xmm6, xmm3, xmm4, xmm5
  SHA_NEXT 12, xmm3, xmm4, xmm5, xmm6
  SHA_NEXT 13, xmm4, xmm5, xmm6, xmm3
  SHA_NEXT 14, xmm5, xmm6, xmm3, xmm4
  SHA_NEXT 15, xmm6, xmm3, xmm4, xmm5

  paddd xmm1, xmm8
  paddd xmm2, xmm9
  pshufd xmm1, xmm1, 0x1b           # 元の並びに戻す
  pshufd xmm2, xmm2, 0xb1
  movdqa xmm7, xmm1
  pblendw xmm1, xmm2, 0xf0
  palignr xmm2, xmm7, 8
  movdqu [rdi], xmm1
  movdqu [rdi + 16], xmm2
  ret

# ここからは、専用の命令がない CPU のための計算。
#
# a から h の 8 つの値をかき混ぜることを 64 回繰り返す。本来は毎回
# 「h に g を、g に f を...」とずらすが、代わりに呼ぶ側で名前のほうをずらす。
# 混ぜ込むデータは直前の 16 個しか使わないので、スタックの 64 バイトを使い回す。
.macro SHA_PLAIN_ROUND a, b, c, d, e, f, g, h, i
.if (\i) < 16
  mov r12d, [rsi + 4 * (\i)]
  bswap r12d
.else
  mov r13d, [rsp + 4 * (((\i) + 1) % 16)]    # 15 個前
  mov r14d, r13d
  mov r15d, r13d
  ror r13d, 7
  ror r14d, 18
  shr r15d, 3
  xor r13d, r14d
  xor r13d, r15d
  mov r12d, [rsp + 4 * ((\i) % 16)]          # 16 個前
  add r12d, r13d
  add r12d, [rsp + 4 * (((\i) + 9) % 16)]    # 7 個前
  mov r13d, [rsp + 4 * (((\i) + 14) % 16)]   # 2 個前
  mov r14d, r13d
  mov r15d, r13d
  ror r13d, 17
  ror r14d, 19
  shr r15d, 10
  xor r13d, r14d
  xor r13d, r15d
  add r12d, r13d
.endif
  mov [rsp + 4 * ((\i) % 16)], r12d
  add \h, r12d
  add \h, [rbp + 4 * (\i)]
  mov r13d, \e                      # e を 6, 11, 25 ビット回したものの xor
  ror r13d, 14
  xor r13d, \e
  ror r13d, 5
  xor r13d, \e
  ror r13d, 6
  add \h, r13d
  mov r14d, \f                      # e のビットが 1 なら f、0 なら g を選ぶ
  xor r14d, \g
  and r14d, \e
  xor r14d, \g
  add \h, r14d
  add \d, \h
  mov r13d, \a                      # a を 2, 13, 22 ビット回したものの xor
  ror r13d, 9
  xor r13d, \a
  ror r13d, 11
  xor r13d, \a
  ror r13d, 2
  add \h, r13d
  mov r14d, \a                      # a, b, c の多数決
  mov r15d, \a
  or r14d, \b
  and r15d, \b
  and r14d, \c
  or r14d, r15d
  add \h, r14d
.endm

.macro SHA_PLAIN_8 i
  SHA_PLAIN_ROUND eax, ebx, ecx, edx, r8d, r9d, r10d, r11d, \i
  SHA_PLAIN_ROUND r11d, eax, ebx, ecx, edx, r8d, r9d, r10d, \i+1
  SHA_PLAIN_ROUND r10d, r11d, eax, ebx, ecx, edx, r8d, r9d, \i+2
  SHA_PLAIN_ROUND r9d, r10d, r11d, eax, ebx, ecx, edx, r8d, \i+3
  SHA_PLAIN_ROUND r8d, r9d, r10d, r11d, eax, ebx, ecx, edx, \i+4
  SHA_PLAIN_ROUND edx, r8d, r9d, r10d, r11d, eax, ebx, ecx, \i+5
  SHA_PLAIN_ROUND ecx, edx, r8d, r9d, r10d, r11d, eax, ebx, \i+6
  SHA_PLAIN_ROUND ebx, ecx, edx, r8d, r9d, r10d, r11d, eax, \i+7
.endm

rt_sha_plain:
  push rbp
  push rbx
  push r12
  push r13
  push r14
  push r15
  sub rsp, 64
  mov rbp, r8
  mov eax, [rdi]
  mov ebx, [rdi + 4]
  mov ecx, [rdi + 8]
  mov edx, [rdi + 12]
  mov r8d, [rdi + 16]
  mov r9d, [rdi + 20]
  mov r10d, [rdi + 24]
  mov r11d, [rdi + 28]
  SHA_PLAIN_8 0
  SHA_PLAIN_8 8
  SHA_PLAIN_8 16
  SHA_PLAIN_8 24
  SHA_PLAIN_8 32
  SHA_PLAIN_8 40
  SHA_PLAIN_8 48
  SHA_PLAIN_8 56
  add [rdi], eax
  add [rdi + 4], ebx
  add [rdi + 8], ecx
  add [rdi + 12], edx
  add [rdi + 16], r8d
  add [rdi + 20], r9d
  add [rdi + 24], r10d
  add [rdi + 28], r11d
  add rsp, 64
  pop r15
  pop r14
  pop r13
  pop r12
  pop rbx
  pop rbp
  ret

.section .rodata
.balign 16
rt_sha_swap: .byte 3, 2, 1, 0, 7, 6, 5, 4, 11, 10, 9, 8, 15, 14, 13, 12
.text
`

// noTry は、API のないプログラム用。rt_throw はここには来ない。
const noTry = `
rt_try_end:
  ud2
`
