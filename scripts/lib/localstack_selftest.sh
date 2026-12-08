set -uo pipefail
cd "$(dirname "$0")/../.."
ROOT=$(pwd)
source "$ROOT/scripts/lib/localstack.sh"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/.anotify-localstack-selftest.XXXXXX") || exit 1
trap 'rm -rf "$WORK"' EXIT
FAILED_FILE="$WORK/failed"
: >"$FAILED_FILE"
ok() { echo "  ✅ $1"; }
bad() {
	echo "  ❌ $1" >&2
	echo x >>"$FAILED_FILE"
}
check() {
	if [ "$3" = "$2" ]; then ok "$1（$3）"; else bad "$1（期望「$2」，实际「$3」）"; fi
}
has() {
	case "$2" in
	*"$3"*) ok "$1" ;;
	*) bad "$1（输出里没有「$3」）" ;;
	esac
}
mkmin() {
	local dir=$1
	shift
	mkdir -p "$dir"
	for c in "$@"; do
		[ -e "$dir/$c" ] || ln -sf "$(command -v "$c")" "$dir/$c"
	done
}
fake() {
	local p=$1
	shift
	mkdir -p "$(dirname "$p")"
	printf '#!/bin/bash\n%s\n' "$*" >"$p"
	chmod +x "$p"
}

echo "▶ localstack.sh 自测（私有目录 $WORK）"

echo "① 端口判定：ss 路径（后缀匹配 778 ≠ 7788、[::]:PORT、pid 解析）"
SS_BIN="$WORK/ssbin"
fake "$SS_BIN/ss" 'cat "${FAKE_SS_OUT}"'
mkmin "$SS_BIN" bash awk grep cut sort ps sleep date cat
cat >"$WORK/ss.out" <<'EOF'
State Recv-Q Send-Q Local Address:Port Peer Address:Port Process
LISTEN 0 511 *:7788 *:* users:(("x",pid=4242,fd=6))
LISTEN 0 511 *:778 *:* users:(("y",pid=7171,fd=5))
LISTEN 0 511 [::]:8099 *:* users:(("z",pid=9090,fd=7))
LISTEN 0 511 127.0.0.1:22 *:*
EOF
(
	export PATH="$SS_BIN" FAKE_SS_OUT="$WORK/ss.out"
	if port_busy 7788; then ok "port_busy 7788 命中"; else bad "port_busy 7788 没命中"; fi
	if port_busy 8099; then ok "port_busy 8099 命中（[::]:8099）"; else bad "port_busy 8099 没命中"; fi
	check "port_pids 7788" "4242" "$(port_pids 7788)"
	check "port_pids 8099" "9090" "$(port_pids 8099)"
	check "port_pids 22（行内没有 pid=）" "" "$(port_pids 22)"
	{
		printf 'State Recv-Q Send-Q Local Address:Port Peer Address:Port Process\n'
		printf 'LISTEN 0 511 *:7788 *:* users:(("x",pid=4242,fd=6))\n'
	} >"$WORK/ss2.out"
	export FAKE_SS_OUT="$WORK/ss2.out"
	if port_busy 778; then bad "port_busy 778 误命中 7788（后缀匹配退化了）"; else ok "port_busy 778 不误命中 7788"; fi
	check "port_pids 778 空" "" "$(port_pids 778)"
)

echo "② 端口判定：lsof 回退路径（ss 不在 PATH 上）"
LSOF_BIN="$WORK/lsofbin"
fake "$LSOF_BIN/lsof" 'port=""
for a in "$@"; do
	case "$a" in
	-iTCP:*) port="${a#-iTCP:}" ;;
	esac
done
[ -n "$port" ] || exit 1
pids=$(awk -v p="$port" "\$1==p {print \$2}" "${FAKE_LSOF_OUT}" 2>/dev/null)
[ -n "$pids" ] || exit 1
case " $* " in
*" -t "*) printf "%s\n" "$pids" ;;
esac
exit 0'
mkmin "$LSOF_BIN" bash awk grep cut sort ps pkill sleep date cat
printf '7788 5151\n' >"$WORK/lsof.out"
(
	export PATH="$LSOF_BIN" FAKE_LSOF_OUT="$WORK/lsof.out"
	if port_busy 7788; then ok "lsof 路径 port_busy 7788 命中"; else bad "lsof 路径 port_busy 7788 没命中"; fi
	check "lsof 路径 port_pids 7788" "5151" "$(port_pids 7788)"
	if port_busy 778; then bad "lsof 路径 port_busy 778 误命中 7788"; else ok "lsof 路径 port_busy 778 不误命中 7788"; fi
	: >"$WORK/lsof-empty.out"
	export FAKE_LSOF_OUT="$WORK/lsof-empty.out"
	if port_busy 7788; then bad "lsof 空表却说占用"; else ok "lsof 空表判定空闲"; fi
	check "lsof 空表 port_pids 空" "" "$(port_pids 7788)"
)

