#!/usr/bin/env bash
set -uo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
REAP="$ROOT/scripts/reap-node.sh"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/.anotify-reap-selftest.XXXXXX") || exit 1
export TMPDIR="$WORK"
BUSY_PID=''
FAILED=0

cleanup() {
	if [ -n "$BUSY_PID" ]; then
		kill "$BUSY_PID" 2>/dev/null || true
	fi
	rm -rf "$WORK"
}
trap cleanup EXIT

ok() { printf '  ✅ %s\n' "$1"; }
bad() { printf '  ❌ %s\n' "$1" >&2; FAILED=$((FAILED + 1)); }
same() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1（期望 [$3]，实际 [$2]）"; fi }
exists() { if [ -e "$2" ]; then ok "$1"; else bad "$1（$2 不在了）"; fi }
gone() { if [ -e "$2" ]; then bad "$1（$2 还在）"; else ok "$1"; fi }
field() { jq -r --arg p "$2" --arg f "$3" '[.items[] | select(.path == $p)][0][$f] // "absent"' "$1"; }
top() { jq -r "$2" "$1"; }

printf '▶ 节点自清理脚本（fixture 沙箱：%s）\n' "$WORK"

TMPD="$WORK/tmp"
REPO="$WORK/repo"
ORIGIN="$WORK/origin.git"
mkdir -p "$TMPD"
export GIT_AUTHOR_NAME=reap GIT_AUTHOR_EMAIL=reap@example.test
export GIT_COMMITTER_NAME=reap GIT_COMMITTER_EMAIL=reap@example.test
git init -q -b develop "$REPO"
git -C "$REPO" config user.email reap@example.test
git -C "$REPO" config user.name reap
printf 'base\n' >"$REPO/README.md"
git -C "$REPO" add README.md
git -C "$REPO" commit -qm init
git init -q --bare "$ORIGIN"
git -C "$REPO" remote add origin "$ORIGIN"
git -C "$REPO" push -q -u origin develop
git -C "$REPO" fetch -q origin

WT_MERGED=$WORK/wt-merged
WT_DIRTY=$WORK/wt-dirty
WT_UNMERGED=$WORK/wt-unmerged
WT_BUSY=$WORK/wt-busy
WT_CWD=$WORK/wt-cwd
WT_RECENT=$WORK/wt-recent
WT_STALE=$WORK/wt-stale
WT_BROKEN=$WORK/wt-broken
git -C "$REPO" worktree add -b merged "$WT_MERGED" >/dev/null
git -C "$REPO" worktree add -b dirty "$WT_DIRTY" >/dev/null
printf 'x\n' >"$WT_DIRTY/untracked.txt"
git -C "$REPO" worktree add -b feature "$WT_UNMERGED" >/dev/null
printf 'f\n' >"$WT_UNMERGED/feature.txt"
git -C "$WT_UNMERGED" add feature.txt
git -C "$WT_UNMERGED" commit -qm feature
git -C "$REPO" worktree add -b busy "$WT_BUSY" >/dev/null
git -C "$REPO" worktree add -b cwdwt "$WT_CWD" >/dev/null
git -C "$REPO" worktree add -b recent "$WT_RECENT" >/dev/null
git -C "$REPO" worktree add -b stale "$WT_STALE" >/dev/null
git -C "$REPO" worktree add -b broken "$WT_BROKEN" >/dev/null
rm -rf "$WT_STALE"
rm -rf "$WT_BROKEN/.git"
touch -t 202001010000 "$WT_MERGED" "$WT_DIRTY" "$WT_BUSY" "$WT_CWD" "$WT_BROKEN"

mkdir -p "$TMPD/go-buildOLD" "$TMPD/TestOLD" "$TMPD/anotify-nightly-OLD.develop.abc" \
	"$TMPD/go-buildFRESH" "$TMPD/other-junk" "$WORK/symlink-target"
for d in go-buildOLD TestOLD anotify-nightly-OLD.develop.abc go-buildFRESH other-junk; do
	printf 'payload\n' >"$TMPD/$d/payload.bin"
done
printf 'keep me\n' >"$WORK/symlink-target/payload.bin"
ln -s "$WORK/symlink-target" "$TMPD/go-buildSYM"
touch -t 202001010000 "$TMPD/go-buildOLD" "$TMPD/TestOLD" "$TMPD/anotify-nightly-OLD.develop.abc" \
	"$TMPD/other-junk" "$TMPD/go-buildSYM"

( cd "$WT_BUSY" && exec sleep 120 ) &
BUSY_PID=$!
for _ in $(seq 1 300); do
	if [ "$(readlink "/proc/$BUSY_PID/cwd" 2>/dev/null)" = "$WT_BUSY" ]; then break; fi
	sleep 0.01
