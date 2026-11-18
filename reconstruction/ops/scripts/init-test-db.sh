#!/usr/bin/env bash
#
# 初始化测试库：建库 + 跑全部迁移 + 校验关键约束。
#
# 用途：CI / 本地集成测试前准备一个干净的 idc_test。
# 与生产无关——**脚本内置安全闸，只允许本机**。
#
# 用法：
#   ./ops/scripts/init-test-db.sh              # 默认 idc_test
#   ./ops/scripts/init-test-db.sh idc_test_2   # 指定库名
#   DROP_FIRST=1 ./ops/scripts/init-test-db.sh # 先删再建（危险，仅限测试库）
#
set -euo pipefail

DB_NAME="${1:-idc_test}"
MIGRATIONS_DIR="$(cd "$(dirname "$0")/../../db/migrations" && pwd)"

# ── 安全闸 1：库名必须以 _test 结尾 ──────────────────────────────
case "$DB_NAME" in
  *_test|*_test_*)
    ;;
  *)
    echo "拒绝：库名 '$DB_NAME' 不以 _test 结尾。本脚本只用于测试库。" >&2
    echo "若确需给开发库建表，请用 deploy 流程。" >&2
    exit 2
    ;;
esac

# ── 安全闸 2：必须显式提供本机连接参数 ───────────────────────────
: "${DB_HOST:?必须设置 DB_HOST（只允许 127.0.0.1 或 localhost）}"
: "${DB_USER:?必须设置 DB_USER}"
: "${DB_PASSWORD:?必须设置 DB_PASSWORD}"

case "$DB_HOST" in
  127.0.0.1|localhost|::1)
    ;;
  *)
    echo "拒绝：DB_HOST='$DB_HOST' 不是本机。本脚本只用于本地测试库。" >&2
    exit 2
    ;;
esac

command -v mysql >/dev/null 2>&1 || {
  echo "缺少 mysql 客户端。安装后重试，或改用 go run 版本（见 db/README.md）。" >&2
  exit 3
}

MYSQL=(mysql --protocol=TCP -h "$DB_HOST" -P "${DB_PORT:-3306}" -u "$DB_USER" "-p$DB_PASSWORD")

# ── 步骤 1：建库（或重建）──────────────────────────────────────
if [[ "${DROP_FIRST:-0}" == "1" ]]; then
  echo "==> 删除已有库 $DB_NAME（DROP_FIRST=1）"
  "${MYSQL[@]}" -e "DROP DATABASE IF EXISTS \`$DB_NAME\`"
fi

echo "==> 创建库 $DB_NAME（utf8mb4 / utf8mb4_unicode_ci）"
"${MYSQL[@]}" -e "CREATE DATABASE IF NOT EXISTS \`$DB_NAME\` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"

# ── 步骤 2：按序执行 up 迁移 ───────────────────────────────────
echo "==> 执行迁移（$MIGRATIONS_DIR）"
shopt -s nullglob
mapfile -t MIGRATIONS < <(ls "$MIGRATIONS_DIR"/*.up.sql | sort)
if [[ ${#MIGRATIONS[@]} -eq 0 ]]; then
  echo "没有找到 *.up.sql" >&2
  exit 4
fi

for f in "${MIGRATIONS[@]}"; do
  echo "  - $(basename "$f")"
  "${MYSQL[@]}" "$DB_NAME" < "$f"
done

# ── 步骤 3：校验关键约束确实存在 ───────────────────────────────
echo "==> 校验关键唯一索引"
REQUIRED_INDEXES=(
  "finance_refunds:uk_user_idem"        # 退款幂等
  "finance_funding_lots:uk_entry"       # 批次来源唯一
)
fail=0
for pair in "${REQUIRED_INDEXES[@]}"; do
  table="${pair%%:*}"
  index="${pair##*:}"
  n=$("${MYSQL[@]}" -N -B "$DB_NAME" -e \
    "SELECT COUNT(*) FROM information_schema.statistics
     WHERE table_schema='$DB_NAME' AND table_name='$table' AND index_name='$index'")
  if [[ "$n" == "0" ]]; then
    echo "  ✗ 缺失：$table.$index" >&2
    fail=1
  else
    echo "  ✓ $table.$index"
  fi
done
if [[ $fail -ne 0 ]]; then
  echo "关键约束缺失——迁移不完整，测试库不可信。" >&2
  exit 5
fi

# ── 步骤 4：汇总 ───────────────────────────────────────────────
tables=$("${MYSQL[@]}" -N -B -e \
  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='$DB_NAME'")
echo "==> 完成：$DB_NAME 共 $tables 张表"
