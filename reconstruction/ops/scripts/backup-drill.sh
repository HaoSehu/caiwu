#!/usr/bin/env bash
set -euo pipefail
#
# backup-drill.sh —— 备份校验与恢复演练（P2-BACKUP-VERIFY，门禁第 9 条）
#
# 判定标准只有一条：备份能不能**真的恢复**。文件存在、大小正常都不算。
# 本脚本做三件事，缺一不算备份可用：
#   1. dump 后立刻算 sha256，连同大小写进 append-only 审计日志（JSONL）
#   2. 把备份恢复到一个名字带 _drill_ 的临时库，逐表比对行数与 CHECKSUM TABLE
#   3. 演练失败 = 备份不可用 = 退出码非 0；演练报告必须落盘
#
# 安全边界（红线）：
#   - 对源库只有只读操作：mysqldump --single-transaction、SELECT COUNT、CHECKSUM TABLE
#   - 临时库名必须匹配 ^[A-Za-z0-9_]*_drill_[A-Za-z0-9_]+$，否则直接拒绝（与
#     internal/platform/backup 的 caiwu_drill_ 前缀一致）
#   - 备份文件里若出现 USE / CREATE DATABASE / DROP DATABASE 语句，拒绝导入临时库
#   - 临时库只在 EXIT trap 里 DROP，且 DROP 前再做一次库名校验；清理失败退出码 9
#
# 用法：
#   ./ops/scripts/backup-drill.sh                   # 导出 + sha256 审计 + 恢复演练
#   ./ops/scripts/backup-drill.sh --dry-run         # 只打印计划，不连库、不写盘
#   ./ops/scripts/backup-drill.sh --no-checksum     # 只比行数（大库省一半 I/O）
#   ./ops/scripts/backup-drill.sh --tables a,b      # 只比对指定表
#   ./ops/scripts/backup-drill.sh --backup-dir DIR  # 覆盖输出目录
#
# 环境变量（命名与 internal/platform/config 一致）：
#   DB_HOST DB_PORT(默认 3306) DB_USER DB_PASSWORD DB_NAME   必填
#   BACKUP_DIR    备份/报告目录（默认 <reconstruction>/var/backups）
#   AUDIT_LOG     审计日志（默认 $BACKUP_DIR/backup-audit.jsonl）
#   DRILL_PREFIX  临时库前缀（默认 caiwu_drill_，必须含 _drill_）
#   MYSQL_BIN / MYSQLDUMP_BIN  客户端可执行文件覆盖
#   DRILL_TABLES  等价于 --tables
#
# 退出码：
#   0 通过  2 用法错误  3 缺少命令  4 配置/安全闸  5 导出失败
#   6 sha256 校验失败  7 恢复导入失败  8 演练结果不一致（备份不可用）  9 临时库清理失败
#
# 每月演练（crontab，务必选写入低峰；并发写会让行数/校验和漂移，造成误报）：
#   30 3 1 * * DB_HOST=127.0.0.1 DB_USER=backup DB_PASSWORD=*** DB_NAME=idc \
#     /opt/caiwu/reconstruction/ops/scripts/backup-drill.sh >>/var/log/caiwu-backup-drill.log 2>&1
#
# 另：表清单为空时按失败处理（exit 8）——「没比对任何表」等于没演练。
#

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT_DIR=$(cd "$SCRIPT_DIR/../.." && pwd)

BACKUP_DIR=${BACKUP_DIR:-$ROOT_DIR/var/backups}
# 审计日志默认跟随备份目录；仅当环境变量显式给定时才独立固定。
AUDIT_LOG_ENV=${AUDIT_LOG:-}
AUDIT_LOG=${AUDIT_LOG:-$BACKUP_DIR/backup-audit.jsonl}
DRILL_PREFIX=${DRILL_PREFIX:-caiwu_drill_}
MYSQL_BIN=${MYSQL_BIN:-mysql}
MYSQLDUMP_BIN=${MYSQLDUMP_BIN:-mysqldump}

DRY_RUN=0
CHECKSUM=1
TABLES_ARG=${DRILL_TABLES:-}

