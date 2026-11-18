#!/usr/bin/env bash
set -euo pipefail
#
# etl-verify.sh — ETL 全量迁移校验（P5-ETL-VERIFY，纯只读）
#
# 五个维度，缺一不可：
#   ① 逐表行数对比
#   ② 主键完整性（无重复 / 无空洞）
#   ③ 外键有效性（users → finance_accounts → finance_ledger_entries
#                  → finance_funding_lots → finance_consumptions）
#   ④ 金额校验和（整数分；源侧 DECIMAL 乘 100 仍在十进制内，全程无 float）
#   ⑤ 抽样字段级比对（每表 N 行，逐字段；差异用 diff -u 列出具体行）
#
# ─────────────────────────────────────────────────────────────
# 只读保证（三重）
# ─────────────────────────────────────────────────────────────
#   1) 每条连接先 SET SESSION TRANSACTION READ ONLY，并回读
#      @@session.transaction_read_only 断言为 1；此后任何 DML 都被服务端拒绝。
#   2) 每条 SQL 过白名单守卫：只允许 SELECT / SHOW / WITH 开头；禁分号；
#      禁 INTO OUTFILE / INTO DUMPFILE / FOR UPDATE。
#   3) 脚本自身不写库、不建表、不改数据，也不产生任何中间文件
#      （抽样与校验和比对都在管道/进程替换中完成）。
#
# ─────────────────────────────────────────────────────────────
# 连接参数（只从环境变量取；不落盘、不进 argv，避免 ps 泄漏口令）
# ─────────────────────────────────────────────────────────────
#   ETL_SRC_DB_HOST / _PORT / _USER / _PASSWORD / _NAME   旧库（只读账号）
#   ETL_DST_DB_HOST / _PORT / _USER / _PASSWORD / _NAME   新库（只读账号）
#
#   可选：
#   ETL_VERIFY_MYSQL              mysql 客户端路径，默认 mysql
#   ETL_VERIFY_SAMPLE_SIZE        每表抽样行数，默认 100
#   ETL_VERIFY_SEED               抽样种子，默认 0（同种子可复现同一批行）
#   ETL_VERIFY_MAX_DIFF           每个检查最多打印的差异行数，默认 20
#   ETL_VERIFY_ONLY               只跑指定维度，如 "2,4"，默认 1,2,3,4,5
#   ETL_VERIFY_SKIP_TIME_FIELDS   1 = 抽样不比时间列（口径有争议时用）
#   ETL_VERIFY_ALLOW_SAME_DB      1 = 允许源/目标同名同机（默认拒绝，防自比自）
#   ETL_VERIFY_EXPECTED_DELTA_<表>  该表预期的行数差（源 - 目标），默认 0。
#       仅用于 REDESIGN / 合表场景（如 finance_ledger_entries 合并旧
#       account_transactions 后行数必然不等）。一旦非 0，该表 ②④⑤ 不再做
#       1:1 比对，改为显式 SKIP —— MIGRATION-MAP.md §1 的红线是
#       「宁可显式声明，不得静默放过」。
#
# 退出码：
#   0 = 五个维度全部通过（若用 ETL_VERIFY_ONLY 过滤过维度，汇总行会写明「只跑了哪些」，
#       未跑的维度不构成通过证据）
#   1 = 至少一个维度发现差异
#   2 = 用法 / 环境变量 / 只读守卫错误
#   3 = mysql 客户端缺失、连接失败，或 SQL/DDL 不匹配（无法验证 ≠ 验证通过）
#
# 依赖：bash ≥ 4.2、mysql 客户端、MySQL 8.0+（脚本用 LAG() 窗口函数做空洞检测，
# 仓库迁移在 MySQL 8.0.29 上验证）。
#
# ─────────────────────────────────────────────────────────────
# 校验面（源表 -> 目标表）
# ─────────────────────────────────────────────────────────────
#   users                  -> identity_users
#   finance_accounts       -> finance_accounts
#   finance_ledger_entries -> finance_ledger_entries
#   finance_funding_lots   -> finance_funding_lots
#   finance_consumptions   -> finance_consumptions
#   finance_refunds        -> finance_refunds
#
# 只覆盖「有明确源→目标字段映射」的财务主链 6 张表（MIGRATION-MAP.md §1）。
# 新增表 = 在 TABLE_ORDER/TABLES 各加一行，再按需补 AMOUNT_SPEC / GROUP_KEY /
# FK_EDGES / SAMPLE_SPEC。
#
# 不在本脚本范围内（见 MIGRATION-MAP.md §1 的处置分类）：
#   - 归档表（account_transactions、finance_ledger_account_type_normalizations）
#   - 丢弃表（personal_access_tokens 等，需在 ETL 报告留档）
#   - finance_operations / finance_reconciliation_diffs 结构差异较大，映射未落定
#
# 本脚本**不替代**账务恒等式门禁（ADR-008）：
#   Σ 台账 = Σ 账户余额、Σ 批次剩余 = Σ 账户余额 由
#   caiwu-etl reconcile / finance:hot-standby-drift 负责；
#   本脚本只回答「源与目标是否等价」。
#
# 已知口径（必须知道，否则会误判）：
#   * BLOCKER-1：旧库 12 行非 cash 台账被历史回填了现金账户 id，新 schema 要求
#     置 NULL（MIGRATION-MAP.md §13.1a）。故 samples 比对 account_id 时两侧
#     统一取「effective account_id」= cash 行取原值、非 cash 行取 NULL。
#   * users.password → identity_users.password_hash；password_algo 由
#     '###' 前缀推导（P0 R-28）。⑤ 须在「刚迁完、尚无登录触发惰性 rehash」时跑，
#     否则哈希被 rehash 会报差异——那是预期行为，不是迁移缺陷。
#   * 两个会话时区都固定 UTC，故时间列可比的前提是 ETL 按源值（UTC）写入；
#     源列 NULL 而目标被写成迁移时刻，属于「伪造时间」，本脚本会报差异。
#   * finance_refunds 的旧 status 是 tinyint(0/1/2)，新是枚举，映射未在
#     MIGRATION-MAP 落地，故 ⑤ 不对该表做比对（避免臆造口径），但 ①②③④ 照跑。
#
# 用法示例：
#   ETL_SRC_DB_HOST=127.0.0.1 ETL_SRC_DB_USER=ro ETL_SRC_DB_PASSWORD=secret \
#   ETL_SRC_DB_NAME=legacy_db \
#   ETL_DST_DB_HOST=127.0.0.1 ETL_DST_DB_USER=ro ETL_DST_DB_PASSWORD=secret \
#   ETL_DST_DB_NAME=caiwu_db \
#   ./ops/scripts/etl-verify.sh

