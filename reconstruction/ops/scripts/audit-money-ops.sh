#!/usr/bin/env bash
set -euo pipefail

# =============================================================================
# audit-money-ops.sh —— 资金写路径静态审计（CI 可用）
#
# 目的：静态找出所有「会动钱」的写操作，逐处检查是否同时具备
#       ① 行锁（FOR UPDATE）或乐观锁（version / remaining_cents CAS）
#       ② 事务（余额、台账、业务单必须同一事务提交）
#       ③ 幂等键（重试/并发不得重复扣款或重复入账）
#       ④ 审计留痕（谁、何时、对哪笔、结果）
#       并把不满足的项按严重性排序输出。
#
# 性质：**纯静态**。不打开数据库连接、不执行任何 SQL、不修改任何文件。
#       读到的 SQL 仅为文本；判定为启发式，命中项需要人工二次确认。
#
# 扫描范围（默认 = reconstruction/ 仓库根）：
#   db/queries/**/*.sql        sqlc 查询（写语句必须有 WHERE 守卫 / 唯一键）
#   db/migrations/*.sql        迁移（历史回填与 DDL，按较低严重性提示）
#   internal/**/*.go           领域服务（余额直写、内嵌 SQL、float 金额）
#   cmd/**/*.go  pkg/**/*.go   适配器 / 工具（含事务编排）
#   db/gen/**/*.go             sqlc 生成物（只报告，不要求人工改）
#   可选 --legacy：只读扫描 ../backend/app（旧 PHP 系统，对照用，默认关闭）
#
# 用法：
#   ./ops/scripts/audit-money-ops.sh                    # 文本报告；有 MEDIUM+ 可疑项退出 1
#   ./ops/scripts/audit-money-ops.sh --all              # 连同检查通过的写操作一起列出
#   ./ops/scripts/audit-money-ops.sh --format json      # CI 机器可读
#   ./ops/scripts/audit-money-ops.sh --fail-on high     # 仅 HIGH/CRITICAL 导致退出 1
#   ./ops/scripts/audit-money-ops.sh --paths internal/finance,db/queries
#   ./ops/scripts/audit-money-ops.sh --root /path/to/reconstruction
#   ./ops/scripts/audit-money-ops.sh --legacy           # 附带旧后端（只读）
#   ./ops/scripts/audit-money-ops.sh --list-rules       # 打印规则表
#   ./ops/scripts/audit-money-ops.sh --self-test        # 内置夹具自检
#
# 退出码：0 = 无达到阈值的可疑项；1 = 有可疑项；2 = 用法/环境错误。
# CI 接入（阻断合并）：
#   - name: money write-path audit
#     run: ./ops/scripts/audit-money-ops.sh
#   需要只看高危时用 --fail-on high（MEDIUM 通常是迁移回填，需人工排期）。
#
# ── 规则表（改实现必须同步改这里；--list-rules 打印同一份）──────────────────
#
# R1  CRITICAL  finance_ledger_entries 是 append-only：任何 UPDATE / DELETE /
#               REPLACE 都是红线（000001_init_finance.up.sql 第 9 节）。
#               台账只能追加「红冲」行，不能改历史行。
# R2  CRITICAL  动态拼接 SQL 写入资金表（Go 的 `+`/Sprintf、PHP 的 `.` 拼接）。
#               目标表与 WHERE 守卫无法静态判定，注入与漏条件风险不可评估。
# R3  CRITICAL  资金写操作既无事务、也无行锁/乐观锁证据。
#               并发下必然重复记账或余额漂移。
# R4  HIGH      资金 UPDATE 缺少行锁/乐观锁证据。合法写法只有两种：
#                 - 同事务内先 `SELECT ... FOR UPDATE`（或 GetForUpdate）；
#                 - CAS：`WHERE id = ? AND version = ?`、
#                   `SET remaining_cents = ? WHERE id = ? AND remaining_cents = ?`。
#               「先读后写」但读不加锁同样算 R4（TOCTOU）。
# R5  HIGH      资金 INSERT/UPDATE 缺少幂等证据：
#               Idempotency-Key / request_key / `ON DUPLICATE KEY` /
#               `uk_*idem*` 唯一键，四者至少其一。
# R6  HIGH      资金写操作缺少审计证据（audit 包、platform_audit_logs、
#               operator_id / operator_type / trace_id 至少其一）。
# R7  CRITICAL  金额列使用 DECIMAL / NUMERIC / FLOAT / DOUBLE / REAL。
#               金额一律 BIGINT 存「分」（列名 *_cents）。
# R8  CRITICAL  Go 结构体用 float32/float64 承载金额语义字段。
# R9  MEDIUM    迁移文件对 finance_* 做 UPDATE/INSERT/DELETE（历史回填/种子）。
#               迁移期间无法用应用层锁，须人工确认可重复执行且不覆盖线上余额。
# R0  MEDIUM    间接引用：写语句目标表不是 finance_*，但同一行/同语句出现
#               finance_*（JOIN、子查询、别名）。静态无法判定实际写入目标。
# R10 LOW       生成物（db/gen）或测试文件中的资金写：不作为修复对象，
#               只提示「生成源 / 测试替身」与生产路径的差异。
# R11 HIGH      Go 里直接给余额字段赋值（AvailableCents / FrozenCents /
#               RemainingCents 等），但所在函数内没有锁/CAS 证据。
#               余额只能经 AccountService/LedgerService 的受控路径修改。
#
# 判定口径（防误报的边界）：
#   - 以 `--` / `#`（SQL）与 `//`（Go）开头的行是注释，不参与写操作识别；
#     但注释**可以**作为 R4/R5/R6 的「证据」出现在上下文窗口内。
#   - SQL 证据窗口 = 该语句块（向上到上一条 `;` 或空行，向下到本条 `;`）。
#   - Go 证据窗口 = 命中行所在的整个函数体（列首 `func` 到列首 `}`）。
#   - 测试文件 (*_test.go) 仍参与 R7/R8（金额类型红线与测试无关），
#     其余资金写规则只出 R10 提示，不要求修复。
#   - 余额字段赋值的闭包委派（`s.mutate(..., func(a *X) ...)`）若同文件
#     能证明执行器有锁，降为 R11-LOW 交人工确认，不误报成 HIGH。
# =============================================================================

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
SCAN_ROOT="$DEFAULT_ROOT"

