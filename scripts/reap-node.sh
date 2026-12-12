#!/bin/sh
set -eu

PROG=reap-node
US=$(printf '\037')
apply=0
tmp_root=${TMPDIR:-/tmp}
repo=${REPO_DIR:-}
keep_tmp=${REAP_KEEP_DAYS_TMP:-3}
keep_wt=${REAP_KEEP_DAYS_WORKTREE:-7}
base_arg=${REAP_BASE:-}
report=${REAP_REPORT:-}
applied=0
freed=0
pruned=0

usage() {
	cat <<'EOF'
reap-node.sh —— 回收本机过时、可回收的工作树与临时文件（默认只报告，不动磁盘）

用法: reap-node.sh [选项]
  --apply                    真的删除；不给就是 dry-run
  --tmp <dir>                临时目录（默认 $TMPDIR 或 /tmp）
  --repo <dir>               仓库主检出（默认 $REPO_DIR；都没有就跳过工作树那一半）
  --keep-days <n>            临时文件保留天数（默认 $REAP_KEEP_DAYS_TMP 或 3）
  --keep-days-worktree <n>   工作树保留天数（默认 $REAP_KEEP_DAYS_WORKTREE 或 7）
  --base <ref[,ref]>         「已合并」的基准（默认 origin/HEAD、origin/develop、origin/main）
  --report <file>            报告写到哪（默认 $ANOTIFY_ARTIFACT_DIR/reap-report.json 或 ./reap-report.json）
  -h, --help                 显示本帮助

回收面（白名单，其余一律不碰）
  1) 临时目录顶层的 anotify-*、go-build*、Test*，且 mtime 超过 --keep-days
  2) 仓库里同时满足三条的工作树：工作区干净、HEAD 已并入某个 --base、目录 mtime 超过
     --keep-days-worktree。删除走 git worktree remove，收尾再 git worktree prune

永不删除：主检出、/、$HOME、当前 cwd 与任何有进程 cwd 或打开文件落在里面的目录、
符号链接本身、不属于自己的路径、dirty 或未合并的工作树。
EOF
}

die() {
	printf '%s: %s\n' "$PROG" "$1" >&2
	exit 2
}

while [ $# -gt 0 ]; do
	case $1 in
	--apply)
		apply=1
		shift
		;;
	--tmp | --repo | --keep-days | --keep-days-worktree | --base | --report)
		[ $# -ge 2 ] || die "$1 需要一个参数"
		case $1 in
		--tmp) tmp_root=$2 ;;
		--repo) repo=$2 ;;
		--keep-days) keep_tmp=$2 ;;
		--keep-days-worktree) keep_wt=$2 ;;
		--base) base_arg=$2 ;;
		--report) report=$2 ;;
		esac
		shift 2
		;;
	--help | -h)
		usage
		exit 0
		;;
	*)
		die "未知参数 $1（--help 看用法）"
		;;
	esac
done

case $keep_tmp in
'' | *[!0-9]*) die "--keep-days 必须是整数：$keep_tmp" ;;
esac
case $keep_wt in
'' | *[!0-9]*) die "--keep-days-worktree 必须是整数：$keep_wt" ;;
esac
command -v jq >/dev/null 2>&1 || die "需要 jq"
[ -d "$tmp_root" ] || die "临时目录不存在：$tmp_root"
tmp_root=$(cd "$tmp_root" && pwd -P)

if [ -z "$repo" ]; then
	repo=$(git rev-parse --show-toplevel 2>/dev/null || true)
fi
if [ -n "$repo" ]; then
	[ -d "$repo" ] || die "仓库目录不存在：$repo"
	repo=$(cd "$repo" && pwd -P)
fi

if [ -z "$report" ]; then
	report=${ANOTIFY_ARTIFACT_DIR:-.}/reap-report.json
fi
mkdir -p "$(dirname "$report")"

mode=dry-run
if [ "$apply" = 1 ]; then
	mode=apply
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/.reap-node.XXXXXX")
trap 'rm -rf "$work"' EXIT
items=$work/items.ndjson
errors=$work/errors.ndjson
links=$work/in-use.txt
: >"$items"
: >"$errors"

add_item() {
	jq -nc --arg p "$1" --arg k "$2" --argjson b "$3" --arg a "$4" --arg r "$5" \
		'{path: $p, kind: $k, bytes: $b, action: $a, skipped_reason: (if $r == "" then null else $r end)}' >>"$items"
}