readonly SCRIPT_NAME="${0##*/}"
readonly MYSQL_BIN="${ETL_VERIFY_MYSQL:-mysql}"
readonly SAMPLE_SIZE="${ETL_VERIFY_SAMPLE_SIZE:-100}"
readonly SAMPLE_SEED="${ETL_VERIFY_SEED:-0}"
readonly MAX_DIFF="${ETL_VERIFY_MAX_DIFF:-20}"
readonly ONLY="${ETL_VERIFY_ONLY:-1,2,3,4,5}"
readonly SKIP_TIME="${ETL_VERIFY_SKIP_TIME_FIELDS:-0}"
readonly ALLOW_SAME_DB="${ETL_VERIFY_ALLOW_SAME_DB:-0}"

FAILURES=0
CHECKS=0
SKIPPED=0

# ── 输出 ──────────────────────────────────────────────────────
log()  { printf '%s\n' "$*"; }
info() { printf '  %s\n' "$*"; }
ok()   { CHECKS=$((CHECKS + 1)); printf '  [OK]   %s\n' "$*"; }
fail() { CHECKS=$((CHECKS + 1)); FAILURES=$((FAILURES + 1)); printf '  [FAIL] %s\n' "$*" >&2; }
skip() { SKIPPED=$((SKIPPED + 1)); printf '  [SKIP] %s\n' "$*"; }
die()  { printf '%s: %s\n' "$SCRIPT_NAME" "$1" >&2; exit "${2:-2}"; }

# 「无法验证」必须与「验证不通过」区分开：
#   验证不通过 = 退出 1（main 末尾显式给出）；
#   查询失败 / 连接中断 / 表列不匹配 = 退出 3（q() 里显式 die 3）。
# 不用 ERR trap：它会在命令替换的子 shell 里重复触发，且 trap 内 exit 会再触发一次，
# 造成重复报错并掩盖真实退出码。q() 里直接判状态码，配合 set -e 精确传播 3。

# 打印两段文本的差异，只打 -/+ 行，最多 MAX_DIFF 行
show_diff() {
    local title="$1" a="$2" b="$3" d="" line n=0
    printf '  --- %s\n' "$title" >&2
    if [[ -z "$a" && -z "$b" ]]; then
        printf '  （两侧均为空）\n' >&2
        return 0
    fi
    # 任一侧为空时 diff -u 会输出一条孤立的 "-"，可读性差；统一走「只列目标行」分支
    if [[ -z "$a" ]]; then
        while IFS= read -r line; do
            [[ -z "$line" ]] && continue
            n=$((n + 1))
            if ((n > MAX_DIFF)); then
                printf '  ...（差异已截断，只显示前 %s 行）\n' "$MAX_DIFF" >&2
                break
            fi
            printf '  +%s\n' "$line" >&2
        done < <(printf '%s\n' "$b")
        return 0
    fi
    d="$(diff -u <(printf '%s\n' "$a") <(printf '%s\n' "$b") || true)"
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        case "$line" in
            ---*|+++*|@@*) continue ;;
        esac
        n=$((n + 1))
        if ((n > MAX_DIFF)); then
            printf '  ...（差异已截断，只显示前 %s 行）\n' "$MAX_DIFF" >&2
            break
        fi
        printf '  %s\n' "$line" >&2
    done < <(printf '%s\n' "$d")
}