FORMAT="text"
# 默认阈值 medium：LOW 定义为「提示，不要求修复」（生成物/测试替身），
# 不应阻断合并；MEDIUM 及以上才代表需要人处理的资金风险。
FAIL_ON="medium"
SHOW_ALL=0
LEGACY=0
SELF_TEST=0
PATH_FILTER=""

RANK_CRITICAL=3
RANK_HIGH=2
RANK_MEDIUM=1
RANK_LOW=0

FINDING_SEV=()
FINDING_RULE=()
FINDING_FILE=()
FINDING_LINE=()
FINDING_MSG=()
FINDING_EVIDENCE=()
FINDING_COUNT=0
CHECKED_WRITES=0
SQL_FILES=0
GO_FILES=0
SKIPPED_TEST_WRITES=0

if [[ -t 1 && -z "${NO_COLOR:-}" ]]; then
    C_RESET=$'\033[0m'; C_RED=$'\033[31m'; C_YEL=$'\033[33m'
    C_CYN=$'\033[36m'; C_DIM=$'\033[2m'; C_BOLD=$'\033[1m'
else
    C_RESET=""; C_RED=""; C_YEL=""; C_CYN=""; C_DIM=""; C_BOLD=""
fi

usage() {
    # 只打印文件头注释块：从第一个 `# ===` 开始，到第二个结束（含）。
    awk '/^# =+$/{c++} c>=1{sub(/^# ?/,""); print} c==2{exit}' "${BASH_SOURCE[0]}"
}

die() { printf 'ERROR: %s\n' "$*" >&2; exit 2; }

list_rules() {
    cat <<'RULES'
R1  CRITICAL  finance_ledger_entries 上的 UPDATE/DELETE/REPLACE（append-only 红线）
R2  CRITICAL  动态拼接 SQL 写资金表（无法静态判定目标表/守卫）
R3  CRITICAL  资金写：无事务且无锁
R4  HIGH      资金 UPDATE：无行锁/乐观锁证据
R5  HIGH      资金写：无幂等证据（Idempotency-Key / 唯一键 / ON DUPLICATE KEY）
R6  HIGH      资金写：无审计证据（audit / operator_id / trace_id）
R7  CRITICAL  金额列使用 DECIMAL/NUMERIC/FLOAT/DOUBLE/REAL
R8  CRITICAL  Go 用 float32/float64 承载金额语义字段
R9  MEDIUM    迁移文件对 finance_* 的 UPDATE/INSERT/DELETE（回填需人工确认）
R0  MEDIUM    写语句间接引用 finance_*（JOIN/子查询），需人工确认实际写入目标
R10 LOW       生成物/测试文件中的资金写（提示，不要求修复）
R11 HIGH      Go 直接给余额字段赋值，但函数内无锁/CAS 证据
RULES
}

severity_rank() {
    case "$1" in
        critical|CRITICAL) echo "$RANK_CRITICAL" ;;
        high|HIGH)         echo "$RANK_HIGH" ;;
        medium|MEDIUM)     echo "$RANK_MEDIUM" ;;
        low|LOW)           echo "$RANK_LOW" ;;
        *)                 echo "$RANK_LOW" ;;
    esac
}

