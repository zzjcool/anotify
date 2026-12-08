LOCALSTACK_TUNNEL_READY_SEC=30
LOCALSTACK_TUNNEL_PROBE_SEC=120
LOCALSTACK_TUNNEL_PROBE_INTERVAL=6
LOCALSTACK_TUNNEL_PROBE_DELAY=15

port_busy() {
	local port=$1
	if command -v ss >/dev/null 2>&1; then
		ss -tln 2>/dev/null | awk -v suffix=":${port}" '$4 ~ (suffix "$") { found = 1 } END { exit found ? 0 : 1 }'
		return
	fi
	if command -v lsof >/dev/null 2>&1; then
		lsof -nP -iTCP:"${port}" -sTCP:LISTEN >/dev/null 2>&1
		return
	fi
	return 1
}

port_pids() {
	local port=$1
	if command -v ss >/dev/null 2>&1; then
		ss -tlnp 2>/dev/null | awk -v suffix=":${port}" '$4 ~ (suffix "$")' \
			| grep -oE 'pid=[0-9]+' | cut -d= -f2 | sort -u
		return 0
	fi
	if command -v lsof >/dev/null 2>&1; then
		lsof -nP -iTCP:"${port}" -sTCP:LISTEN -t 2>/dev/null | sort -u
		return 0
	fi
	return 1
}

kill_tree() {
	local pid=${1:-} grace=${2:-1} waited=0
	[ -n "$pid" ] || return 0
	kill -TERM -- "-$pid" 2>/dev/null || kill "$pid" 2>/dev/null
	while [ "$waited" -lt "$grace" ] && kill -0 "$pid" 2>/dev/null; do
		sleep 1
		waited=$((waited + 1))
	done
	kill -KILL -- "-$pid" 2>/dev/null
	pkill -P "$pid" 2>/dev/null
	kill -KILL "$pid" 2>/dev/null
	return 0
}

kill_port() {
	local port=$1 expect=${2:-} pid cmd targets=""
	for pid in $(port_pids "$port"); do
		if [ -n "$expect" ]; then
			cmd=$(ps -o cmd= -p "$pid" 2>/dev/null)
			case "$cmd" in
			*"$expect"*) ;;
			*) continue ;;
			esac
		fi
		targets="$targets $pid"
		kill -TERM "$pid" 2>/dev/null
	done
	sleep 0.3
	for pid in $targets; do
		kill -KILL "$pid" 2>/dev/null
	done
	return 0
}

wait_http() {
	local url=$1 budget=$2 interval=${3:-2} delay=${4:-0}
	local label=${5:-$url} quiet=${6:-0}
	local per=$((interval * 2)) code left attempt=0 deadline
	[ "$per" -lt 3 ] && per=3
	[ "$per" -gt 10 ] && per=10
	[ "$delay" -gt 0 ] && sleep "$delay"
	deadline=$(($(date +%s) + budget))
	while :; do
		code=$(curl -s -o /dev/null -w '%{http_code}' --max-time "$per" "$url" 2>/dev/null)
		case "$code" in
			2?? | 3??)
				[ "$quiet" = "1" ] || echo "  ✅ ${label}可达（${url}）"
				return 0
				;;
		esac
		left=$((deadline - $(date +%s)))
		if [ "$left" -le 0 ]; then
			[ "$quiet" = "1" ] || echo "  ⚠️  ${label} ${budget}s 内仍不可达（最近一次：HTTP ${code:-无响应}）"
			return 1
		fi
		attempt=$((attempt + 1))
		if [ "$quiet" != "1" ] && [ $((attempt % 5)) -eq 0 ]; then
			echo "  等待 ${label}…（剩余 ${left}s，最近一次：HTTP ${code:-无响应}）"
		fi
		sleep "$interval"
	done
}

cloudflared_quick_up() {
	local port=$1 log=$2 timeout=${3:-30} url i
	CLOUDFLARED_QUICK_PID=""
	CLOUDFLARED_QUICK_URL=""
	command -v cloudflared >/dev/null 2>&1 || return 2
	: >"$log"
	cloudflared tunnel --url "http://localhost:${port}" --no-autoupdate >"$log" 2>&1 &
	CLOUDFLARED_QUICK_PID=$!
	for ((i = 0; i < timeout; i++)); do
		url=$(grep -oE 'https://[a-z0-9-]+\.trycloudflare\.com' "$log" 2>/dev/null | head -1)
		if [ -n "$url" ]; then
			CLOUDFLARED_QUICK_URL="$url"
			return 0
		fi
		sleep 1
	done
	return 1
}
