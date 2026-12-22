#!/bin/sh
set -eu

VERSION_PKG=github.com/zzjcool/anotify/internal/version

usage() {
	cat <<'USAGE'
用法:
  scripts/build-version.sh --field <version|git-sha|built-at|label>
  scripts/build-version.sh --ldflags <server|anode|anotifyctl>
  scripts/build-version.sh --github-output

版本元数据的唯一实现（#960）。Makefile / Dockerfile / Dockerfile.anode /
.github/workflows/{docker,release}.yml / scripts/e2e/run_all.sh 都调这里，
`-X` 只允许出现在本文件（scripts/check-release-injection.mjs 守）。

输入（都缺省时按 git 推导）: VERSION / GIT_SHA / BUILT_AT /
GITHUB_REF_TYPE + GITHUB_REF_NAME（tag 构建）。
输出值一律不许带空白：linker 按空格拆 -ldflags。
USAGE
}

die() {
	echo "build-version: $*" >&2
	exit 2
}

no_space() {
	case "$1" in
	*[[:space:]]*) die "$2 含空白（linker 按空格拆 -ldflags）: '$1'" ;;
	esac
}

detect_version() {
	if [ -n "${VERSION:-}" ]; then
		printf '%s' "$VERSION"
		return 0
	fi
	if [ "${GITHUB_REF_TYPE:-}" = "tag" ] && [ -n "${GITHUB_REF_NAME:-}" ]; then
		printf '%s' "$GITHUB_REF_NAME"
		return 0
	fi
	if command -v git >/dev/null 2>&1; then
		v=$(git describe --tags --always --dirty 2>/dev/null || true)
		if [ -n "$v" ]; then
			printf '%s' "$v"
			return 0
		fi
	fi
	printf 'dev'
}

detect_sha() {
	if [ -n "${GIT_SHA:-}" ]; then
		printf '%s' "$GIT_SHA"
		return 0
	fi
	if command -v git >/dev/null 2>&1; then
		s=$(git rev-parse --short HEAD 2>/dev/null || true)
		[ -z "$s" ] || printf '%s' "$s"
	fi
	return 0
}

detect_built_at() {
	if [ -n "${BUILT_AT:-}" ]; then
		printf '%s' "$BUILT_AT"
		return 0
	fi
	date -u +%Y-%m-%dT%H:%M:%SZ
}

version_label() {
	v=$(detect_version)
	s=$(detect_sha)
	if [ -n "$s" ]; then
		printf '%s+%s' "$v" "$s"
	else
		printf '%s' "$v"
	fi
}

server_ldflags() {
	v=$(detect_version)
	s=$(detect_sha)
	t=$(detect_built_at)
	no_space "$v" version
	no_space "$s" git-sha
	no_space "$t" built-at
	printf '%s' "-X $VERSION_PKG.Version=$v -X $VERSION_PKG.Commit=$s -X $VERSION_PKG.BuiltAt=$t"
}

anode_ldflags() {
	s=$(detect_sha)
	label=$(version_label)
	no_space "$label" label
	no_space "$s" git-sha
	printf '%s' "-X main.version=$label -X main.commit=${s:-unknown}"
}

anotifyctl_ldflags() {
	s=$(detect_sha)
	label=$(version_label)
	no_space "$label" label
	no_space "$s" git-sha
	printf '%s' "-X main.version=$label -X main.commit=${s:-unknown}"
}

field() {
	case "$1" in
	version) detect_version ;;
	git-sha) detect_sha ;;
	built-at) detect_built_at ;;
	label) version_label ;;
	*) die "未知字段 '$1'（version|git-sha|built-at|label）" ;;
	esac
}

case "${1:-}" in
--field)
	[ $# -eq 2 ] || die "--field 需要且只需要一个参数"
	value=$(field "$2")
	no_space "$value" "$2"
	printf '%s\n' "$value"
	;;
--ldflags)
	[ $# -eq 2 ] || die "--ldflags 需要且只需要一个参数"
	case "$2" in
	server) server_ldflags ;;
	anode) anode_ldflags ;;
	anotifyctl) anotifyctl_ldflags ;;
	*) die "未知目标 '$2'（server|anode|anotifyctl）" ;;
	esac
	echo
	;;
--github-output)
	[ $# -eq 1 ] || die "--github-output 不接受参数"
	for pair in "version=$(detect_version)" "git_sha=$(detect_sha)" "built_at=$(detect_built_at)"; do
		no_space "${pair#*=}" "${pair%%=*}"
		printf '%s\n' "$pair"
	done
	;;
-h | --help)
	usage
	;;
*)
	usage >&2
	exit 2
	;;
esac