# record <severity> <rule> <file> <line> <message> <evidence>
record() {
    local sev="$1" rule="$2" file="$3" line="$4" msg="$5" evidence="${6:-}"
    evidence="${evidence#"${evidence%%[![:space:]]*}"}"
    evidence="${evidence%"${evidence##*[![:space:]]}"}"
    # 证据会进入 TSV / JSON，内部制表符先展开（Go 源码缩进是 tab）
    evidence="${evidence//$'\t'/    }"
    if (( ${#evidence} > 180 )); then
        evidence="${evidence:0:177}..."
    fi
    FINDING_SEV+=("$sev")
    FINDING_RULE+=("$rule")
    FINDING_FILE+=("$file")
    FINDING_LINE+=("$line")
    FINDING_MSG+=("$msg")
    FINDING_EVIDENCE+=("$evidence")
    FINDING_COUNT=$((FINDING_COUNT + 1))
}

# 热路径上的大小写不敏感匹配：直接用 bash 内建正则，避免每行 fork 一次 grep。
# 扫描全仓库时 grep-per-line 会让脚本跑成分钟级，门禁不可接受。
shopt -s nocasematch

MONEY_WORD='amount|balance|fee|price|total|cents|credit|debit|refund|frozen|available|money|cost|paid|payment|recharge|discount'
RE_R7="^[[:space:]]*[a-z0-9_]*(${MONEY_WORD})[a-z0-9_]*[[:space:]]+(decimal|numeric|float|double|real)([[:space:](]|$)"
RE_R8="^[[:space:]]*[a-z0-9_]*(${MONEY_WORD})[a-z0-9_]*[[:space:]]+float(32|64)([[:space:]]|$)"
RE_DYN="(sprintf|[[:space:]]\+[[:space:]])"
RE_FIN="finance_[a-z_]+"
RE_SQLWRITE='(update|insert into|delete from|replace into)[[:space:]]'
# 组1 = 动词+连接词（用于判别 OP），组2 = 可选 IGNORE，组3 = 目标表（恒存在）
RE_WRITE_LINE='(update[[:space:]]+|insert[[:space:]]+(ignore[[:space:]]+)?into[[:space:]]+|replace[[:space:]]+into[[:space:]]+|delete[[:space:]]+from[[:space:]]+)`?([a-z0-9_]+)'
# SQL 文件的写语句必须以关键字开头（列首），否则会误伤注释里的散文
RE_SQL_STMT='^[[:space:]]*`?(update[[:space:]]+|insert[[:space:]]+(ignore[[:space:]]+)?into[[:space:]]+|replace[[:space:]]+into[[:space:]]+|delete[[:space:]]+from[[:space:]]+)`?([a-z0-9_]+)'
RE_BALANCE_ASSIGN='\.([a-z0-9_]*(cents|balance|frozen|available))[[:space:]]*(\+=|-=|=)[[:space:]]*[^=]'
# 回调委派形态：`return s.mutate(ctx, ..., func(a *X) ...` —— 锁由被调执行器提供
RE_DELEGATE='(return[[:space:]]+)?s\.[a-z][a-z0-9_]*\([^)]*$|s\.[a-z][a-z0-9_]*\(.*func\('

# Go：取命中行所在的整个函数体（从 `func ` 列首到列首 `}`）。
go_enclosing_func() {
    local file="$1" line="$2"
    awk -v target="$line" '
        { buf[NR] = $0 }
        NR <= target && /^func / { start = NR }
        NR >= target && start > 0 && /^}/ && !end { end = NR }
        END {
            if (start == 0) start = 1
            if (end == 0) end = target + 40
            for (i = start; i <= end && i <= NR; i++) print buf[i]
        }
    ' "$file"
}
# ─────────────────────────── 参数解析 ───────────────────────────
while (($# > 0)); do
    case "$1" in
        --format)
            [[ $# -ge 2 ]] || die "--format 需要 text|json"
            FORMAT="$2"; shift 2 ;;
        --format=*) FORMAT="${1#*=}"; shift ;;
        --fail-on)
            [[ $# -ge 2 ]] || die "--fail-on 需要 critical|high|medium|low"
            FAIL_ON="$2"; shift 2 ;;
        --fail-on=*) FAIL_ON="${1#*=}"; shift ;;
        --all) SHOW_ALL=1; shift ;;
        --legacy) LEGACY=1; shift ;;
        --self-test) SELF_TEST=1; shift ;;
        --list-rules) list_rules; exit 0 ;;
        --root)
            [[ $# -ge 2 ]] || die "--root 需要目录"
            SCAN_ROOT="$2"; shift 2 ;;
        --root=*) SCAN_ROOT="${1#*=}"; shift ;;
        --paths)
            [[ $# -ge 2 ]] || die "--paths 需要相对路径（逗号分隔）"
            PATH_FILTER="$2"; shift 2 ;;
        --paths=*) PATH_FILTER="${1#*=}"; shift ;;
        -h|--help) usage; exit 0 ;;
        *) die "未知参数: $1（--help 查看用法）" ;;
    esac
done

case "$FORMAT" in text|json) ;; *) die "--format 只支持 text|json" ;; esac
case "$FAIL_ON" in
    critical|high|medium|low) FAIL_ON_RANK="$(severity_rank "$FAIL_ON")" ;;
    *) die "--fail-on 只支持 critical|high|medium|low" ;;
esac

if [[ ! -d "$SCAN_ROOT" ]]; then
    die "扫描根目录不存在: $SCAN_ROOT"
fi
SCAN_ROOT="$(cd "$SCAN_ROOT" && pwd)"

# ─────────────────────────── 内部状态 ───────────────────────────
SQL_FILES_LIST=""
GO_FILES_LIST=""
PHP_FILES_LIST=""
LEGACY_ROOT=""
OP=""
TABLE=""

reset_findings() {
    FINDING_SEV=(); FINDING_RULE=(); FINDING_FILE=(); FINDING_LINE=()
    FINDING_MSG=(); FINDING_EVIDENCE=()
    FINDING_COUNT=0
    CHECKED_WRITES=0
    SKIPPED_TEST_WRITES=0
    SQL_FILES=0
    GO_FILES=0
    PHP_FILES=0
    PASSED_LIST=""
}