echo "③ kill_tree：空 pid / 进程组连带子进程 / 非组长 / 忽略 TERM"
kill_tree "" && ok "空 pid 返回 0" || bad "空 pid 没返回 0"
setsid bash -c 'sleep 300 & echo $! >"$1"; wait' _ "$WORK/child.pid" &
GROUP_PID=$!
sleep 0.5
CHILD_PID=$(cat "$WORK/child.pid" 2>/dev/null)
disown "$GROUP_PID" 2>/dev/null
kill_tree "$GROUP_PID" 1
sleep 0.3
if kill -0 "$GROUP_PID" 2>/dev/null; then bad "组长 $GROUP_PID 还活着"; else ok "组长已被收掉"; fi
if [ -n "$CHILD_PID" ] && kill -0 "$CHILD_PID" 2>/dev/null; then bad "子进程 $CHILD_PID 成了孤儿"; else ok "组内子进程一并收掉"; fi
bash -c 'sleep 300' &
LONE_PID=$!
disown "$LONE_PID" 2>/dev/null
sleep 0.3
kill_tree "$LONE_PID" 1
sleep 0.3
if kill -0 "$LONE_PID" 2>/dev/null; then bad "非组长 pid 没被杀"; else ok "非组长 pid 单杀成功"; fi
setsid bash -c 'trap "" TERM; sleep 300' &
STUBBORN=$!
disown "$STUBBORN" 2>/dev/null
sleep 0.4
t0=$SECONDS
kill_tree "$STUBBORN" 2
used=$((SECONDS - t0))
if [ "$used" -ge 2 ]; then ok "忽略 TERM 时等满 grace（${used}s）"; else bad "忽略 TERM 时没等满 grace（${used}s）"; fi
if kill -0 "$STUBBORN" 2>/dev/null; then bad "忽略 TERM 的进程最终没被 KILL"; else ok "忽略 TERM 的进程最终被 KILL"; fi

echo "④ kill_port：期望命令行过滤（只收自己起的那个）"
KP_BIN="$WORK/kpbin"
mkmin "$KP_BIN" bash awk grep cut sort ps sleep date cat
cp "$LSOF_BIN/lsof" "$KP_BIN/lsof"
bash -c 'exec -a fe-preview sleep 300' &
FE_PID=$!
disown "$FE_PID" 2>/dev/null
sleep 0.3
printf '7788 %s\n' "$FE_PID" >"$WORK/kp.out"
(
	export PATH="$KP_BIN" FAKE_LSOF_OUT="$WORK/kp.out"
	kill_port 7788 'go run ./cmd/server'
	sleep 0.2
	if kill -0 "$FE_PID" 2>/dev/null; then ok "命令行不匹配时不杀"; else bad "命令行不匹配却被杀了"; fi
	kill_port 7788 fe-preview
	sleep 0.3
	if kill -0 "$FE_PID" 2>/dev/null; then bad "命令行匹配时没杀掉"; else ok "命令行匹配时 TERM 掉"; fi
)
kill -KILL "$FE_PID" 2>/dev/null
wait "$FE_PID" 2>/dev/null