# ── 校验目标表清单（顺序即执行顺序；②③④⑤ 都按此遍历）──────
TABLE_ORDER=(users finance_accounts finance_ledger_entries finance_funding_lots finance_consumptions finance_refunds)
declare -A TABLES=(
    [users]="identity_users"
    [finance_accounts]="finance_accounts"
    [finance_ledger_entries]="finance_ledger_entries"
    [finance_funding_lots]="finance_funding_lots"
    [finance_consumptions]="finance_consumptions"
    [finance_refunds]="finance_refunds"
)

# ── 金额字段映射（旧 DECIMAL(12,2) 元 -> 新 BIGINT 分）─────────
# 源侧一律 ROUND(col * 100)：DECIMAL 乘整数仍是精确十进制，全程不经 float。
declare -A AMOUNT_SPEC=(
    [users]='total_sales_amount:total_sales_cents'
    [finance_accounts]='available_amount:available_cents
frozen_amount:frozen_cents'
    [finance_ledger_entries]='change_amount:change_cents
balance_after:balance_after_cents'
    [finance_funding_lots]='amount:amount_cents
remaining_amount:remaining_cents'
    [finance_consumptions]='amount:amount_cents
restored_amount:restored_cents
refunded_amount:refunded_cents'
    [finance_refunds]='amount:amount_cents'
)

# ④ 的分组维度：按此键做分组求和，抓「+5/-5 互相抵消」的漏检
declare -A GROUP_KEY=(
    [users]='id'
    [finance_accounts]='user_id'
    [finance_ledger_entries]='user_id'
    [finance_funding_lots]='user_id'
    [finance_consumptions]='user_id'
    [finance_refunds]='user_id'
)

# ── ⑤ 抽样字段级比对（旧表达式|新表达式；顺序即列序）──────────
# 只收录映射明确的列；时间列可由 ETL_VERIFY_SKIP_TIME_FIELDS=1 关掉。
# 表达式里一律用单引号写 SQL 字面量（ANSI_QUOTES 模式下双引号是标识符）。
declare -A SAMPLE_SPEC=(
    [users]="id|id
COALESCE(email,'')|COALESCE(email,'')
password|password_hash
nickname|display_name
COALESCE(phone,'')|COALESCE(phone,'')
company|company
qq|qq
alipay_real_name|alipay_real_name
COALESCE(alipay_account,'')|COALESCE(alipay_account,'')
COALESCE(referral_code,'')|COALESCE(referral_code,'')
referrer_user_id|referrer_user_id
member_level_id|member_level_id
customer_type|customer_type
ROUND(total_sales_amount*100)|total_sales_cents
status|status
created_at|created_at
deleted_at|deleted_at"
    [finance_accounts]="id|id
user_id|user_id
currency|currency
ROUND(available_amount*100)|available_cents
ROUND(frozen_amount*100)|frozen_cents
version|version
created_at|created_at"
    [finance_ledger_entries]="id|id
entry_no|entry_no
CASE WHEN account_type = 'cash' THEN account_id ELSE NULL END|account_id
user_id|user_id
account_type|account_type
event_type|event_type
ROUND(change_amount*100)|change_cents
ROUND(balance_after*100)|balance_after_cents
currency|currency
COALESCE(source_type,'')|COALESCE(source_type,'')
source_id|source_id
COALESCE(origin_type,'')|COALESCE(origin_type,'')
origin_id|origin_id
COALESCE(operator_type,'')|COALESCE(operator_type,'')
operator_id|operator_id
COALESCE(operator_name,'')|COALESCE(operator_name,'')
COALESCE(remark,'')|remark
COALESCE(trace_id,'')|COALESCE(trace_id,'')
created_at|created_at"
    [finance_funding_lots]="id|id
lot_no|lot_no
account_id|account_id
user_id|user_id
entry_id|entry_id
COALESCE(source_type,'')|COALESCE(source_type,'')
source_id|source_id
COALESCE(origin_type,'')|COALESCE(origin_type,'')
origin_id|origin_id
ROUND(amount*100)|amount_cents
ROUND(remaining_amount*100)|remaining_cents
data_quality|data_quality
created_at|created_at"
    [finance_consumptions]="id|id
account_id|account_id
user_id|user_id
lot_id|lot_id
entry_id|entry_id
COALESCE(source_type,'')|COALESCE(source_type,'')
source_id|source_id
ROUND(amount*100)|amount_cents
ROUND(restored_amount*100)|restored_cents
ROUND(refunded_amount*100)|refunded_cents
restored_entry_id|restored_entry_id
created_at|created_at"
)

# ── ③ 外键边（目标库表名；nullable 列只查非空行）──────────────
# 顺序即 DOMAIN-MODEL.md R-21 的插入拓扑序。
# 边按目标库表名书写；源库侧用 SRC_TABLE_NAME 映射回旧表名
# （旧库没有 identity_* 前缀，其余财务表同名）。
FK_EDGES=(
    'finance_accounts|user_id|identity_users|id|0'
    'finance_ledger_entries|user_id|identity_users|id|0'
    'finance_ledger_entries|account_id|finance_accounts|id|1'
    'finance_ledger_entries|funding_lot_id|finance_funding_lots|id|1'
    'finance_funding_lots|account_id|finance_accounts|id|0'
    'finance_funding_lots|user_id|identity_users|id|0'
    'finance_funding_lots|entry_id|finance_ledger_entries|id|0'
    'finance_consumptions|account_id|finance_accounts|id|0'
    'finance_consumptions|user_id|identity_users|id|0'
    'finance_consumptions|lot_id|finance_funding_lots|id|0'
    'finance_consumptions|entry_id|finance_ledger_entries|id|0'
    'finance_consumptions|restored_entry_id|finance_ledger_entries|id|1'
    'finance_refunds|user_id|identity_users|id|0'
)