path_allowed() {
    local f="$1" rel prefix
    [ -n "$PATH_FILTER" ] || return 0
    rel="${f#"$SCAN_ROOT"/}"
    local -a prefixes
    IFS=',' read -ra prefixes <<< "$PATH_FILTER"
    for prefix in "${prefixes[@]}"; do
        prefix="${prefix%/}"
        [ -n "$prefix" ] || continue
        case "$rel" in
            "$prefix"|"$prefix"/*) return 0 ;;
        esac
    done
    return 1
}

classify_file() {
    local f="$1"
    case "$f" in
        */db/migrations/*|*/database/migrations/*) echo "migration" ;;
        */db/gen/*)                                echo "generated" ;;
        *_test.go)                                 echo "test" ;;
        */db/queries/*)                            echo "query" ;;
        *.php)                                     echo "legacy" ;;
        *)                                         echo "source" ;;
    esac
}

# 证据判定：注释行也算证据（注释是契约的书面记录）。仅做文本匹配，不理解语法。
# 用 bash 内建正则（nocasematch 已开），避免每处判断 fork 一次 grep。
RE_EV_LOCK='for[[:space:]]+update|getforupdate|updatewithversion|lockforupdate|[[:space:]]version[[:space:]]*=[[:space:]]*(\?|@|\$)|and[[:space:]]+version[[:space:]]*=[[:space:]]*(\?|@|\$)|remaining_cents[[:space:]]*=[[:space:]]*(\?|@)|restored_cents[[:space:]]*=[[:space:]]*(\?|@)'
RE_EV_TX='begintx|intx|runintx|intransaction|begintransaction|db::transaction|start[[:space:]]+transaction|(^|[^a-z0-9_])tx\.'
RE_EV_IDEM='idempot|request_key|on[[:space:]]+duplicate[[:space:]]+key|insert[[:space:]]+ignore|uk_[a-z0-9_]*idem'
RE_EV_AUDIT='audit|operator_id|operator_type|platform_audit_logs|operatorid'

ev_lock()  { [[ "$1" =~ $RE_EV_LOCK ]]; }
ev_tx()    { [[ "$1" =~ $RE_EV_TX ]]; }
ev_idem()  { [[ "$1" =~ $RE_EV_IDEM ]]; }
ev_audit() { [[ "$1" =~ $RE_EV_AUDIT ]]; }

# 解析一行 SQL 写语句；成功时设置 OP/TABLE（TABLE 统一小写）。
parse_sql_write() {
    local t="$1"
    [[ "$t" =~ $RE_SQL_STMT ]] || return 1
    TABLE="${BASH_REMATCH[3],,}"
    case "${BASH_REMATCH[1]}" in
        update*)  OP="UPDATE" ;;
        insert*)  OP="INSERT" ;;
        replace*) OP="REPLACE" ;;
        delete*)  OP="DELETE" ;;
        *)        return 1 ;;
    esac
    return 0
}

# 取 SQL 语句块（向上到空行/分号，向下到分号）。
sql_statement_block() {
    local file="$1" line="$2"
    awk -v target="$line" '
        { l[NR] = $0 }
        END {
            s = target
            while (s > 1 && l[s-1] !~ /;[[:space:]]*$/ && l[s-1] !~ /^[[:space:]]*$/) s--
            e = target
            while (e < NR && l[e] !~ /;[[:space:]]*$/) e++
            for (i = s; i <= e && i <= NR; i++) print l[i]
        }
    ' "$file"
}

is_comment_line() {
    local t="${1#"${1%%[![:space:]]*}"}"
    case "$t" in --*|'#'*|//*|'*'*|'*/'*) return 0 ;; esac
    return 1
}

report_common_sql() {
    local file="$1" lineno="$2" kind="$3" block="$4" line="$5" sev
    local has_lock=0 has_tx=0 has_idem=0 has_audit=0
    ev_lock "$block"  && has_lock=1
    ev_tx "$block"    && has_tx=1
    ev_idem "$block"  && has_idem=1
    ev_audit "$block" && has_audit=1

    if [ "$TABLE" = "finance_ledger_entries" ] && [ "$OP" != "INSERT" ]; then
        record CRITICAL R1 "$file" "$lineno" \
            "台账 append-only：禁止 ${OP} finance_ledger_entries（只能追加红冲行）" "$line"
        return
    fi

    if [ "$kind" = "migration" ]; then
        record MEDIUM R9 "$file" "$lineno" \
            "迁移对 ${TABLE} 执行 ${OP}：确认可重复执行、不覆盖线上资金数据" "$line"
        return
    fi

    if [ "$kind" = "generated" ]; then
        record LOW R10 "$file" "$lineno" \
            "sqlc 生成物中的资金写：修改源查询而非生成物" "$line"
        return
    fi
    if [ "$kind" = "test" ]; then
        SKIPPED_TEST_WRITES=$((SKIPPED_TEST_WRITES + 1))
        record LOW R10 "$file" "$lineno" \
            "测试文件中的资金写：确认与生产路径的锁/事务语义一致" "$line"
        return
    fi

    if [ "$OP" = "UPDATE" ] || [ "$OP" = "DELETE" ]; then
        if [ "$has_lock" -eq 0 ] && [ "$has_tx" -eq 0 ]; then
            record CRITICAL R3 "$file" "$lineno" \
                "资金 ${OP} 既无事务也无行锁/乐观锁：并发下会重复记账或余额漂移" "$line"
        elif [ "$has_lock" -eq 0 ]; then
            record HIGH R4 "$file" "$lineno" \
                "资金 ${OP} 缺少行锁/乐观锁：需 FOR UPDATE 或 version/remaining_cents CAS 守卫" "$line"
        fi
    elif [ "$OP" = "INSERT" ] || [ "$OP" = "REPLACE" ]; then
        if [ "$has_idem" -eq 0 ]; then
            record HIGH R5 "$file" "$lineno" \
                "资金 ${OP} 缺少幂等证据：Idempotency-Key / request_key / 唯一键 / ON DUPLICATE KEY" "$line"
        fi
        if [ "$has_tx" -eq 0 ] && [ "$kind" != "query" ]; then
            record CRITICAL R3 "$file" "$lineno" \
                "资金 ${OP} 未见事务：余额、台账、业务单必须同事务提交" "$line"
        fi
    fi

    if [ "$has_audit" -eq 0 ]; then
        if [ "$kind" = "query" ]; then
            # sqlc 查询文件按契约只放语句，审计由 service 层在同一事务内写入。
            # 这里无法看到调用方，故只给 LOW 提示，不阻断门禁。
            record LOW R6 "$file" "$lineno" \
                "sqlc 写查询未见审计字段：确认 service 层在同事务内写 operator/trace 留痕" "$line"
        else
            record HIGH R6 "$file" "$lineno" \
                "资金 ${OP} 缺少审计证据：确认 operator_id/trace_id 或 audit.Record 由调用方写入" "$line"
        fi
    else
        PASSED_LIST+="$file:$lineno:${OP} ${TABLE}"$'\n'
    fi
}

