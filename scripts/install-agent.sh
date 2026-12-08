#!/bin/sh
# Anotify Agent 原生安装脚本（v3）—— 已退役（#970）
#
# 为什么退役：它第一步就下载 anotify-agent-${os}-${arch}，而 v4 的发布流程只产出
# anode_${os}_${arch}（.github/workflows/release.yml:55），照本文跑第一条就 404；
# cmd/agent 也已随 v3 节点产品删除。v4 的安装入口是 scripts/install-anode.sh
# （`curl … | sh` 的那份静态副本由 check_anode_skill.py 逐字比对），CLI 说明见 docs/anode-cli.md。
#
# v3 的原始实现见本文件的 git 历史版本。
echo "scripts/install-agent.sh 已随 v3 的 anotify-agent 退役；v4 请用 scripts/install-anode.sh（或 anode install）。" >&2
exit 2