declare -A SRC_TABLE_NAME=(
    [identity_users]='users'
)

# ─────────────────────────────────────────────────────────────
# 连接层
# ─────────────────────────────────────────────────────────────

# 标识符白名单（库名 / 表名 / 列名）：拒绝任何可拼接注入口径
validate_ident() {
    [[ "$1" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || die "非法标识符: '$1'"
}

# SQL 只读守卫：只放行 SELECT / SHOW / WITH，禁分号与导出/加锁子句
guard_sql() {
    local sql="$1" head up
    [[ -n "$sql" ]] || die "拒绝执行空 SQL"
    case "$sql" in
        *';'*) die "拒执行含分号的 SQL（防多语句）: $sql" ;;
    esac
    up="$(printf '%s' "$sql" | tr '[:lower:]' '[:upper:]')"
    case "$up" in
        *'INTO OUTFILE'*|*'INTO DUMPFILE'*|*'FOR UPDATE'*|*'LOCK IN SHARE MODE'*)
            die "拒执行含写盘/加锁子句的 SQL: $sql" ;;
    esac
    head="${up%% *}"
    case "$head" in
        SELECT|SHOW|WITH|'(SELECT') ;;
        *) die "只读守卫：只允许 SELECT/SHOW/WITH，收到 '${head}'" ;;
    esac
    return 0
}

# q <src|dst> <sql>  -> stdout 为 --batch 转义后的结果
q() {
    local side="$1" sql="$2"
    local host port user pass name
    case "$side" in
        src) host="$SRC_HOST"; port="$SRC_PORT"; user="$SRC_USER"; pass="$SRC_PASS"; name="$SRC_NAME" ;;
        dst) host="$DST_HOST"; port="$DST_PORT"; user="$DST_USER"; pass="$DST_PASS"; name="$DST_NAME" ;;
        *) die "q(): 未知 side '$side'" ;;
    esac
    guard_sql "$sql"
    local rc=0
    # 查询失败必须映射为退出码 3（无法验证），不得让 set -e 把它变成 1（被读成「有差异」）
    MYSQL_PWD="$pass" "$MYSQL_BIN" \
        --protocol=TCP -h "$host" -P "$port" -u "$user" \
        --batch --skip-column-names --default-character-set=utf8mb4 \
        --connect-timeout=10 \
        --init-command="SET SESSION transaction_read_only = 1, SESSION time_zone = '+00:00'" \
        "$name" -e "$sql" </dev/null || rc=$?
    if ((rc != 0)); then
        die "查询失败（$side:$name，退出码 $rc）——无法验证，不等于通过：$sql" 3
    fi
}

db_of() { if [[ "$1" == src ]]; then printf '%s' "$SRC_NAME"; else printf '%s' "$DST_NAME"; fi; }

count_rows() { # side table
    q "$1" "SELECT COUNT(*) FROM \`$2\`"
}

table_exists() { # side table
    local db n
    db="$(db_of "$1")"
    n="$(q "$1" "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = '$db' AND table_name = '$2'")"
    [[ "$n" == "1" ]]
}

column_type() { # side table column -> "data_type<TAB>numeric_scale"
    local db
    db="$(db_of "$1")"
    q "$1" "SELECT data_type, COALESCE(numeric_scale, -1) FROM information_schema.columns WHERE table_schema = '$db' AND table_name = '$2' AND column_name = '$3'"
}

expected_delta() { # table -> 允许的行数差（源 - 目标），默认 0
    local var="ETL_VERIFY_EXPECTED_DELTA_$1"
    printf '%s' "${!var:-0}"
}

enabled() { # dim
    case ",$ONLY," in
        *",$1,"*) return 0 ;;
        *) return 1 ;;
    esac
}

# ─────────────────────────────────────────────────────────────
# ① 逐表行数对比
# ─────────────────────────────────────────────────────────────
dim1_row_counts() {
    log ""
    log "① 逐表行数对比"
    local t d n_src n_dst want diff
    for t in "${TABLE_ORDER[@]}"; do
        d="${TABLES[$t]}"
        n_src="$(count_rows src "$t")"
        n_dst="$(count_rows dst "$d")"
        want="$(expected_delta "$t")"
        diff=$((n_src - n_dst))
        if [[ "$diff" == "$want" ]]; then
            if [[ "$want" == "0" ]]; then
                ok "$t -> $d: $n_src 行"
            else
                ok "$t -> $d: src=$n_src dst=$n_dst（差 $diff，已声明预期 $want）"
            fi
        else
            fail "$t -> $d: 行数不符 src=$n_src dst=$n_dst 差=$diff 预期=$want"
        fi
    done
}