audit_sql_file() {
    local file="$1" kind lineno=0 in_block=0 line trimmed block
    kind="$(classify_file "$file")"
    while IFS= read -r line || [ -n "$line" ]; do
        lineno=$((lineno + 1))
        if [ "$in_block" -eq 1 ]; then
            case "$line" in *'*/'*) in_block=0 ;; esac
            continue
        fi
        case "$line" in
            *'/*'*'*/'*) ;;
            *'/*'*) in_block=1; continue ;;
        esac
        is_comment_line "$line" && continue
        trimmed="${line#"${line%%[![:space:]]*}"}"

        # R7：任何位置的金额列类型（DDL/注释掉的 DDL 已排除）
        if [[ "$line" =~ $RE_R7 ]]; then
            record CRITICAL R7 "$file" "$lineno" \
                "金额列必须 BIGINT 存「分」（列名 *_cents），禁止 DECIMAL/NUMERIC/FLOAT/DOUBLE" "$trimmed"
        fi

        parse_sql_write "$line" || continue
        CHECKED_WRITES=$((CHECKED_WRITES + 1))

        case "$TABLE" in
            finance_*) ;;
            *)
                # R0：目标表不是 finance_*，但同一语句里出现 finance_*（JOIN/子查询）
                local ref_block
                ref_block="$(sql_statement_block "$file" "$lineno" | grep -vE '^[[:space:]]*(--|#)' || true)"
                if [[ "$ref_block" =~ $RE_FIN ]]; then
                    record MEDIUM R0 "$file" "$lineno" \
                        "写目标为 ${TABLE}，但语句引用 finance_*：确认未间接改动资金表" "$trimmed"
                fi
                continue
                ;;
        esac

        block="$(sql_statement_block "$file" "$lineno")"
        report_common_sql "$file" "$lineno" "$kind" "$block" "$trimmed"
    done < "$file"
}

# ─────────────────────────── Go 审计 ───────────────────────────
audit_go_file() {
    local file="$1" kind lineno=0 line trimmed body low lline
    kind="$(classify_file "$file")"
    while IFS= read -r line || [ -n "$line" ]; do
        lineno=$((lineno + 1))
        trimmed="${line#"${line%%[![:space:]]*}"}"
        case "$trimmed" in //*|'*'*|'*/'*) continue ;; esac

        # 预筛选：绝大多数行与资金无关，先做一次廉价的小写包含判断，
        # 再跑开销大的扩展正则（api.gen.go 有近 3 万行）。
        lline="${line,,}"
        case "$lline" in
            *update*|*insert*|*delete*|*replace*|*sprintf*|*float*|\
            *cents*|*balance*|*frozen*|*available*|*finance_*) ;;
            *) continue ;;
        esac

        # R8：float 金额字段 / 参数
        if [[ "$lline" =~ $RE_R8 ]]; then
            record CRITICAL R8 "$file" "$lineno" \
                "Go 用 float 承载金额：必须 int64（分）" "$trimmed"
        fi

        # R2：动态拼接 SQL 写资金表
        if [[ "$lline" =~ $RE_SQLWRITE ]] && [[ "$lline" =~ $RE_FIN ]] && [[ "$lline" =~ $RE_DYN ]]; then
            record CRITICAL R2 "$file" "$lineno" \
                "动态拼接 SQL 写资金表：目标表与 WHERE 守卫无法静态判定，改用参数化常量 SQL" "$trimmed"
            continue
        fi

        # R11：直接写余额字段
        if [[ "$line" =~ $RE_BALANCE_ASSIGN ]]; then
            body="$(go_enclosing_func "$file" "$lineno")"
            if ! ev_lock "$body"; then
                if [ "$kind" = "test" ]; then
                    record LOW R10 "$file" "$lineno" \
                        "测试中的余额字段赋值：确认替身与真实仓储的锁语义一致" "$trimmed"
                elif [[ "$body" =~ $RE_DELEGATE ]] && ev_lock "$(cat "$file")"; then
                    # 赋值写在传给执行器的闭包里：锁在 addReward 之外的 mutate 里，
                    # 单函数视图看不到。降为 LOW 交人工确认，不误报成 HIGH。
                    record LOW R11 "$file" "$lineno" \
                        "余额赋值位于回调闭包内；同文件的执行器有锁证据，需人工确认委派链" "$trimmed"
                else
                    record HIGH R11 "$file" "$lineno" \
                        "直接给余额字段赋值，且函数内无行锁/CAS 证据：余额只能经受控路径修改" "$trimmed"
                fi
            fi
        fi

        # 内嵌 SQL 写资金表
        if [[ "$lline" =~ $RE_WRITE_LINE ]]; then
            low="${BASH_REMATCH[3]}"
            case "$low" in
                finance_*)
                    OP="$(printf '%s' "${BASH_REMATCH[1]}" | tr '[:lower:]' '[:upper:]')"
                    case "$OP" in
                        insert*)  OP="INSERT" ;;
                        replace*) OP="REPLACE" ;;
                        delete*)  OP="DELETE" ;;
                        update*)  OP="UPDATE" ;;
                    esac
                    TABLE="$low"
                    CHECKED_WRITES=$((CHECKED_WRITES + 1))
                    body="$(go_enclosing_func "$file" "$lineno")"
                    report_common_sql "$file" "$lineno" "$kind" "$body" "$trimmed"
                    ;;
            esac
        fi
    done < "$file"
}