done
same "夹具：有一个进程的 cwd 落在 $WT_BUSY" "$(readlink "/proc/$BUSY_PID/cwd" 2>/dev/null)" "$WT_BUSY"

DRY=$WORK/report-dry.json
APPLY=$WORK/report-apply.json
FAILCLOSED=$WORK/report-failclosed.json
INCWD=$WORK/report-incwd.json

printf '\n① dry-run：不加 --apply 时只报告，磁盘一动不动\n'
out=$(sh "$REAP" --tmp "$TMPD" --repo "$REPO" --report "$DRY" 2>&1)
rc=$?
same "退出码 0" "$rc" 0
case $out in
*"reap: applied=0"*) ok "摘要行形状 reap: applied=... freed=...MB skipped=..." ;;
*) bad "摘要行不对：$out" ;;
esac
jq -e . "$DRY" >/dev/null && ok "report 是合法 JSON" || bad "report 不是合法 JSON"
same "mode" "$(top "$DRY" '.mode')" dry-run
same "applied" "$(top "$DRY" '.applied')" 0
same "counts.scanned = items 长度" "$(top "$DRY" '.counts.scanned')" "$(top "$DRY" '.items | length')"

same "(a) 已合并且干净的 worktree → delete" "$(field "$DRY" "$WT_MERGED" action)" delete
same "(b) dirty → keep/dirty" "$(field "$DRY" "$WT_DIRTY" action)/$(field "$DRY" "$WT_DIRTY" skipped_reason)" keep/dirty
same "(c) 未合并 → keep/unmerged" "$(field "$DRY" "$WT_UNMERGED" action)/$(field "$DRY" "$WT_UNMERGED" skipped_reason)" keep/unmerged
same "(d) 有进程 cwd 在里面 → keep/in_use" "$(field "$DRY" "$WT_BUSY" action)/$(field "$DRY" "$WT_BUSY" skipped_reason)" keep/in_use
same "(e) 过期 go-build* → delete" "$(field "$DRY" "$TMPD/go-buildOLD" action)" delete
same "(e) 过期 Test* → delete" "$(field "$DRY" "$TMPD/TestOLD" action)" delete
same "(e) 过期 anotify-* → delete" "$(field "$DRY" "$TMPD/anotify-nightly-OLD.develop.abc" action)" delete
same "(f) 未过期的临时目录 → keep/recent" "$(field "$DRY" "$TMPD/go-buildFRESH" action)/$(field "$DRY" "$TMPD/go-buildFRESH" skipped_reason)" keep/recent
same "尚未过保留期的 clean 合并工作树 → keep/recent" "$(field "$DRY" "$WT_RECENT" action)/$(field "$DRY" "$WT_RECENT" skipped_reason)" keep/recent
same "主检出 → keep/primary" "$(field "$DRY" "$REPO" action)/$(field "$DRY" "$REPO" skipped_reason)" keep/primary
same "目录已丢的 worktree → keep/missing" "$(field "$DRY" "$WT_STALE" action)/$(field "$DRY" "$WT_STALE" skipped_reason)" keep/missing
same ".git 丢了的工作树（git 认不出它）→ keep/broken" "$(field "$DRY" "$WT_BROKEN" action)/$(field "$DRY" "$WT_BROKEN" skipped_reason)" keep/broken
same "符号链接本身 → keep/symlink" "$(field "$DRY" "$TMPD/go-buildSYM" action)/$(field "$DRY" "$TMPD/go-buildSYM" skipped_reason)" keep/symlink
same "白名单外的旧目录不进报告" "$(field "$DRY" "$TMPD/other-junk" action)" absent
exists "dry-run 后 wt-merged 仍在" "$WT_MERGED"
exists "dry-run 后过期 go-build 仍在" "$TMPD/go-buildOLD"
case $(git -C "$REPO" worktree list) in
*"$WT_MERGED"*) ok "dry-run 后 git worktree list 未变" ;;
*) bad "dry-run 后 wt-merged 从 worktree list 消失了" ;;
esac

printf '\n② 从工作树内部跑：自己的 cwd 链不删\n'
out=$(cd "$WT_CWD" && sh "$REAP" --tmp "$TMPD" --repo "$REPO" --report "$INCWD" 2>&1)
rc=$?
same "退出码 0" "$rc" 0
same "自己的 cwd → keep" "$(field "$INCWD" "$WT_CWD" action)" keep
case $(field "$INCWD" "$WT_CWD" skipped_reason) in
protected | in_use) ok "原因是 cwd 保护（$(field "$INCWD" "$WT_CWD" skipped_reason)）" ;;
*) bad "cwd 保护的原因不对：$(field "$INCWD" "$WT_CWD" skipped_reason)" ;;
esac
exists "从内部跑也没删掉自己" "$WT_CWD"