# ─────────────────────────────────────────────────────────────
# ② 主键完整性（无重复 / 无空洞）
# ─────────────────────────────────────────────────────────────
pk_dups() { # side table -> "pk<TAB>cnt" 行
    q "$1" "SELECT id, COUNT(*) AS c FROM \`$2\` GROUP BY id HAVING c > 1 ORDER BY id"
}

pk_gaps() { # side table -> "gap_from<TAB>gap_to" 区间（LAG 窗口函数，需 MySQL 8.0+）
    q "$1" "SELECT prev_id + 1 AS gap_from, id - 1 AS gap_to FROM (SELECT id, LAG(id) OVER (ORDER BY id) AS prev_id FROM \`$2\`) x WHERE prev_id IS NOT NULL AND id > prev_id + 1 ORDER BY gap_from"
}

pk_fingerprint() { # side table -> "count<TAB>min<TAB>max<TAB>distinct"
    q "$1" "SELECT COUNT(*), COALESCE(MIN(id), 'NULL'), COALESCE(MAX(id), 'NULL'), COUNT(DISTINCT id) FROM \`$2\`"
}

dim2_pk_integrity() {
    log ""
    log "② 主键完整性（无重复 / 无空洞）"
    local t d dup_s dup_d gap_s gap_d fp_s fp_d
    for t in "${TABLE_ORDER[@]}"; do
        d="${TABLES[$t]}"
        if [[ "$(expected_delta "$t")" != "0" ]]; then
            skip "$t: 已声明行数差（REDESIGN/合表），主键不做 1:1 比对"
            continue
        fi

        dup_s="$(pk_dups src "$t")"
        dup_d="$(pk_dups dst "$d")"
        if [[ -z "$dup_s" && -z "$dup_d" ]]; then
            ok "$t: 两侧均无重复主键"
        else
            fail "$t: 存在重复主键（src ${dup_s:-无} / dst ${dup_d:-无}）"
            if [[ -n "$dup_d" ]]; then show_diff "$d 重复主键" "" "$dup_d"; fi
        fi

        fp_s="$(pk_fingerprint src "$t")"
        fp_d="$(pk_fingerprint dst "$d")"
        if [[ "$fp_s" == "$fp_d" ]]; then
            ok "$t: 主键域一致（count/min/max/distinct）"
        else
            fail "$t: 主键域不一致 src=[$fp_s] dst=[$fp_d]"
        fi

        # 空洞：逐区间比对，源有空则目标必须相同、源无则目标不得多
        gap_s="$(pk_gaps src "$t")"
        gap_d="$(pk_gaps dst "$d")"
        if [[ "$gap_s" == "$gap_d" ]]; then
            if [[ -z "$gap_s" ]]; then
                ok "$t: 两侧主键连续无空洞"
            else
                ok "$t: 空洞模式与源一致（$(printf '%s\n' "$gap_s" | grep -c . || true) 段）"
            fi
        else
            fail "$t: 主键空洞模式不一致"
            show_diff "$d 空洞区间（- 源 / + 目标）" "$gap_s" "$gap_d"
        fi
    done
}

# ─────────────────────────────────────────────────────────────
# ③ 外键有效性
# ─────────────────────────────────────────────────────────────
fk_orphans() { # side child col parent pcol nullable
    q "$1" "SELECT COUNT(*) AS orphan_cnt FROM \`$2\` c LEFT JOIN \`$4\` p ON c.\`$3\` = p.\`$5\` WHERE c.\`$3\` IS NOT NULL AND p.\`$5\` IS NULL"
}

fk_orphan_ids() { # side child col parent pcol nullable
    q "$1" "SELECT c.id, c.\`$3\` AS ref_value FROM \`$2\` c LEFT JOIN \`$4\` p ON c.\`$3\` = p.\`$5\` WHERE c.\`$3\` IS NOT NULL AND p.\`$5\` IS NULL ORDER BY c.id LIMIT $((MAX_DIFF * 5))"
}