echo "⑤ wait_http：200/302 可达、404 与预算耗尽、quiet 契约、delay"
CURL_BIN="$WORK/curlbin"
mkmin "$CURL_BIN" bash sleep date cat
fake "$CURL_BIN/curl" 'printf "%s" "${FAKE_CURL_CODE:-000}"'
(
	export PATH="$CURL_BIN"
	export FAKE_CURL_CODE=200
	out=$(wait_http http://x 5 1 0 标签 0)
	check "200 返回" "0" "$?"
	has "200 打成功行" "$out" "✅ 标签可达"
	out=$(wait_http http://x 5 1 0 标签 1)
	check "200（quiet=1）返回" "0" "$?"
	out=$(wait_http http://x 5 1 0 标签 1)
	check "200（quiet=1）无输出" "" "$out"
	export FAKE_CURL_CODE=302
	wait_http http://x 5 1 0 标签 1 && ok "302 视为可达" || bad "302 被判不可达"
	export FAKE_CURL_CODE=404
	t0=$SECONDS
	out=$(wait_http http://x 2 1 0 标签 0)
	rc=$?
	used=$((SECONDS - t0))
	check "404 返回 1" "1" "$rc"
	has "404 报出最近一次状态码" "$out" "HTTP 404"
	has "404 报出预算秒数" "$out" "2s 内仍不可达"
	if [ "$used" -ge 2 ] && [ "$used" -le 5 ]; then ok "404 按预算退出（${used}s）"; else bad "404 用时不对（${used}s，预算 2s）"; fi
	out=$(wait_http http://x 1 1 0 标签 1)
	rc=$?
	check "404（quiet=1）返回 1" "1" "$rc"
	check "404（quiet=1）一行都不打（失败行也交给调用方）" "" "$out"
	export FAKE_CURL_CODE=200
	t0=$SECONDS
	wait_http http://x 5 1 2 标签 1
	used=$((SECONDS - t0))
	if [ "$used" -ge 2 ]; then ok "delay 生效（${used}s）"; else bad "delay 没生效（${used}s）"; fi
)

echo "⑥ cloudflared_quick_up：旧日志截断 / URL 与 PID 走全局 / 超时保留 PID"
CF_BIN="$WORK/cfbin"
mkmin "$CF_BIN" bash sleep date cat grep head
fake "$CF_BIN/cloudflared" 'sleep 300'
printf 'stale https://stale-old-tunnel.trycloudflare.com\n' >"$WORK/cf.log"
(
	export PATH="$CF_BIN"
	cloudflared_quick_up 7788 "$WORK/cf.log" 2
	rc=$?
	check "没打域名时返回 1" "1" "$rc"
	check "超时不设 URL 全局" "" "$CLOUDFLARED_QUICK_URL"
	if [ -n "$CLOUDFLARED_QUICK_PID" ] && kill -0 "$CLOUDFLARED_QUICK_PID" 2>/dev/null; then
		ok "超时仍保留 PID 供调用方清理（$CLOUDFLARED_QUICK_PID）"
		kill -KILL "$CLOUDFLARED_QUICK_PID" 2>/dev/null
	else
		bad "超时后没留下 PID 全局"
	fi
)
if grep -q 'stale-old-tunnel' "$WORK/cf.log"; then bad "旧日志没被截断（过期域名会被当结果）"; else ok "旧日志已截断"; fi
fake "$CF_BIN/cloudflared" 'sleep 1
echo "INF |  https://fresh-${FAKE_CF}.trycloudflare.com  |"
sleep 300'
(
	export PATH="$CF_BIN" FAKE_CF=tunnel
	cloudflared_quick_up 7788 "$WORK/cf2.log" 10
	check "拿到域名返回 0" "0" "$?"
	check "URL 走全局返回" "https://fresh-tunnel.trycloudflare.com" "$CLOUDFLARED_QUICK_URL"
	if [ -n "$CLOUDFLARED_QUICK_PID" ] && kill -0 "$CLOUDFLARED_QUICK_PID" 2>/dev/null; then
		ok "PID 走全局返回且进程还活着"
	else
		bad "PID 没带回来（隧道会成孤儿）"
	fi
	kill -KILL "$CLOUDFLARED_QUICK_PID" 2>/dev/null
	wait "$CLOUDFLARED_QUICK_PID" 2>/dev/null
)
NOCF_BIN="$WORK/nocf"
mkmin "$NOCF_BIN" bash sleep date cat grep head
(
	export PATH="$NOCF_BIN"
	cloudflared_quick_up 7788 "$WORK/cf3.log" 2
	check "cloudflared 缺席返回 2" "2" "$?"
)

echo "⑦ 默认窗口常量：两个脚本读同一份"
for t in "$ROOT/scripts/dev.sh" "$ROOT/scripts/mock.sh"; do
	if grep -q 'LOCALSTACK_TUNNEL_READY_SEC' "$t" &&
		grep -q 'LOCALSTACK_TUNNEL_PROBE_SEC' "$t" &&
		grep -q 'LOCALSTACK_TUNNEL_PROBE_INTERVAL' "$t" &&
		grep -q 'LOCALSTACK_TUNNEL_PROBE_DELAY' "$t"; then
		ok "$(basename "$t") 用库里的常量"
	else
		bad "$(basename "$t") 还留着自己那份窗口数字"
	fi
	if grep -nE 'TUNNEL_(READY_SEC|PROBE_SEC|PROBE_INTERVAL|PROBE_DELAY)=[0-9]' "$t" >/dev/null; then
		bad "$(basename "$t") 里还有本地复制的窗口数字"
	else
		ok "$(basename "$t") 没有本地复制的窗口数字"
	fi
done

FAILED=$(wc -l <"$FAILED_FILE" | tr -d ' ')
if [ "$FAILED" = 0 ]; then
	echo "✅ localstack.sh 自测通过（7 组）"
	exit 0
fi
echo "❌ localstack.sh 自测失败：$FAILED 项" >&2
exit 1