# PHP：取命中行所在方法体（从 `function` 起按花括号计数到闭合）。
# 不能用固定 ±N 行窗口：相邻方法会把 lockForUpdate / Audit::record 算成本方法的证据。
php_enclosing_func() {
    local file="$1" target="$2"
    awk -v target="$target" '
        { buf[NR] = $0 }
        NR <= target && /function[[:space:]]+[A-Za-z_]/ { start = NR }
        END {
            if (start == 0) start = (target > 10 ? target - 10 : 1)
            depth = 0; opened = 0
            for (i = start; i <= NR; i++) {
                print buf[i]
                line = buf[i]
                o = gsub(/\{/, "{", line); c = gsub(/\}/, "}", line)
                depth += o - c
                if (o > 0) opened = 1
                if (opened && depth <= 0 && i >= target) exit
            }
        }
    ' "$file"
}

# ─────────────────────── 旧 PHP（只读，可选）───────────────────────
# 旧系统每条写入都要人工对照「新实现补没补」，因此这里只做粗筛 + 方法体证据检查。
RE_PHP_WRITE='(->update\(|->insert\(|->delete\(|db::table\([^)]*\)->(update|insert|delete)\()'
audit_php_file() {
    local file="$1" lineno=0 line trimmed win op lline
    while IFS= read -r line || [ -n "$line" ]; do
        lineno=$((lineno + 1))
        trimmed="${line#"${line%%[![:space:]]*}"}"
        case "$trimmed" in //*|'*'*|'/*'*) continue ;; esac
        lline="${line,,}"
        case "$lline" in
            *update\(*|*insert\(*|*delete\(*) ;;
            *) continue ;;
        esac
        if [[ "$lline" =~ $RE_PHP_WRITE ]]; then
            win="$(php_enclosing_func "$file" "$lineno")"
            [[ "${win,,}" =~ finance_ ]] || continue
            op="UPDATE"
            [[ "$lline" =~ -\>insert\( ]] && op="INSERT"
            [[ "$lline" =~ -\>delete\( ]] && op="DELETE"
            CHECKED_WRITES=$((CHECKED_WRITES + 1))
            if [[ "${win,,}" =~ finance_ledger_entries ]] && [ "$op" != "INSERT" ]; then
                record CRITICAL R1 "$file" "$lineno" \
                    "旧系统对台账执行 ${op}（append-only 红线；迁移期不得复制该写法）" "$trimmed"
            elif [ "$op" = "UPDATE" ] && ! ev_lock "$win"; then
                record HIGH R4 "$file" "$lineno" \
                    "旧系统资金 UPDATE 未见 lockForUpdate：新实现必须补行锁/CAS" "$trimmed"
            elif [ "$op" = "INSERT" ] && ! ev_idem "$win"; then
                record HIGH R5 "$file" "$lineno" \
                    "旧系统资金 INSERT 未见幂等键：新实现必须补" "$trimmed"
            fi
            if ! ev_audit "$win"; then
                record HIGH R6 "$file" "$lineno" \
                    "旧系统资金写未见审计：新实现必须补 operator/trace 留痕" "$trimmed"
            fi
        fi
    done < "$file"
}

# ─────────────────────────── 文件收集 ───────────────────────────
# 用 -prune 直接剪掉依赖/构建目录，而不是「遍历完再过滤」：
# frontend/node_modules 有十万级文件，-not -path 仍需先 stat 每一个，
# 会让门禁脚本从秒级退化到分钟级。
FIND_PRUNE=(-name node_modules -o -name .git -o -name vendor -o -name dist
            -o -name bin -o -name .tmpmig -o -name coverage -o -name frontend)

collect_files() {
    local root="$1" f
    SQL_FILES_LIST=""
    GO_FILES_LIST=""
    PHP_FILES_LIST=""
    while IFS= read -r f; do
        [ -n "$f" ] || continue
        path_allowed "$f" || continue
        SQL_FILES_LIST+="$f"$'\n'
    done < <(find "$root" \( -type d \( "${FIND_PRUNE[@]}" \) -prune \) -o \
        -type f -name '*.sql' -print 2>/dev/null | sort)
    while IFS= read -r f; do
        [ -n "$f" ] || continue
        path_allowed "$f" || continue
        GO_FILES_LIST+="$f"$'\n'
    done < <(find "$root" \( -type d \( "${FIND_PRUNE[@]}" \) -prune \) -o \
        -type f -name '*.go' -print 2>/dev/null | sort)
    if [ "$LEGACY" -eq 1 ]; then
        local candidate
        candidate="$(cd "$root/.." 2>/dev/null && pwd)/backend/app"
        if [ -d "$candidate" ]; then
            LEGACY_ROOT="$candidate"
            while IFS= read -r f; do
                [ -n "$f" ] || continue
                PHP_FILES_LIST+="$f"$'\n'
            done < <(find "$candidate" \( -type d -name vendor -prune \) -o \
                -type f -name '*.php' -print 2>/dev/null | sort)
        fi
    fi
}

scan_all() {
    local f
    collect_files "$SCAN_ROOT"
    if [ -n "$SQL_FILES_LIST" ]; then
        while IFS= read -r f; do
            [ -n "$f" ] || continue
            SQL_FILES=$((SQL_FILES + 1))
            audit_sql_file "$f"
        done <<< "$SQL_FILES_LIST"
    fi
    if [ -n "$GO_FILES_LIST" ]; then
        while IFS= read -r f; do
            [ -n "$f" ] || continue
            GO_FILES=$((GO_FILES + 1))
            audit_go_file "$f"
        done <<< "$GO_FILES_LIST"
    fi
    if [ -n "$PHP_FILES_LIST" ]; then
        while IFS= read -r f; do
            [ -n "$f" ] || continue
            PHP_FILES=$((PHP_FILES + 1))
            audit_php_file "$f"
        done <<< "$PHP_FILES_LIST"
    fi
}

# ─────────────────────────── 报告输出 ───────────────────────────
build_sorted() {
    local out="$1" i
    : > "$out"
    for ((i = 0; i < FINDING_COUNT; i++)); do
        printf '%d\t%s\t%s\t%s\t%s\t%s\t%s\n' \
            "$(severity_rank "${FINDING_SEV[$i]}")" \
            "${FINDING_SEV[$i]}" "${FINDING_RULE[$i]}" \
            "${FINDING_FILE[$i]#"$SCAN_ROOT"/}" "${FINDING_LINE[$i]}" \
            "${FINDING_MSG[$i]}" "${FINDING_EVIDENCE[$i]}" >> "$out"
    done
    if [ -s "$out" ]; then
        sort -t $'\t' -k1,1nr -k4,4 -k5,5n "$out" -o "$out"
    fi
}

json_escape() {
    local s="$1"
    s="${s//\\/\\\\}"
    s="${s//\"/\\\"}"
    s="${s//$'\t'/\\t}"
    s="${s//$'\r'/}"
    s="${s//$'\n'/\\n}"
    printf '%s' "$s"
}

print_text() {
    local sorted="$1" i rank sev rule file line msg evid
    local c_crit=0 c_high=0 c_med=0 c_low=0
    for ((i = 0; i < FINDING_COUNT; i++)); do
        case "${FINDING_SEV[$i]}" in
            CRITICAL) c_crit=$((c_crit + 1)) ;;
            HIGH)     c_high=$((c_high + 1)) ;;
            MEDIUM)   c_med=$((c_med + 1)) ;;
            *)        c_low=$((c_low + 1)) ;;
        esac
    done

    printf '%s\n' "${C_BOLD}── 资金写路径静态审计 ──${C_RESET}"
    printf '根目录 : %s\n' "$SCAN_ROOT"
    printf '扫描   : SQL %d 个 / Go %d 个 / PHP %d 个；识别资金写 %d 处\n' \
        "$SQL_FILES" "$GO_FILES" "$PHP_FILES" "$CHECKED_WRITES"
    if [ "$SKIPPED_TEST_WRITES" -gt 0 ]; then
        printf '        其中测试文件 %d 处（按 R10 提示，不要求修复）\n' "$SKIPPED_TEST_WRITES"
    fi
    printf '可疑项 : %d（CRITICAL %d / HIGH %d / MEDIUM %d / LOW %d）\n\n' \
        "$FINDING_COUNT" "$c_crit" "$c_high" "$c_med" "$c_low"

    if [ "$FINDING_COUNT" -eq 0 ]; then
        printf '%s无达到阈值的可疑项。%s\n' "${C_CYN}" "${C_RESET}"
    else
        while IFS=$'\t' read -r rank sev rule file line msg evid; do
            case "$sev" in
                CRITICAL) color="$C_RED" ;;
                HIGH)     color="$C_YEL" ;;
                MEDIUM)   color="$C_CYN" ;;
                *)        color="$C_DIM" ;;
            esac
            printf '%s[%s]%s %s %s:%s\n' "$color" "$sev" "$C_RESET" "$rule" "$file" "$line"
            printf '    %s\n' "$msg"
            if [ -n "$evid" ]; then
                printf '    %s%s%s\n' "$C_DIM" "$evid" "$C_RESET"
            fi
        done < "$sorted"
    fi

    if [ "$SHOW_ALL" -eq 1 ] && [ -n "${PASSED_LIST:-}" ]; then
        printf '\n%s检查通过的资金写（有锁/事务/幂等/审计证据）%s\n' "$C_BOLD" "$C_RESET"
        printf '%s\n' "$PASSED_LIST" | sed '/^$/d' | sort -u | sed 's/^/  /'
    fi
}