dim3_fk_validity() {
    log ""
    log "③ 外键有效性（users → finance_accounts → ledger → lots → consumptions）"
    local edge child col parent pcol nullable n_src n_dst ids s_child s_parent
    for edge in "${FK_EDGES[@]}"; do
        IFS='|' read -r child col parent pcol nullable <<<"$edge"

        # 源库侧换成旧表名（identity_users -> users），否则会查不存在的表
        s_child="${SRC_TABLE_NAME[$child]:-$child}"
        s_parent="${SRC_TABLE_NAME[$parent]:-$parent}"

        # nullable 位只记录在边定义里（可空边与非空边的修复口径不同）；
        # SQL 中统一按 `col IS NOT NULL` 过滤 —— NULL 引用不算悬空。
        n_src="$(fk_orphans src "$s_child" "$col" "$s_parent" "$pcol" "$nullable")"
        n_dst="$(fk_orphans dst "$child" "$col" "$parent" "$pcol" "$nullable")"
        if [[ "$n_dst" == "0" ]]; then
            ok "$child.$col -> $parent.$pcol: 目标无悬空引用（源侧悬空 $n_src）"
        else
            fail "$child.$col -> $parent.$pcol: 目标悬空 $n_dst 行（源侧悬空 $n_src）"
            ids="$(fk_orphan_ids dst "$child" "$col" "$parent" "$pcol" "$nullable")"
            if [[ -n "$ids" ]]; then show_diff "悬空行（id<TAB>引用值）" "" "$ids"; fi
        fi
    done

    # 台账账户类型约束：非 cash 行不得挂现金账户（MIGRATION-MAP §13.1a BLOCKER-1）
    local bad
    bad="$(q dst "SELECT COUNT(*) FROM finance_ledger_entries WHERE account_type <> 'cash' AND account_id IS NOT NULL")"
    if [[ "$bad" == "0" ]]; then
        ok "finance_ledger_entries: 非 cash 行 account_id 均为 NULL"
    else
        fail "finance_ledger_entries: $bad 行非 cash 仍挂 account_id（违反 ck_ledger_account_by_type）"
        show_diff "违规行" "" "$(q dst "SELECT id, account_type, account_id FROM finance_ledger_entries WHERE account_type <> 'cash' AND account_id IS NOT NULL ORDER BY id LIMIT $((MAX_DIFF * 5))")"
    fi

    # cash 行必须有账户 id
    bad="$(q dst "SELECT COUNT(*) FROM finance_ledger_entries WHERE account_type = 'cash' AND account_id IS NULL")"
    if [[ "$bad" == "0" ]]; then
        ok "finance_ledger_entries: cash 行均有 account_id"
    else
        fail "finance_ledger_entries: $bad 行 cash 缺少 account_id"
    fi
}

# ─────────────────────────────────────────────────────────────
# ④ 金额校验和（整数分）
# ─────────────────────────────────────────────────────────────
money_stats() { # side table expression -> "count<TAB>count_nonnull<TAB>sum<TAB>min<TAB>max"
    q "$1" "SELECT COUNT(*), COUNT($3), COALESCE(SUM($3), 0), COALESCE(MIN($3), 'NULL'), COALESCE(MAX($3), 'NULL') FROM \`$2\`"
}

money_by_group() { # side table keyexpr valexpr
    q "$1" "SELECT \`$3\`, COALESCE(SUM($4), 0) FROM \`$2\` GROUP BY \`$3\` ORDER BY \`$3\`"
}

