#!/usr/bin/env bash
# 生产部署脚本（Go 二进制 + systemd + Nginx，无 Docker）
#
# 为什么需要脚本：无容器时「多环境一致性」全靠脚本/CI 保证。
# 手工 scp + 手工 systemctl restart 会产生不可复现的部署。
#
# 用法：
#   ./ops/scripts/deploy.sh <env> <host>
#   ./ops/scripts/deploy.sh prod deploy@api.example.com
#
# 前置（本地）：make build-prod 已执行且通过 build-verify-static
# 前置（服务器）：/app/{bin,etc} 已就绪，四个 caiwu-*.service 已 enable

set -euo pipefail

ENV="${1:-}"
HOST="${2:-}"

if [ -z "$ENV" ] || [ -z "$HOST" ]; then
    echo "用法: $0 <local|staging|prod> <user@host>" >&2
    exit 2
fi

case "$ENV" in
    local|staging|prod) ;;
    *) echo "ERROR: env 必须是 local/staging/prod" >&2; exit 2 ;;
esac

# 生产部署需要二次确认（防手滑）
if [ "$ENV" = "prod" ]; then
    echo "⚠ 即将部署到 **生产环境** ($HOST)"
    read -r -p "确认？输入 prod 继续: " CONFIRM
    [ "$CONFIRM" = "prod" ] || { echo "已取消"; exit 1; }
fi

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
BIN="$ROOT/bin/linux-amd64"
SERVICES=(caiwu-api caiwu-worker caiwu-scheduler caiwu-vnc-relay)

# ── 1. 本地产物校验 ──
[ -d "$BIN" ] || { echo "ERROR: $BIN 不存在，请先 make build-prod" >&2; exit 1; }
for cmd in api worker scheduler vnc-relay etl; do
    [ -f "$BIN/$cmd" ] || { echo "ERROR: 缺少 $BIN/$cmd" >&2; exit 1; }
done
echo "→ 校验二进制为静态链接"
for cmd in api worker scheduler vnc-relay etl; do
    if command -v file >/dev/null 2>&1; then
        file "$BIN/$cmd" | grep -q "statically linked" || {
            echo "ERROR: $cmd 不是静态链接（部署到目标机可能因缺库无法启动）" >&2
            file "$BIN/$cmd" >&2
            exit 1
        }
    fi
done

# ── 2. 生成校验和清单 ──
cd "$BIN"
sha256sum api worker scheduler vnc-relay etl > SHA256SUMS
cd "$ROOT"
echo "→ 校验和清单已生成"

# ── 3. 传输到服务器的 bin.new（不覆盖正在运行的 bin）──
echo "→ 传输到 $HOST:/app/bin.new"
rsync -az --delete "$BIN/" "$HOST:/app/bin.new/"

# ── 4. 远程：校验 → 停服 → 原子切换 → 起服 → 验证 ──
echo "→ 远程执行部署"
ssh "$HOST" ENV="$ENV" SERVICES="${SERVICES[*]}" 'bash -s' <<'REMOTE'
set -euo pipefail

cd /app/bin.new
sha256sum -c SHA256SUMS

# 迁移必须在停服前完成（迁移失败则中止，不切换二进制）
if [ -x /app/bin.new/etl ]; then
    echo "→ 迁移状态"
    /app/bin.new/etl migrate status || true
    echo "→ 执行迁移（dry-run）"
    /app/bin.new/etl migrate up --dry-run
    echo "→ 执行迁移"
    /app/bin.new/etl migrate up
fi

echo "→ 停止服务"
# shellcheck disable=SC2086
sudo systemctl stop $SERVICES

echo "→ 原子切换 bin"
cd /app
if [ -d bin ]; then sudo mv bin "bin.old.$(date +%s)"; fi
sudo mv bin.new bin

echo "→ 启动服务"
# shellcheck disable=SC2086
sudo systemctl start $SERVICES

echo "→ 验证"
sleep 2
for svc in $SERVICES; do
    systemctl is-active "$svc" >/dev/null || { echo "ERROR: $svc 未启动" >&2; systemctl status "$svc" --no-pager >&2; exit 1; }
done
curl -fsS localhost:8080/healthz
echo
curl -fsS localhost:8080/readyz
echo
curl -fsS localhost:8080/version
echo
echo "✅ 部署完成"
REMOTE

echo "→ 清理旧版本（保留最近 3 个）"
ssh "$HOST" 'cd /app && ls -dt bin.old.* 2>/dev/null | tail -n +4 | xargs -r sudo rm -rf'

echo "✅ 部署到 $ENV ($HOST) 完成"
