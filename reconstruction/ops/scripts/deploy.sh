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
#
# 迁移文件也一并传：`etl migrate` 从 <etl 所在目录>/db/migrations
# 读。不传就会读到空目录（迁移数 0）或旧版本。Dockerfile 也把
# db/migrations 拷进镜像，两边保持同一布局。
echo "→ 传输到 $HOST:/app/bin.new"
rsync -az --delete "$BIN/" "$HOST:/app/bin.new/"
rsync -az --delete "$ROOT/db/migrations/" "$HOST:/app/bin.new/db/migrations/"

# ── 4. 远程：校验 → 迁移 → 停服 → 原子切换 → 起服 → 验证 ──
echo "→ 远程执行部署"
ssh "$HOST" ENV="$ENV" SERVICES="${SERVICES[*]}" 'bash -s' <<'REMOTE'
set -euo pipefail

cd /app/bin.new
sha256sum -c SHA256SUMS

# 迁移必须在停服前完成。
#
# 为什么这里要硬校验 etl 存在且可执行：旧版本是 `if [ -x .../etl ]`，
# 而 etl 的 migrate 子命令过去是桩（打印「未实现」并 exit 1）。那时这个 if
# 不会拦住任何东西，而 `set -euo pipefail` 会在第一条 migrate 命令上就把
# 部署提前终止（停服之前，属于「安全失败」，但部署永远停在迁移步骤）。
# 现在 migrate 已真实实现：这里的失败就是真失败（配置/连接/dirty），
# 不应被 `|| true` 吞掉。
[ -x /app/bin.new/etl ] || { echo "ERROR: /app/bin.new/etl 缺失或不可执行，无法迁移" >&2; exit 1; }
echo "→ 迁移状态（只读）"
/app/bin.new/etl migrate status --dir /app/bin.new/db/migrations || true
echo "→ 迁移预检（dry-run）"
/app/bin.new/etl migrate up --dry-run --dir /app/bin.new/db/migrations
echo "→ 执行迁移"
/app/bin.new/etl migrate up --dir /app/bin.new/db/migrations

echo "→ 停止服务"
# shellcheck disable=SC2086
sudo systemctl stop $SERVICES

echo "→ 原子切换 bin"
cd /app
if [ -d bin ]; then sudo mv bin "bin.old.$(date +%s)"; fi
sudo mv bin.new bin
# 迁移目录随二进制一起切换：runbook 里的 /app/etl migrate 参考同一位置
[ -d /app/bin/db/migrations ] || { echo "ERROR: 切换后缺少 db/migrations" >&2; exit 1; }

echo "→ 启动服务"
# shellcheck disable=SC2086
sudo systemctl start $SERVICES

echo "→ 验证"
sleep 2
for svc in $SERVICES; do
    systemctl is-active "$svc" >/dev/null || { echo "ERROR: $svc 未启动" >&2; systemctl status "$svc" --no-pager >&2; exit 1; }
done
# 默认 HTTP_ADDR 是 127.0.0.1:8080；若 env 改成对外监听，localhost 仍可访问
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