printf '\n③ 判不出「已合并」时 fail-closed\n'
out=$(sh "$REAP" --tmp "$TMPD" --repo "$REPO" --base origin/does-not-exist --report "$FAILCLOSED" 2>&1)
rc=$?
same "退出码 0" "$rc" 0
same "基准不存在 → 一律当未合并" "$(field "$FAILCLOSED" "$WT_MERGED" action)/$(field "$FAILCLOSED" "$WT_MERGED" skipped_reason)" keep/unmerged
exists "fail-closed 下 wt-merged 仍在" "$WT_MERGED"

printf '\n④ --apply：只删该删的，report 里每项与磁盘一致\n'
freed_before=$(top "$DRY" '.freedBytes')
del_bytes=$(top "$DRY" '.counts.bytesDeletable')
del_count=$(top "$DRY" '.counts.delete')
out=$(sh "$REAP" --tmp "$TMPD" --repo "$REPO" --apply --report "$APPLY" 2>&1)
rc=$?
same "退出码 0" "$rc" 0
case $out in
*"reap: applied=$del_count "*) ok "摘要行 applied 等于 dry-run 预测的 delete 数（$del_count）" ;;
*) bad "摘要行 applied 与预测不符：$out" ;;
esac
same "(g) 两种模式的 items 完全一致" "$(jq -S -c '.items' "$DRY")" "$(jq -S -c '.items' "$APPLY")"
same "dry-run 的 freedBytes 恒为 0" "$freed_before" 0
same "apply 的 freedBytes 等于预测的可回收字节" "$(top "$APPLY" '.freedBytes')" "$del_bytes"
same "apply 的 applied 等于预测的 delete 数" "$(top "$APPLY" '.applied')" "$del_count"
same "errors 为空" "$(top "$APPLY" '(.errors | length)')" 0

gone "已合并且干净的 wt-merged 被删" "$WT_MERGED"
gone "过期 go-build* 被删" "$TMPD/go-buildOLD"
gone "过期 Test* 被删" "$TMPD/TestOLD"
gone "过期 anotify-* 被删" "$TMPD/anotify-nightly-OLD.develop.abc"
exists "dirty 的工作树留着" "$WT_DIRTY"
exists "未合并的工作树留着" "$WT_UNMERGED"
exists "有进程 cwd 的工作树留着" "$WT_BUSY"
exists "未过期的临时目录留着" "$TMPD/go-buildFRESH"
exists "白名单外的旧目录不碰" "$TMPD/other-junk"
exists "symlink 目标不碰" "$WORK/symlink-target/payload.bin"
exists "符号链接本身留着" "$TMPD/go-buildSYM"
exists "主检出还在" "$REPO/README.md"
exists "broken 工作树的目录不碰（可能装着唯一的未提交副本）" "$WT_BROKEN"

case $(git -C "$REPO" worktree list) in
*"$WT_MERGED"*) bad "wt-merged 还在 git worktree list 里" ;;
*) ok "wt-merged 已从 git worktree list 退出（.git/worktrees 一致）" ;;
esac
same "收尾 prune 清掉 2 条记录（目录已丢 + .git 已丢）" "$(top "$APPLY" '.pruned')" 2
same "apply 后没有 prunable 残留" "$(git -C "$REPO" worktree list --porcelain | grep -c prunable || true)" 0
same "dirty 工作树的内容没被动过" "$(cat "$WT_DIRTY/untracked.txt")" x

mismatch=0
while IFS=$'\t' read -r act p b; do
	if [ -e "$p" ] && [ "$p" != "$REPO" ]; then
		disk=$(( $(du -sk "$p" | awk 'NR == 1 { print $1 }') * 1024 ))
		if [ "$disk" != "$b" ]; then
			bad "report 的 bytes 与磁盘不一致：$p report=$b disk=$disk"
			mismatch=$((mismatch + 1))
		fi
	fi
done < <(jq -r '.items[] | [.action, .path, (.bytes | tostring)] | @tsv' "$APPLY")
same "report 里每个仍在磁盘上的项 bytes 与 du 一致（主检出除外：它的 .git 会随 prune 变）" "$mismatch" 0

printf '\n⑤ 参数面\n'
sh "$REAP" --help >/dev/null 2>&1
same "--help 退出码 0" "$?" 0
sh "$REAP" --nope >/dev/null 2>&1
same "未知参数退出码 2" "$?" 2
sh "$REAP" --keep-days abc --tmp "$TMPD" >/dev/null 2>&1
same "非整数保留天数退出码 2" "$?" 2

printf '\n'
if [ "$FAILED" -gt 0 ]; then
	printf '✗ reap-node 自测：%d 处失败\n' "$FAILED" >&2
	exit 1
fi
printf '✅ reap-node 自测通过\n'