print_json() {
    local sorted="$1" i first=1 sev rule file line msg evid
    local c_crit=0 c_high=0 c_med=0 c_low=0
    for ((i = 0; i < FINDING_COUNT; i++)); do
        case "${FINDING_SEV[$i]}" in
            CRITICAL) c_crit=$((c_crit + 1)) ;;
            HIGH)     c_high=$((c_high + 1)) ;;
            MEDIUM)   c_med=$((c_med + 1)) ;;
            *)        c_low=$((c_low + 1)) ;;
        esac
    done
    printf '{\n'
    printf '  "tool": "audit-money-ops.sh",\n'
    printf '  "root": "%s",\n' "$(json_escape "$SCAN_ROOT")"
    printf '  "scanned": {"sql_files": %d, "go_files": %d, "php_files": %d, "finance_writes": %d},\n' \
        "$SQL_FILES" "$GO_FILES" "$PHP_FILES" "$CHECKED_WRITES"
    printf '  "summary": {"total": %d, "critical": %d, "high": %d, "medium": %d, "low": %d},\n' \
        "$FINDING_COUNT" "$c_crit" "$c_high" "$c_med" "$c_low"
    printf '  "findings": [\n'
    while IFS=$'\t' read -r rank sev rule file line msg evid; do
        [ -n "${sev:-}" ] || continue
        if [ "$first" -eq 0 ]; then printf ',\n'; fi
        first=0
        printf '    {"severity": "%s", "rule": "%s", "file": "%s", "line": %s, "message": "%s", "evidence": "%s"}' \
            "$(json_escape "$sev")" "$(json_escape "$rule")" "$(json_escape "$file")" \
            "$line" "$(json_escape "$msg")" "$(json_escape "$evid")"
    done < "$sorted"
    printf '\n  ]\n}\n'
}