TS=$(date -u +%Y%m%dT%H%M%SZ)
START_EPOCH=$(date +%s)
TMP_DB=""
TMP_DB_CREATED=0
TMP_FILE=""
DUMP_FILE=""
REPORT_PATH=""
REPORT_WRITTEN=0
SHA256=""
SIZE_BYTES=0
TABLES_CHECKED=0
MISMATCH_COUNT=0
MISMATCH_JSON=()
REPORT_DIR_READY=0

usage() {
  cat <<'EOF'
backup-drill.sh —— 备份校验与恢复演练（P2-BACKUP-VERIFY）

用法：
  backup-drill.sh [--dry-run] [--no-checksum] [--tables t1,t2] [--backup-dir DIR]

  --dry-run       只打印计划；不连接数据库、不写任何文件
  --no-checksum   只比行数，跳过 CHECKSUM TABLE
  --tables a,b    只比对指定表（默认从 information_schema 取全部 BASE TABLE）
  --backup-dir D  覆盖备份/报告目录
  -h, --help      显示本帮助

退出码：0 通过 / 2 用法 / 3 缺命令 / 4 配置或安全闸 / 5 导出失败 /
        6 sha256 失败 / 7 恢复失败 / 8 演练不一致（备份不可用）/ 9 清理失败
EOF
}

log() { printf '[backup-drill] %s\n' "$*" >&2; }

die() {
  local code=$1
  shift
  printf '[backup-drill] ERROR: %s\n' "$*" >&2
  exit "$code"
}

now_iso() { date -u +%Y-%m-%dT%H:%M:%SZ; }

