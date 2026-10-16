#!/bin/bash
# shellcheck shell=bash
# push-to-robot.sh —— 从**开发机**把当前版本直接推到机器人（走局域网，不经过 GitHub）
#
# 为什么需要：机器人到 github.com 的链路不稳（实测出现
#   `RPC 失败。curl 16 Error in the HTTP2 framing layer`
#   以及 `Failed to connect to github.com port 443 after 132496 ms`）。
# 拉一次 18MB 二进制要两三分钟，还常常失败。
# 走局域网传 git bundle 只要一两秒，且不受外网影响。
#
# 用法（在开发机上，仓库根目录）：
#   finance-router/scripts/push-to-robot.sh              # 把已提交的内容推过去 + 部署
#   finance-router/scripts/push-to-robot.sh --no-commit  # 同上（现版本脚本不自己提交）
#   ROBOT=wdr@192.168.1.3 finance-router/scripts/push-to-robot.sh
set -euo pipefail

# 机器人地址**会变**：2026-10-08 实测它的局域网 IP 从 192.168.1.3 变成了
# 172.22.66.19（旧 IP 连接超时），2026-10-16 又变回 192.168.1.3。
# 所以按 Tailscale MagicDNS（wdr）→ 新旧局域网 IP 的顺序探活。
# 要指定就直接传 ROBOT=用户@主机；密码登录请带 SSHPASS（见下）。
#
# ★ 2026-10-13 改动：原来用 `cat < /dev/null > /dev/tcp/host/22` 探活，但它在本机
#   沙箱里不可用（探活失败 → 退回 192.168.1.3 → 推送超时 2 分钟白等）。改成用真
#   ssh + BatchMode 探活，并把 172.22.66.19 加进候选。
#
# ★ 2026-10-16 改动：机器人**只能用密码登录**（没有可用的密钥），所以 BatchMode=yes
#   的探活**必然全失败**，最后总是硬退回列表末尾那个 IP —— 地址一变就推错机器。
#   现在：设了 SSHPASS 就用 sshpass 探活（能真正验通），并按"最近确认可用"的顺序排：
#   wdr(MagicDNS) → 192.168.1.3（2026-10-16 在用）→ 172.22.66.19（2026-10-08 用过，现已超时）。
default_robot() {
    local h probe=(ssh)
    if [ -n "${SSHPASS:-}" ] && command -v sshpass >/dev/null 2>&1; then
        probe=(sshpass -e ssh)
    fi
    for h in wdr 192.168.1.3 172.22.66.19; do
        if "${probe[@]}" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
            -o BatchMode=yes -o ConnectTimeout=5 "wdr@$h" true 2>/dev/null; then
            echo "wdr@$h"
            return
        fi
    done
    echo "wdr@192.168.1.3"
}
ROBOT="${ROBOT:-$(default_robot)}"
REPO_DIR="${ROBOT_REPO:-/home/wdr/finance}"
BRANCH="${BRANCH:-main}"

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$REPO"

SSH_OPTS=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o ConnectTimeout=10)

# 有 SSHPASS 环境变量且装了 sshpass，就走密码认证（否则用密钥/agent）。
# 注意：scp/ssh 本身不读 SSHPASS，必须由 sshpass 包一层。
if [ -n "${SSHPASS:-}" ] && command -v sshpass >/dev/null 2>&1; then
    SSH=(sshpass -e ssh)
    SCP=(sshpass -e scp)
else
    SSH=(ssh)
    SCP=(scp)
fi

echo "→ 目标: $ROBOT:$REPO_DIR  (分支 $BRANCH)"

# ── 1. 工作区必须干净：bundle 只能反映已提交的内容 ──────────
if [ -n "$(git status --porcelain)" ]; then
    echo "✗ 工作区有未提交改动，先提交（或用 --no-commit 只推已有提交）：" >&2
    git status --short >&2
    exit 1
fi

REV="$(git rev-parse --short HEAD)"
echo "→ 将推送提交 $REV"

# ── 2. 打 bundle 并传过去 ──────────────────────────────────
TMP_BUNDLE="$(mktemp -u /tmp/finance-XXXXXX.bundle)"
git bundle create "$TMP_BUNDLE" "$BRANCH" >/dev/null
echo "→ bundle $(du -h "$TMP_BUNDLE" | cut -f1)"
trap 'rm -f "$TMP_BUNDLE"' EXIT

"${SCP[@]}" "${SSH_OPTS[@]}" "$TMP_BUNDLE" "$ROBOT:/tmp/finance-push.bundle"
echo "→ 已传输"

# ── 3. 目标机取新历史并重置 ────────────────────────────────
# 用 fetch+reset 而不是 pull：历史可能被重写过，ff-only 会失败。
"${SSH[@]}" "${SSH_OPTS[@]}" "$ROBOT" bash -s <<REMOTE
set -e
cd "$REPO_DIR"
git fetch --force /tmp/finance-push.bundle "refs/heads/$BRANCH:refs/remotes/origin/$BRANCH" 2>&1 | tail -2
git reset --hard "refs/remotes/origin/$BRANCH"
git config core.hooksPath .githooks
rm -f /tmp/finance-push.bundle
echo "→ 目标机 HEAD: \$(git rev-parse --short HEAD)"
REMOTE

# ── 4. 重启并健康检查 ──────────────────────────────────────
echo "→ 重启服务"
"${SSH[@]}" "${SSH_OPTS[@]}" "$ROBOT" "$REPO_DIR/finance-router/scripts/serve-ctl.sh restart"
sleep 3
"${SSH[@]}" "${SSH_OPTS[@]}" "$ROBOT" "$REPO_DIR/finance-router/scripts/serve-ctl.sh status"

echo
echo "✓ 推送完成: $REV"