# ─────────────────────────── 自检夹具 ───────────────────────────
self_test() {
    local tmp rc=0
    tmp="$(mktemp -d "${TMPDIR:-/tmp}/audit-money-ops.XXXXXX")"
    # shellcheck disable=SC2064
    trap "rm -rf '$tmp'" EXIT
    mkdir -p "$tmp/db/queries" "$tmp/db/migrations" "$tmp/internal/x"

    cat > "$tmp/db/queries/good.sql" <<'FIX'
-- tx: InTx 包裹；Idempotency-Key 必填；audit.Record 同事务
UPDATE finance_accounts
SET available_cents = ?, version = version + 1
WHERE user_id = ? AND currency = ? AND version = ?;
FIX
    cat > "$tmp/db/queries/bad_ledger.sql" <<'FIX'
UPDATE finance_ledger_entries SET change_cents = 1 WHERE id = 1;
FIX
    cat > "$tmp/db/queries/bad_update.sql" <<'FIX'
UPDATE finance_accounts SET available_cents = available_cents - 100 WHERE user_id = 1;
FIX
    cat > "$tmp/db/migrations/000099_bad.up.sql" <<'FIX'
CREATE TABLE demo_money (
  amount DECIMAL(12,2) NOT NULL
);
FIX
    cat > "$tmp/internal/x/bad.go" <<'FIX'
package x

type wallet struct {
	Amount float64
}

func (w *wallet) bump() {
	w.AvailableCents = 100
}
FIX
    cat > "$tmp/internal/x/good.go" <<'FIX'
package x

func (s *Svc) move(ctx context.Context) error {
	return s.repo.InTx(ctx, func(txCtx context.Context) error {
		acc, err := s.repo.GetForUpdate(txCtx, 1)
		if err != nil {
			return err
		}
		acc.AvailableCents -= 100
		return s.repo.UpdateWithVersion(txCtx, acc)
	})
}
FIX

    SCAN_ROOT="$tmp"
    reset_findings
    scan_all

    assert_rule() {
        local rule="$1" file_suffix="$2" i hit=0
        for ((i = 0; i < FINDING_COUNT; i++)); do
            if [ "${FINDING_RULE[$i]}" = "$rule" ] && [[ "${FINDING_FILE[$i]}" == *"$file_suffix" ]]; then
                hit=1
            fi
        done
        if [ "$hit" -eq 1 ]; then
            printf '  PASS  %s @ %s\n' "$rule" "$file_suffix"
        else
            printf '  FAIL  %s @ %s（未命中）\n' "$rule" "$file_suffix"
            rc=1
        fi
    }
    assert_clean() {
        local file_suffix="$1" i
        for ((i = 0; i < FINDING_COUNT; i++)); do
            if [[ "${FINDING_FILE[$i]}" == *"$file_suffix" ]]; then
                printf '  FAIL  %s 不应报 %s:%s\n' "$file_suffix" "${FINDING_RULE[$i]}" "${FINDING_LINE[$i]}"
                rc=1
                return
            fi
        done
        printf '  PASS  %s 无告警\n' "$file_suffix"
    }

    printf '自检夹具：\n'
    assert_rule R1 bad_ledger.sql
    assert_rule R3 bad_update.sql
    assert_rule R7 000099_bad.up.sql
    assert_rule R8 bad.go
    assert_rule R11 bad.go
    assert_clean good.sql
    assert_clean good.go

    if [ "$rc" -eq 0 ]; then
        printf '自检结果：PASS\n'
    else
        printf '自检结果：FAIL\n'
    fi
    exit "$rc"
}

# ─────────────────────────── 主流程 ───────────────────────────
if [ "$SELF_TEST" -eq 1 ]; then
    self_test
fi

reset_findings
scan_all

TMP_SORTED="$(mktemp "${TMPDIR:-/tmp}/audit-money-ops.out.XXXXXX")"
trap 'rm -f "$TMP_SORTED"' EXIT
build_sorted "$TMP_SORTED"

if [ "$FORMAT" = "json" ]; then
    print_json "$TMP_SORTED"
else
    print_text "$TMP_SORTED"
fi

# 退出码：任一可疑项的严重性 >= 阈值即失败。
max_rank=-1
for i in "${!FINDING_SEV[@]}"; do
    r="$(severity_rank "${FINDING_SEV[$i]}")"
    if (( r > max_rank )); then
        max_rank="$r"
    fi
done
if (( max_rank >= FAIL_ON_RANK )); then
    exit 1
fi
exit 0