add_error() {
	jq -nc --arg p "$1" --arg e "$2" '{path: $p, error: $e}' >>"$errors"
}

bytes_of() {
	_du=$(du -sk "$1" 2>/dev/null | awk 'NR == 1 { print $1 }') || _du=0
	[ -n "${_du:-}" ] || _du=0
	printf '%s' $(($_du * 1024))
}

is_old() {
	[ -n "$(find "$1" -maxdepth 0 -mtime "+$2" -print 2>/dev/null)" ]
}

fuser_busy() {
	command -v fuser >/dev/null 2>&1 || return 1
	fuser -s "$1" >/dev/null 2>&1
}

scan_in_use() {
	_out=$1
	: >"$_out"
	[ -d /proc ] || return 0
	for _p in /proc/[0-9]*; do
		[ -d "$_p" ] || continue
		for _l in "$_p/cwd" "$_p/exe"; do
			_t=$(readlink "$_l" 2>/dev/null) || continue
			case $_t in
			/*) printf '%s\n' "$_t" >>"$_out" ;;
			esac
		done
		[ -d "$_p/fd" ] || continue
		for _f in "$_p"/fd/*; do
			_t=$(readlink "$_f" 2>/dev/null) || continue
			case $_t in
			/*) printf '%s\n' "$_t" >>"$_out" ;;
			esac
		done
	done
	rv=$(readlink /proc/self/cwd 2>/dev/null) || rv=/nonexistent
	case $rv in
	/*) printf '%s\n' "$rv" >>"$_out" ;;
	esac
}

open_inside() {
	while IFS= read -r _l; do
		case $_l in
		"$1" | "$1"/*) return 0 ;;
		esac
	done <"$links"
	return 1
}

protected() {
	case $1 in
	/ | "${HOME:-/nonexistent}") return 0 ;;
	esac
	if [ "$1" = "$PWD" ]; then
		return 0
	fi
	return 1
}

wt_reason() {
	if [ "$1" = 1 ] || [ "$2" = "$repo" ]; then
		printf 'primary'
		return 0
	fi
	if [ ! -e "$2" ]; then
		printf 'missing'
		return 0
	fi
	if [ "$3" = 1 ]; then
		printf 'locked'
		return 0
	fi
	if [ -L "$2" ]; then
		printf 'symlink'
		return 0
	fi
	if [ ! -e "$2/.git" ]; then
		printf 'broken'
		return 0
	fi
	if protected "$2"; then
		printf 'protected'
		return 0
	fi
	if [ ! -O "$2" ]; then
		printf 'not_owned'
		return 0
	fi
	if open_inside "$2" || fuser_busy "$2"; then
		printf 'in_use'
		return 0
	fi
	if ! _st=$(git -C "$2" status --porcelain 2>/dev/null); then
		printf 'git_error'
		return 0
	fi
	if [ -n "$_st" ]; then
		printf 'dirty'
		return 0
	fi
	if ! merged_into "$4"; then
		printf 'unmerged'
		return 0
	fi
	if ! is_old "$2" "$keep_wt"; then
		printf 'recent'
		return 0
	fi
	printf ''
}

merged_into() {
	for _b in $bases; do
		if git -C "$repo" merge-base --is-ancestor "$1" "$_b" >/dev/null 2>&1; then
			return 0
		fi
	done
	return 1
}

if [ -n "$base_arg" ]; then
	base_candidates=$(printf '%s' "$base_arg" | tr ',' ' ')
else
	base_candidates='origin/HEAD origin/develop origin/main'
fi
bases=''
if [ -n "$repo" ]; then
	for _b in $base_candidates; do
		if git -C "$repo" rev-parse --verify --quiet "$_b" >/dev/null 2>&1; then
			bases="$bases $_b"
		fi
	done
fi

scan_in_use "$links"

tmp_all=$work/tmp-candidates.txt
find "$tmp_root" -mindepth 1 -maxdepth 1 \
	\( -name 'anotify-*' -o -name 'go-build*' -o -name 'Test*' \) -print 2>/dev/null |
	LC_ALL=C sort >"$tmp_all" || true

while IFS= read -r p <&3; do
	[ -n "$p" ] || continue
	reason=''
	if [ -L "$p" ]; then
		reason=symlink
	elif protected "$p"; then
		reason=protected
	elif [ ! -O "$p" ]; then
		reason=not_owned
	elif open_inside "$p" || fuser_busy "$p"; then
		reason=in_use
	elif ! is_old "$p" "$keep_tmp"; then
		reason=recent
	fi
	bytes=$(bytes_of "$p")
	if [ -n "$reason" ]; then
		add_item "$p" tmp "$bytes" keep "$reason"
		continue
	fi
	add_item "$p" tmp "$bytes" delete ''
	if [ "$apply" = 1 ]; then
		if rm -rf -- "$p" 2>/dev/null; then
			applied=$((applied + 1))
			freed=$((freed + bytes))
		else
			add_error "$p" 'rm 失败'
		fi
	fi
done 3<"$tmp_all"

if [ -n "$repo" ]; then
	wt_tsv=$work/worktrees.tsv
	: >"$wt_tsv"
	if wt_raw=$(git -C "$repo" worktree list --porcelain 2>"$work/git-err.txt"); then
		printf '%s\n' "$wt_raw" | awk '
			function emit() {
				if (p != "") printf "%s\037%s\037%s\037%s\037%s\n", p, h, b, l, pr
				p = ""
			}
			/^worktree / { emit(); p = substr($0, 10); h = ""; b = ""; l = ""; pr = ""; next }
			/^HEAD / { h = substr($0, 6); next }
			/^branch / { b = substr($0, 8); next }
			/^detached/ { b = ""; next }
			/^locked/ { l = "1"; next }
			/^prunable/ { pr = "1"; next }
			END { emit() }
		' >"$wt_tsv"
	else
		add_error "$repo" "读不到 worktree 列表：$(head -c 300 "$work/git-err.txt" | tr '\n' ' ')"
	fi
	idx=0
	while IFS=$US read -r wpath whead wbranch wlocked wprunable <&3; do
		idx=$((idx + 1))
		[ -n "${wpath:-}" ] || continue
		reason=$(wt_reason "$idx" "$wpath" "$wlocked" "$whead")
		bytes=$(bytes_of "$wpath")
		if [ -n "$reason" ]; then
			add_item "$wpath" worktree "$bytes" keep "$reason"
			continue
		fi
		add_item "$wpath" worktree "$bytes" delete ''
		if [ "$apply" = 1 ]; then
			if git -C "$repo" worktree remove "$wpath" >"$work/rm-err.txt" 2>&1; then
				applied=$((applied + 1))
				freed=$((freed + bytes))
			else
				add_error "$wpath" "$(head -c 300 "$work/rm-err.txt" | tr '\n' ' ')"
			fi
		fi
	done 3<"$wt_tsv"
	if [ "$apply" = 1 ]; then
		prune_out=$(git -C "$repo" worktree prune -v 2>&1) || prune_out=''
		pruned=$(printf '%s\n' "$prune_out" | awk '/^Removing worktree/ { n++ } END { printf "%d", n + 0 }')
	fi
fi

jq -s \
	--arg mode "$mode" \
	--arg tmpdir "$tmp_root" \
	--arg repo "$repo" \
	--argjson keepTmp "$keep_tmp" \
	--argjson keepWt "$keep_wt" \
	--arg bases "$bases" \
	--argjson applied "$applied" \
	--argjson freed "$freed" \
	--argjson pruned "$pruned" \
	--slurpfile errors "$errors" \
	'{
		schemaVersion: 1,
		mode: $mode,
		tmpdir: $tmpdir,
		repo: (if $repo == "" then null else $repo end),
		keepDays: {tmp: $keepTmp, worktree: $keepWt},
		baseRefs: ($bases | split(" ") | map(select(. != ""))),
		items: .,
		counts: {
			scanned: length,
			delete: ([.[] | select(.action == "delete")] | length),
			keep: ([.[] | select(.action == "keep")] | length),
			bytesDeletable: (([.[] | select(.action == "delete") | .bytes] | add) // 0)
		},
		applied: $applied,
		freedBytes: $freed,
		pruned: $pruned,
		errors: $errors
	}' "$items" >"$report"

jq -r --arg report "$report" \
	'"reap: applied=\(.applied) freed=\(.freedBytes / 1048576 | floor)MB skipped=\(.counts.keep) dry_run=\(if .mode == "apply" then 0 else 1 end) would_free=\(.counts.bytesDeletable / 1048576 | floor)MB report=\($report)"' \
	"$report"

if [ -s "$errors" ]; then
	cat "$errors" >&2
	exit 1
fi