dim4_money_checksums() {
    log ""
    log "④ 金额校验和（整数分，源侧 DECIMAL×100 精确转分）"
    local t d pairs pair oc nc stats_s stats_d type_s type_d k gs gd

    # 预检：源列必须是 decimal 且 scale=2，否则 ×100 不能等值表征「分」
    for t in "${TABLE_ORDER[@]}"; do
        pairs="${AMOUNT_SPEC[$t]:-}"
        [[ -z "$pairs" ]] && continue
        d="${TABLES[$t]}"
        while IFS= read -r pair; do
            [[ -z "$pair" ]] && continue
            oc="${pair%%:*}"; nc="${pair##*:}"
            type_s="$(column_type src "$t" "$oc")"
            if [[ "$type_s" != $'decimal\t2' ]]; then
                die "④ 预检失败：$t.$oc 期望 decimal(scale=2)，实际 [$(printf '%s' "$type_s" | tr '\t' '/')]；金额口径无法校验" 3
            fi
            type_d="$(column_type dst "$d" "$nc")"
            if [[ "$type_d" != $'bigint\t0' ]]; then
                die "④ 预检失败：$d.$nc 期望 bigint，实际 [$(printf '%s' "$type_d" | tr '\t' '/')]；目标不是整数分" 3
            fi
        done <<<"$pairs"
    done
    ok "金额列类型预检：源 decimal(12,2) / 目标 bigint(分)"

    for t in "${TABLE_ORDER[@]}"; do
        pairs="${AMOUNT_SPEC[$t]:-}"
        [[ -z "$pairs" ]] && continue
        d="${TABLES[$t]}"
        if [[ "$(expected_delta "$t")" != "0" ]]; then
            skip "$t: 已声明行数差，金额校验和不可比"
            continue
        fi
        while IFS= read -r pair; do
            [[ -z "$pair" ]] && continue
            oc="${pair%%:*}"; nc="${pair##*:}"
            stats_s="$(money_stats src "$t" "ROUND(\`$oc\` * 100)")"
            stats_d="$(money_stats dst "$d" "\`$nc\`")"
            if [[ "$stats_s" == "$stats_d" ]]; then
                ok "$t.$oc -> $d.$nc: 校验和一致 [$stats_d]"
            else
                fail "$t.$oc -> $d.$nc: 校验和不一致"
                log "    源 (count/count_nonnull/sum/min/max): $stats_s"
                log "    目标                              : $stats_d"
                show_diff "逐行取值差异（id<TAB>源分<TAB>目标分）" \
                    "$(q src "SELECT id, ROUND(\`$oc\` * 100) FROM \`$t\` ORDER BY id")" \
                    "$(q dst "SELECT id, \`$nc\` FROM \`$d\` ORDER BY id")"
            fi

            # 分组校验和：防 +5/-5 互相抵消
            k="${GROUP_KEY[$t]}"
            if [[ -n "$k" ]]; then
                gs="$(money_by_group src "$t" "$k" "ROUND(\`$oc\` * 100)")"
                gd="$(money_by_group dst "$d" "$k" "\`$nc\`")"
                if [[ "$gs" == "$gd" ]]; then
                    ok "$t.$oc 按 $k 分组求和一致"
                else
                    fail "$t.$oc 按 $k 分组求和不一致（存在互相抵消）"
                    show_diff "分组（$k<TAB>sum）" "$gs" "$gd"
                fi
            fi
        done <<<"$pairs"
    done
}

# ─────────────────────────────────────────────────────────────
# ⑤ 抽样字段级比对
# ─────────────────────────────────────────────────────────────
sample_ids() { # side table
    q "$1" "SELECT id FROM \`$2\` ORDER BY CRC32(CONCAT('$SAMPLE_SEED:', id)) LIMIT $SAMPLE_SIZE"
}

sample_query() { # side table idcsv spec_key(0=旧 1=新)
    local side="$1" t="$2" ids="$3" want="$4"
    local exprs=() line ex
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        if [[ "$want" == "0" ]]; then ex="${line%%|*}"; else ex="${line##*|}"; fi
        if [[ "$SKIP_TIME" == "1" && "$ex" =~ (created_at|updated_at) ]]; then
            continue
        fi
        exprs+=("$ex")
    done <<<"${SAMPLE_SPEC[$t]:-}"
    local sel
    sel="$(IFS=', '; printf '%s' "${exprs[*]}")"
    q "$side" "SELECT $sel FROM \`$t\` WHERE id IN ($ids) ORDER BY id"
}

sample_header() { # table
    local line ex names=()
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        ex="${line%%|*}"
        if [[ "$SKIP_TIME" == "1" && "$ex" =~ (created_at|updated_at) ]]; then
            continue
        fi
        names+=("$ex")
    done <<<"${SAMPLE_SPEC[$t]:-}"
    (IFS='|'; printf '%s' "${names[*]}")
}

dim5_field_samples() {
    log ""
    log "⑤ 抽样字段级比对（每表 $SAMPLE_SIZE 行，种子 $SAMPLE_SEED）"
    local t d ids idcsv rows_s rows_d n
    for t in "${TABLE_ORDER[@]}"; do
        d="${TABLES[$t]}"
        if [[ -z "${SAMPLE_SPEC[$t]:-}" ]]; then
            skip "$t: 无字段映射口径（status 枚举等未在 MIGRATION-MAP 落定），仅跑 ①~④"
            continue
        fi
        if [[ "$(expected_delta "$t")" != "0" ]]; then
            skip "$t: 已声明行数差，抽样不可比"
            continue
        fi

        # 抽样行由目标侧确定，两侧用同一批 id 查询 → 行对齐，diff 直接对应行
        ids="$(sample_ids dst "$d")"
        if [[ -z "$ids" ]]; then
            ok "$t: 目标为空表，无需抽样"
            continue
        fi
        idcsv="$(printf '%s\n' "$ids" | paste -sd, -)"
        # 主键来自目标库的返回，仍按「只许数字与逗号」再校验一次，杜绝拼接注入
        [[ "$idcsv" =~ ^[0-9]+(,[0-9]+)*$ ]] || die "⑤ 抽样的主键列表非法: $idcsv"

        rows_s="$(sample_query src "$t" "$idcsv" 0)"
        rows_d="$(sample_query dst "$d" "$idcsv" 1)"
        n="$(printf '%s\n' "$ids" | grep -c . || true)"

        if [[ "$rows_s" == "$rows_d" ]]; then
            ok "$t -> $d: $n 行逐字段一致"
        else
            fail "$t -> $d: $n 行中存在字段差异"
            log "    列序: $(sample_header "$t")"
            show_diff "抽样逐行差异（- 源 / + 目标）" "$rows_s" "$rows_d"
        fi
    done
}

# ─────────────────────────────────────────────────────────────
# 预检与主流程
# ─────────────────────────────────────────────────────────────
preflight() {
    command -v "$MYSQL_BIN" >/dev/null 2>&1 || die "缺少 mysql 客户端（可用 ETL_VERIFY_MYSQL 指定路径）" 3

    local v
    for v in ETL_SRC_DB_HOST ETL_SRC_DB_USER ETL_SRC_DB_PASSWORD ETL_SRC_DB_NAME \
             ETL_DST_DB_HOST ETL_DST_DB_USER ETL_DST_DB_PASSWORD ETL_DST_DB_NAME; do
        [[ -n "${!v:-}" ]] || die "必须设置环境变量 $v" 2
    done

    SRC_HOST="$ETL_SRC_DB_HOST"; SRC_PORT="${ETL_SRC_DB_PORT:-3306}"
    SRC_USER="$ETL_SRC_DB_USER"; SRC_PASS="$ETL_SRC_DB_PASSWORD"; SRC_NAME="$ETL_SRC_DB_NAME"
    DST_HOST="$ETL_DST_DB_HOST"; DST_PORT="${ETL_DST_DB_PORT:-3306}"
    DST_USER="$ETL_DST_DB_USER"; DST_PASS="$ETL_DST_DB_PASSWORD"; DST_NAME="$ETL_DST_DB_NAME"

    validate_ident "$SRC_NAME"
    validate_ident "$DST_NAME"
    [[ "$SRC_PORT" =~ ^[0-9]+$ ]] || die "ETL_SRC_DB_PORT 不是端口号" 2
    [[ "$DST_PORT" =~ ^[0-9]+$ ]] || die "ETL_DST_DB_PORT 不是端口号" 2
    [[ "$SAMPLE_SIZE" =~ ^[1-9][0-9]*$ ]] || die "ETL_VERIFY_SAMPLE_SIZE 必须是正整数" 2
    [[ "$MAX_DIFF" =~ ^[1-9][0-9]*$ ]] || die "ETL_VERIFY_MAX_DIFF 必须是正整数" 2
    [[ "$SAMPLE_SEED" =~ ^[0-9]+$ ]] || die "ETL_VERIFY_SEED 必须是非负整数" 2

    # 自比自守卫：源与目标同名同机时，五维校验会 100% 假绿
    if [[ "$SRC_NAME" == "$DST_NAME" && "$SRC_HOST" == "$DST_HOST" && "$SRC_PORT" == "$DST_PORT" ]]; then
        [[ "$ALLOW_SAME_DB" == "1" ]] || die "源库与目标库同名同机（$SRC_HOST:$SRC_PORT/$SRC_NAME），拒绝自比自（确需如此设 ETL_VERIFY_ALLOW_SAME_DB=1）" 2
    fi

    # 只读断言：init-command 已置 READ ONLY，此处回读确认设置真的生效
    local ro
    ro="$(q src "SELECT @@session.transaction_read_only")" || die "无法连接源库 $SRC_HOST:$SRC_PORT/$SRC_NAME" 3
    [[ "$ro" == "1" ]] || die "源库会话不是只读（transaction_read_only=$ro），拒绝继续" 2
    ro="$(q dst "SELECT @@session.transaction_read_only")" || die "无法连接目标库 $DST_HOST:$DST_PORT/$DST_NAME" 3
    [[ "$ro" == "1" ]] || die "目标库会话不是只读（transaction_read_only=$ro），拒绝继续" 2

    # 表存在性：缺表是「无法验证」，不是「验证通过」
    local t d missing=()
    for t in "${TABLE_ORDER[@]}"; do
        d="${TABLES[$t]}"
        table_exists src "$t" || missing+=("源库缺失: $t")
        table_exists dst "$d" || missing+=("目标库缺失: $d")
    done
    if (( ${#missing[@]} > 0 )); then
        printf '  %s\n' "${missing[@]}" >&2
        die "表清单不完整，无法校验" 3
    fi
    ok "预检通过：只读会话 ×2、表清单 ×${#TABLE_ORDER[@]}、抽样参数合法"
}

main() {
    log "== ETL 全量迁移校验（P5-ETL-VERIFY）=========================="
    log "源: ${ETL_SRC_DB_HOST:-?}:${ETL_SRC_DB_PORT:-3306}/${ETL_SRC_DB_NAME:-?}  ->  目标: ${ETL_DST_DB_HOST:-?}:${ETL_DST_DB_PORT:-3306}/${ETL_DST_DB_NAME:-?}"
    log "维度: $ONLY   抽样: $SAMPLE_SIZE 行/表   种子: $SAMPLE_SEED   最多打印差异: $MAX_DIFF 行"

    preflight

    # 不用 `enabled N && dim...`：dim 函数返回非零（理论上的意外）会被
    # set -e 之外的短路语义吞掉，且更隐蔽。显式 if 才能让失败显性化。
    if enabled 1; then dim1_row_counts; fi
    if enabled 2; then dim2_pk_integrity; fi
    if enabled 3; then dim3_fk_validity; fi
    if enabled 4; then dim4_money_checksums; fi
    if enabled 5; then dim5_field_samples; fi

    log ""
    log "== 汇总 ===================================================="
    log "检查项: $CHECKS   失败: $FAILURES   跳过(已声明): $SKIPPED"
    if ((FAILURES > 0)); then
        log "结果: FAIL —— 迁移数据与源不一致，禁止切换/放行"
        exit 1
    fi
    if [[ "$ONLY" != "1,2,3,4,5" ]]; then
        # 被过滤掉的维度没有跑，说「五维全过」就是假绿
        log "结果: PASS（本次只跑了维度 $ONLY；未跑的维度不构成通过证据）"
        exit 0
    fi
    if ((SKIPPED > 0)); then
        log "结果: PASS（含 $SKIPPED 项已声明的跳过；跳过项不构成通过证据）"
        exit 0
    fi
    log "结果: PASS —— 五个维度全部通过"
    exit 0
}

main "$@"