json_escape() {
  local s=${1-}
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  s=${s//$'\n'/\\n}
  s=${s//$'\r'/\\r}
  s=${s//$'\t'/\\t}
  printf '%s' "$s"
}

need_cmd() { command -v "$1" >/dev/null 2>&1 || die 3 "缺少命令：$1"; }

check_commands() {
  local c
  for c in awk gzip mktemp grep tr wc date basename dirname; do
    need_cmd "$c"
  done
  need_cmd "$MYSQL_BIN"
  need_cmd "$MYSQLDUMP_BIN"
  if ! command -v sha256sum >/dev/null 2>&1 && ! command -v shasum >/dev/null 2>&1; then
    die 3 "缺少 sha256sum / shasum"
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

validate_env() {
  local v
  for v in DB_HOST DB_USER DB_NAME; do
    if [[ -z "${!v-}" ]]; then
      die 4 "必须设置 $v"
    fi
  done
  # 密码允许为空字符串，但变量必须显式存在，否则多是误用了错误的 env 文件。
  if [[ -z "${DB_PASSWORD+set}" ]]; then
    die 4 "必须设置 DB_PASSWORD（允许为空字符串，但必须显式导出）"
  fi
  DB_PORT=${DB_PORT:-3306}

  [[ "$DB_HOST" =~ ^[A-Za-z0-9_.:-]+$ ]] || die 4 "DB_HOST 含非法字符：$DB_HOST"
  [[ "$DB_PORT" =~ ^[0-9]+$ ]] || die 4 "DB_PORT 必须是数字：$DB_PORT"
  [[ "$DB_USER" =~ ^[A-Za-z0-9_.@-]+$ ]] || die 4 "DB_USER 含非法字符：$DB_USER"
  [[ "$DB_NAME" =~ ^[A-Za-z0-9_]+$ ]] || die 4 "DB_NAME 只允许字母数字下划线：$DB_NAME"

  case "$DB_NAME" in
    *"$DRILL_PREFIX"*)
      die 4 "DB_NAME=$DB_NAME 看起来是演练临时库，拒绝作为源库"
      ;;
  esac
}

cleanup() {
  local rc=$?
  trap - EXIT
  if [[ -n "$TMP_FILE" ]]; then
    rm -f "$TMP_FILE"
  fi
  if [[ "$TMP_DB_CREATED" == "1" ]]; then
    # DROP 前二次校验：只可能删带 _drill_ 的库，且不等于源库。
    if [[ "$TMP_DB" =~ ^[A-Za-z0-9_]*_drill_[A-Za-z0-9_]+$ && "$TMP_DB" != "${DB_NAME:-}" ]]; then
      if "${MYSQL[@]}" -e "DROP DATABASE IF EXISTS \`$TMP_DB\`" >/dev/null 2>&1; then
        log "临时库已清理：$TMP_DB"
      else
        log "WARN 临时库清理失败，请手动执行：DROP DATABASE IF EXISTS \`$TMP_DB\`"
        if (( rc == 0 )); then
          rc=9
        fi
      fi
    else
      log "WARN 临时库名未通过安全校验，拒绝自动 DROP：$TMP_DB"
    fi
  fi
  exit "$rc"
}

audit_append() {
  # 参数：action status extras(已序列化的 JSON 片段，可为空)
  local action=$1 status=$2 extra=${3-}
  mkdir -p "$(dirname "$AUDIT_LOG")"
  printf '{"ts":"%s","actor_type":"system","actor":"backup-drill","action":"%s","target_type":"database","target_id":"%s","status":"%s"%s}\n' \
    "$(now_iso)" "$(json_escape "$action")" "$(json_escape "${DB_NAME:-}")" "$(json_escape "$status")" "$extra" \
    >>"$AUDIT_LOG"
}

write_report() {
  # 参数：status message
  local status=$1 message=${2-}
  if (( REPORT_WRITTEN == 1 )); then
    return 0
  fi
  REPORT_WRITTEN=1
  if (( REPORT_DIR_READY == 0 )); then
    if ! mkdir -p "$BACKUP_DIR" 2>/dev/null; then
      log "WARN 报告目录不可写：$BACKUP_DIR"
      return 0
    fi
    REPORT_DIR_READY=1
  fi
  REPORT_PATH="$BACKUP_DIR/drill-${TS}.json"

  local mism="" m first=1 checksum_json=false
  if (( MISMATCH_COUNT > 0 )); then
    for m in "${MISMATCH_JSON[@]}"; do
      if (( first )); then
        first=0
      else
        mism+=","
      fi
      mism+="$m"
    done
  fi
  if (( CHECKSUM )); then
    checksum_json=true
  fi
  if ! [[ "$SIZE_BYTES" =~ ^[0-9]+$ ]]; then
    SIZE_BYTES=0
  fi

  cat >"$REPORT_PATH" <<JSON
{
  "generated_at": "$(now_iso)",
  "status": "$(json_escape "$status")",
  "message": "$(json_escape "$message")",
  "source_db": "$(json_escape "${DB_NAME:-}")",
  "backup_path": "$(json_escape "$DUMP_FILE")",
  "backup_sha256": "$(json_escape "$SHA256")",
  "backup_size_bytes": $SIZE_BYTES,
  "temp_db": "$(json_escape "$TMP_DB")",
  "tables_checked": $TABLES_CHECKED,
  "tables_mismatched": $MISMATCH_COUNT,
  "checksum_enabled": $checksum_json,
  "duration_seconds": $(( $(date +%s) - START_EPOCH )),
  "mismatches": [$mism]
}
JSON
  log "演练报告：$REPORT_PATH"
}

fail_run() {
  local code=$1 message=$2
  log "FAIL $message"
  write_report "error" "$message"
  audit_append "backup.drill" "failed" \
    ",\"temp_db\":\"$(json_escape "$TMP_DB")\",\"report\":\"$(json_escape "$REPORT_PATH")\",\"message\":\"$(json_escape "$message")\"" \
    2>/dev/null || log "WARN 审计写入失败：$AUDIT_LOG"
  printf 'RESULT ERROR  %s\n' "$message" >&2
  exit "$code"
}

print_plan() {
  local mode="行数"
  if (( CHECKSUM )); then
    mode="行数 + CHECKSUM TABLE"
  fi
  cat <<EOF
[DRY-RUN] 不连接数据库，不写任何文件。计划如下：
  源库        : ${DB_NAME:-<未设置>} @ ${DB_HOST:-<未设置>}:${DB_PORT:-3306}
  备份文件    : $BACKUP_DIR/${DB_NAME:-<db>}-<UTC时间戳>.sql.gz（附 .sha256）
  审计日志    : $AUDIT_LOG（JSONL，只追加）
  临时库      : ${DRILL_PREFIX}<UTC时间戳>_<pid>（演练后 DROP）
  比对方式    : $mode
  表清单      : ${TABLES_ARG:-<运行期从 information_schema 读取全部 BASE TABLE>}
  步骤        : mysqldump -> sha256+审计 -> 恢复临时库 -> 逐表比对 -> 清理 -> 报告
  判定        : 任一步失败或表清单为空 => 退出码非 0（备份不可用）
EOF
}

# ── 参数解析 ────────────────────────────────────────────────────
while (( $# > 0 )); do
  case "$1" in
    --dry-run)
      DRY_RUN=1
      ;;
    --no-checksum)
      CHECKSUM=0
      ;;
    --tables)
      if (( $# < 2 )); then
        die 2 "--tables 需要参数"
      fi
      TABLES_ARG=$2
      shift
      ;;
    --backup-dir)
      if (( $# < 2 )); then
        die 2 "--backup-dir 需要参数"
      fi
      BACKUP_DIR=$2
      if [[ -z "$AUDIT_LOG_ENV" ]]; then
        AUDIT_LOG="$BACKUP_DIR/backup-audit.jsonl"
      fi
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      usage >&2
      die 2 "未知参数：$1"
      ;;
  esac
  shift
done

validate_env
TMP_DB="${DRILL_PREFIX}${TS}_$$"
if ! [[ "$TMP_DB" =~ ^[A-Za-z0-9_]*_drill_[A-Za-z0-9_]+$ ]]; then
  die 4 "临时库名不合规（须形如 caiwu_drill_<ts>_<pid>）：$TMP_DB"
fi
if [[ "$TMP_DB" == "$DB_NAME" ]]; then
  die 4 "临时库名与源库同名，拒绝执行"
fi

if (( DRY_RUN == 1 )); then
  print_plan
  exit 0
fi

check_commands

MYSQL=("$MYSQL_BIN" --protocol=TCP -h "$DB_HOST" -P "$DB_PORT" -u "$DB_USER"
  --default-character-set=utf8mb4 --connect-timeout=10)
DUMP=("$MYSQLDUMP_BIN" --protocol=TCP -h "$DB_HOST" -P "$DB_PORT" -u "$DB_USER"
  --default-character-set=utf8mb4 --single-transaction --quick --skip-lock-tables
  --hex-blob --triggers "$DB_NAME")
# 密码只经环境变量传给子进程，不进 argv（避免 ps 泄露）。
export MYSQL_PWD="$DB_PASSWORD"

# trap 必须在 MYSQL 数组就绪之后安装：cleanup 依赖它 DROP 临时库。
trap cleanup EXIT

sql_scalar() { "${MYSQL[@]}" -N -B -e "$1"; }

table_count() {
  local db=$1 tbl=$2
  "${MYSQL[@]}" -N -B -e "SELECT COUNT(*) FROM \`$db\`.\`$tbl\`"
}

table_checksum() {
  local db=$1 tbl=$2 out
  out=$("${MYSQL[@]}" -N -B -e "CHECKSUM TABLE \`$db\`.\`$tbl\`") || return 1
  printf '%s' "$out" | awk -F'\t' 'NR==1 { print $2 }'
}

add_mismatch() {
  local t=$1 er=${2-} ar=${3-} es=${4-} as=${5-} reason=$6
  MISMATCH_COUNT=$((MISMATCH_COUNT + 1))
  MISMATCH_JSON+=("{\"table\":\"$(json_escape "$t")\",\"expected_rows\":${er:-null},\"actual_rows\":${ar:-null},\"expected_checksum\":\"$(json_escape "$es")\",\"actual_checksum\":\"$(json_escape "$as")\",\"reason\":\"$reason\"}")
  printf 'DIFF  %-36s rows=%s vs %s  reason=%s\n' "$t" "${er:--}" "${ar:--}" "$reason" >&2
}

# ── 1. 导出 ─────────────────────────────────────────────────────
mkdir -p "$BACKUP_DIR"
DUMP_FILE="$BACKUP_DIR/${DB_NAME}-${TS}.sql.gz"
TMP_FILE=$(mktemp "$BACKUP_DIR/.dump-${TS}.XXXXXX")

log "开始导出 $DB_NAME -> $DUMP_FILE"
if ! "${DUMP[@]}" | gzip -c >"$TMP_FILE"; then
  fail_run 5 "mysqldump 导出失败（库 $DB_NAME）"
fi
if ! mv "$TMP_FILE" "$DUMP_FILE"; then
  fail_run 5 "备份文件落盘失败：$DUMP_FILE"
fi
TMP_FILE=""

# ── 2. sha256 + 审计 ────────────────────────────────────────────
SIZE_BYTES=$(wc -c <"$DUMP_FILE" | tr -d '[:space:]')
SHA256=$(sha256_of "$DUMP_FILE")
if ! printf '%s  %s\n' "$SHA256" "$(basename "$DUMP_FILE")" >"$DUMP_FILE.sha256"; then
  fail_run 5 "写入 sha256 旁注文件失败：$DUMP_FILE.sha256"
fi
log "备份完成：size=$SIZE_BYTES sha256=$SHA256"

if ! audit_append "backup.snapshot" "ok" \
  ",\"backup_path\":\"$(json_escape "$DUMP_FILE")\",\"sha256\":\"$SHA256\",\"size_bytes\":$SIZE_BYTES"; then
  fail_run 5 "审计日志写入失败：$AUDIT_LOG"
fi

# 恢复前独立重算一次，确认磁盘上的文件就是审计里登记的那份。
if command -v sha256sum >/dev/null 2>&1; then
  if ! (cd "$BACKUP_DIR" && sha256sum -c --status "$(basename "$DUMP_FILE").sha256"); then
    fail_run 6 "sha256 校验失败（文件与审计记录不一致）：$DUMP_FILE"
  fi
else
  if [[ "$(sha256_of "$DUMP_FILE")" != "$SHA256" ]]; then
    fail_run 6 "sha256 复算不一致：$DUMP_FILE"
  fi
fi

# sha256 只能证明文件没变，不能证明 gzip 流完整（导出时磁盘写满也会留下截断文件）。
if ! gzip -t "$DUMP_FILE" 2>/dev/null; then
  fail_run 6 "备份文件 gzip 完整性校验失败（截断或损坏）：$DUMP_FILE"
fi

# ── 3. 表清单（只读）───────────────────────────────────────────
if [[ -n "$TABLES_ARG" ]]; then
  IFS=',' read -r -a RAW_TABLES <<<"$TABLES_ARG"
else
  if ! src_list=$(sql_scalar "SELECT table_name FROM information_schema.tables
      WHERE table_schema = '$DB_NAME' AND table_type = 'BASE TABLE'
      ORDER BY table_name"); then
    fail_run 4 "读取源库表清单失败（检查权限与 DB_NAME）"
  fi
  mapfile -t RAW_TABLES <<<"$src_list"
fi

TABLES=()
for t in "${RAW_TABLES[@]}"; do
  t=${t//[[:space:]]/}
  if [[ -z "$t" ]]; then
    continue
  fi
  if ! [[ "$t" =~ ^[A-Za-z0-9_]+$ ]]; then
    fail_run 4 "表名含非法字符：$t"
  fi
  TABLES+=("$t")
done
if (( ${#TABLES[@]} == 0 )); then
  fail_run 8 "没有可比对的表（空演练 = 失败）"
fi

# ── 4. 源库只读统计（在恢复前立刻采样，缩小与 dump 的时间差）───
declare -A SRC_COUNT=()
declare -A SRC_SUM=()
mode="行数"
if (( CHECKSUM )); then
  mode="行数 + CHECKSUM"
fi
log "统计源库（只读，$mode）：${#TABLES[@]} 张表"
for t in "${TABLES[@]}"; do
  if ! c=$(table_count "$DB_NAME" "$t"); then
    fail_run 4 "源库 SELECT COUNT(\`$t\`) 失败（权限不足？）"
  fi
  SRC_COUNT["$t"]=$c
  if (( CHECKSUM )); then
    if ! s=$(table_checksum "$DB_NAME" "$t"); then
      fail_run 4 "源库 CHECKSUM TABLE \`$t\` 失败（需要 SELECT 权限）"
    fi
    SRC_SUM["$t"]=$s
  fi
done

# ── 5. 恢复到临时库 ────────────────────────────────────────────
log "创建临时库 $TMP_DB"
if ! "${MYSQL[@]}" -e "CREATE DATABASE \`$TMP_DB\` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"; then
  fail_run 7 "创建临时库失败：$TMP_DB"
fi
TMP_DB_CREATED=1

# 备份文件必须来自单库 mysqldump（不带 --databases）；若含库级语句，
# 导入时可能切库或删库——直接在导入前拒绝。
bad=$(gzip -dc "$DUMP_FILE" | grep -cE '^[[:space:]]*(USE|CREATE DATABASE|DROP DATABASE)' || true)
if ! [[ "$bad" =~ ^[0-9]+$ ]]; then
  fail_run 7 "无法读取备份文件（gzip/grep 失败）：$DUMP_FILE"
fi
if (( bad > 0 )); then
  fail_run 7 "备份文件含 USE/CREATE DATABASE/DROP DATABASE 语句（$bad 处），拒绝导入临时库"
fi

log "恢复备份到临时库 $TMP_DB"
if ! gzip -dc "$DUMP_FILE" | "${MYSQL[@]}" -D "$TMP_DB"; then
  fail_run 7 "导入备份到临时库失败：$TMP_DB"
fi

# ── 6. 逐表比对 ────────────────────────────────────────────────
log "逐表比对：$mode"
for t in "${TABLES[@]}"; do
  TABLES_CHECKED=$((TABLES_CHECKED + 1))
  src_count=${SRC_COUNT[$t]}
  src_sum=${SRC_SUM[$t]:-}

  if ! drill_count=$(table_count "$TMP_DB" "$t" 2>/dev/null); then
    add_mismatch "$t" "$src_count" "" "$src_sum" "" "missing_table"
    continue
  fi
  drill_sum=""
  if (( CHECKSUM )); then
    drill_sum=$(table_checksum "$TMP_DB" "$t" 2>/dev/null) || drill_sum=""
  fi

  mismatch=0
  reason=""
  if [[ "$src_count" != "$drill_count" ]]; then
    mismatch=1
    reason="row_count"
  elif (( CHECKSUM )) && [[ "$src_sum" != "$drill_sum" ]]; then
    mismatch=1
    reason="checksum"
  fi

  if (( mismatch == 1 )); then
    add_mismatch "$t" "$src_count" "$drill_count" "$src_sum" "$drill_sum" "$reason"
  else
    if (( CHECKSUM )); then
      printf 'OK    %-36s rows=%s checksum=%s\n' "$t" "$drill_count" "$drill_sum"
    else
      printf 'OK    %-36s rows=%s\n' "$t" "$drill_count"
    fi
  fi
done

# ── 7. 判定与报告 ──────────────────────────────────────────────
if (( MISMATCH_COUNT > 0 )); then
  write_report "fail" "备份不可用：$MISMATCH_COUNT 张表不一致（共比对 $TABLES_CHECKED 张）"
  audit_append "backup.drill" "failed" \
    ",\"temp_db\":\"$(json_escape "$TMP_DB")\",\"tables\":$TABLES_CHECKED,\"mismatches\":$MISMATCH_COUNT,\"report\":\"$(json_escape "$REPORT_PATH")\"" \
    2>/dev/null || log "WARN 审计写入失败：$AUDIT_LOG"
  printf 'RESULT FAIL  tables=%s mismatches=%s report=%s\n' \
    "$TABLES_CHECKED" "$MISMATCH_COUNT" "$REPORT_PATH" >&2
  exit 8
fi

write_report "pass" ""
audit_append "backup.drill" "ok" \
  ",\"temp_db\":\"$(json_escape "$TMP_DB")\",\"tables\":$TABLES_CHECKED,\"mismatches\":0,\"report\":\"$(json_escape "$REPORT_PATH")\"" \
  2>/dev/null || log "WARN 审计写入失败：$AUDIT_LOG"

printf 'RESULT PASS  tables=%s mode="%s" sha256=%s report=%s\n' \
  "$TABLES_CHECKED" "$mode" "$SHA256" "$REPORT_PATH"
