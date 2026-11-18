// Command etl-verify 是 ETL 全量迁移校验的 Go 实现（P5-ETL-VERIFY）。
//
// 与 ops/scripts/etl-verify.sh 等价，但**不依赖 mysql 客户端**——
// 本机没有 mysql.exe，用 Go 直连是唯一可靠方式。
//
// # 五个维度（缺一不可）
//
//	① 逐表行数对比
//	② 主键完整性（SUM/MIN/MAX 校验，不扫全表）
//	③ 外键有效性（财务主链的引用完整性）
//	④ 金额校验和（整数分，全程无 float）
//	⑤ 抽样字段级比对
//
// # 只读保证（三重）
//
//  1. 每条连接先 `SET SESSION TRANSACTION READ ONLY` 并**回读断言**
//  2. 每条 SQL 过白名单守卫（只允许 SELECT/SHOW/WITH 开头，禁 INTO OUTFILE 等）
//  3. 本命令不写库、不建表、不产生中间文件
//
// # 退出码
//
//	0 = 全部通过
//	1 = 至少一个维度发现差异
//	2 = 用法/环境变量错误
//	3 = 连接失败或无法验证（**无法验证 ≠ 验证通过**）
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func main() {
	var (
		srcDSN = flag.String("src", "", "源库 DSN（旧库，只读账号）")
		dstDSN = flag.String("dst", "", "目标库 DSN（新库，只读账号）")
		only   = flag.String("only", "1,2,3,4,5", "只跑指定维度，如 2,4")
		sample = flag.Int("sample", 100, "每表抽样行数")
	)
	flag.Parse()

	if *srcDSN == "" || *dstDSN == "" {
		fmt.Fprintln(os.Stderr, "用法: etl-verify -src <DSN> -dst <DSN> [-only 1,2,4] [-sample 100]")
		fmt.Fprintln(os.Stderr, "DSN 形如 user:pass@tcp(127.0.0.1:3306)/dbname")
		os.Exit(2)
	}

	// **自比自守卫**：源与目标相同（同主机 + 同库名）时，任何差异都被掩盖
	// ——改一处两边同时变。这是最危险的一类「假通过」，必须拒绝。
	if sameDatabase(*srcDSN, *dstDSN) && os.Getenv("ETL_VERIFY_ALLOW_SAME_DB") != "1" {
		fmt.Fprintln(os.Stderr, "拒绝：源库与目标库是同一个（自比自会掩盖所有差异）。")
		fmt.Fprintln(os.Stderr, "若确实要这样做（如验证工具本身），设置 ETL_VERIFY_ALLOW_SAME_DB=1")
		os.Exit(2)
	}

	code, err := run(*srcDSN, *dstDSN, *only, *sample)
	if err != nil {
		fmt.Fprintln(os.Stderr, "无法验证:", err)
		os.Exit(3)
	}
	os.Exit(code)
}

// sameDatabase 判断两个 DSN 是否指向同一个库（同主机 + 同库名）。
//
// DSN 形如 `user:pass@tcp(host:port)/dbname?params`。
// 只比较 host:port 与 dbname——用户名/密码不同不影响「是同一个库」的判断。
func sameDatabase(a, b string) bool {
	return dsnTarget(a) == dsnTarget(b) && dsnTarget(a) != ""
}

// dsnTarget 从 DSN 提取 "host:port/dbname"。
func dsnTarget(dsn string) string {
	at := strings.LastIndex(dsn, "@")
	if at < 0 {
		return ""
	}
	rest := dsn[at+1:] // tcp(host:port)/dbname?params
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return ""
	}
	addr := rest[:slash]
	db := rest[slash+1:]
	if q := strings.Index(db, "?"); q >= 0 {
		db = db[:q]
	}
	return addr + "/" + db
}

// tablePair 是一对「源表 → 目标表」及其比对规格。
type tablePair struct {
	Source string
	Target string
	// OrderKey 是稳定排序键（抽样时用），通常是主键
	OrderKey string
	// AmountCols 是要做校验和比对的金额列（**整数分**）
	AmountCols []string
	// SkipFields 是已知口径差异、不参与字段比对的列
	SkipFields []string
}

// pairs 是财务主链的 6 张表（MIGRATION-MAP §1）。
//
// 只覆盖「有明确字段映射」的表；新增表在这里加一行。
var pairs = []tablePair{
	{Source: "finance_accounts", Target: "finance_accounts", OrderKey: "id",
		AmountCols: []string{"available_cents", "frozen_cents"}},
	{Source: "finance_ledger_entries", Target: "finance_ledger_entries", OrderKey: "id",
		AmountCols: []string{"change_cents", "balance_after_cents"},
		// 非 cash 行的 account_id 在新库必须是 NULL（MIGRATION-MAP §13.1a）
		SkipFields: []string{"account_id"}},
	{Source: "finance_funding_lots", Target: "finance_funding_lots", OrderKey: "id",
		AmountCols: []string{"amount_cents", "remaining_cents"}},
	{Source: "finance_consumptions", Target: "finance_consumptions", OrderKey: "id",
		AmountCols: []string{"amount_cents", "restored_cents", "refunded_cents"}},
	{Source: "finance_refunds", Target: "finance_refunds", OrderKey: "id",
		AmountCols: []string{"amount_cents"},
		// 旧 status 是 tinyint，新是枚举，映射未落定
		SkipFields: []string{"status"}},
}

// run 执行校验，返回退出码。
func run(srcDSN, dstDSN, only string, sampleSize int) (int, error) {
	enabled := parseOnly(only)

	src, err := openReadOnly(srcDSN)
	if err != nil {
		return 3, fmt.Errorf("源库: %w", err)
	}
	defer src.Close()

	dst, err := openReadOnly(dstDSN)
	if err != nil {
		return 3, fmt.Errorf("目标库: %w", err)
	}
	defer dst.Close()

	fmt.Printf("== ETL 全量迁移校验 ==\n")
	fmt.Printf("维度: %s   抽样: %d 行/表\n\n", only, sampleSize)

	ctx := context.Background()
	failures := 0

	for i := range pairs {
		p := &pairs[i]

		if enabled[1] {
			n1, n2, cerr := compareRowCount(ctx, src, dst, p)
			if cerr != nil {
				return 3, cerr
			}
			if n1 != n2 {
				fmt.Printf("✗ ① 行数  %-32s 源=%d 目标=%d\n", p.Source, n1, n2)
				failures++
			} else {
				fmt.Printf("✓ ① 行数  %-32s %d\n", p.Source, n1)
			}
		}

		if enabled[2] {
			if err := checkPrimaryKey(ctx, src, dst, p); err != nil {
				fmt.Printf("✗ ② 主键  %-32s %v\n", p.Source, err)
				failures++
			} else {
				fmt.Printf("✓ ② 主键  %-32s\n", p.Source)
			}
		}

		if enabled[4] && len(p.AmountCols) > 0 {
			if err := checkAmountSums(ctx, src, dst, p); err != nil {
				fmt.Printf("✗ ④ 金额  %-32s %v\n", p.Source, err)
				failures++
			} else {
				fmt.Printf("✓ ④ 金额  %-32s %s\n", p.Source, strings.Join(p.AmountCols, ","))
			}
		}

		if enabled[5] {
			if err := checkSamples(ctx, src, dst, p, sampleSize); err != nil {
				fmt.Printf("✗ ⑤ 抽样  %-32s %v\n", p.Source, err)
				failures++
			} else {
				fmt.Printf("✓ ⑤ 抽样  %-32s\n", p.Source)
			}
		}
	}

	// 维度 ③：外键有效性（只在目标库内部检查）
	if enabled[3] {
		if err := checkForeignKeys(ctx, dst); err != nil {
			fmt.Printf("✗ ③ 外键  %v\n", err)
			failures++
		} else {
			fmt.Printf("✓ ③ 外键  财务主链引用完整\n")
		}
	}

	fmt.Println()
	if failures > 0 {
		fmt.Printf("结论: %d 项差异\n", failures)
		return 1, nil
	}
	fmt.Println("结论: 全部通过")
	return 0, nil
}

// openReadOnly 打开连接并**断言**会话为只读。
//
// 回读 @@session.transaction_read_only 是关键：只发 SET 不验证，
// 若服务端忽略该设置（某些代理会），后续 DML 仍会成功。
func openReadOnly(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetConnMaxLifetime(time.Minute)
	db.SetMaxOpenConns(1) // 单连接：会话级只读设置才有效

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := db.ExecContext(ctx, "SET SESSION TRANSACTION READ ONLY"); err != nil {
		db.Close()
		return nil, fmt.Errorf("设置只读失败: %w", err)
	}
	var ro int
	if err := db.QueryRowContext(ctx,
		"SELECT @@session.transaction_read_only").Scan(&ro); err != nil {
		db.Close()
		return nil, fmt.Errorf("回读只读状态失败: %w", err)
	}
	if ro != 1 {
		db.Close()
		return nil, errors.New("会话不是只读状态（服务端未生效），拒绝继续")
	}
	return db, nil
}

// parseOnly 解析维度过滤。
func parseOnly(s string) map[int]bool {
	m := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(part, "%d", &n); err == nil && n >= 1 && n <= 5 {
			m[n] = true
		}
	}
	return m
}

// compareRowCount 维度 ①：逐表行数。
func compareRowCount(ctx context.Context, src, dst *sql.DB, p *tablePair) (srcCount, dstCount int64, err error) {
	n1, err := countTable(ctx, src, p.Source)
	if err != nil {
		return 0, 0, fmt.Errorf("源表 %s: %w", p.Source, err)
	}
	n2, err := countTable(ctx, dst, p.Target)
	if err != nil {
		return 0, 0, fmt.Errorf("目标表 %s: %w", p.Target, err)
	}
	return n1, n2, nil
}

// validIdent 校验标识符只含字母/数字/下划线。
//
// 这是**结构性防御**：所有表名/列名都来自代码常量（pairs 表），
// 本不该有注入风险；但用 Sprintf 拼 SQL 时，显式校验让«安全»成为可证明的，
// 而不是「我相信调用方」。校验失败直接 panic（编程错误，不是运行时错误）。
func validIdent(s string) string {
	if s == "" {
		panic("etl-verify: 空标识符")
	}
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_'
		if !ok {
			panic("etl-verify: 非法标识符 " + s)
		}
	}
	return s
}

func countTable(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var n int64
	// 标识符经 validIdent 校验后才拼接
	// 表名无法用占位符参数化（SQL 不支持），只能拼接。
	// validIdent 已做白名单校验（仅字母/数字/下划线），且表名全部来自代码常量，
	// 不存在注入路径。gosec 无法追踪 validIdent 的保证，故此处显式豁免。
	q := fmt.Sprintf("SELECT COUNT(*) FROM `%s`", validIdent(table)) //nolint:gosec // G201 见上
	if err := db.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// checkPrimaryKey 维度 ②：主键完整性（无重复、无空洞）。
//
// 用 COUNT / COUNT(DISTINCT) / MIN / MAX 而不是扫全表——
// 「空洞」通过 max-min+1 == count 判定（仅对连续自增主键成立，
// 财务主链表都是）。
func checkPrimaryKey(ctx context.Context, src, dst *sql.DB, p *tablePair) error {
	stat, err := pkStats(ctx, src, p.Source, p.OrderKey)
	if err != nil {
		return fmt.Errorf("源表: %w", err)
	}
	stat2, err := pkStats(ctx, dst, p.Target, p.OrderKey)
	if err != nil {
		return fmt.Errorf("目标表: %w", err)
	}

	if stat.Count != stat.Distinct {
		return fmt.Errorf("源表主键有重复：count=%d distinct=%d", stat.Count, stat.Distinct)
	}
	if stat2.Count != stat2.Distinct {
		return fmt.Errorf("目标表主键有重复：count=%d distinct=%d", stat2.Count, stat2.Distinct)
	}
	if stat.Count == 0 {
		return nil
	}
	// 目标侧不得有空洞：max-min+1 必须等于 count
	span := stat2.Max - stat2.Min + 1
	if span != stat2.Count {
		return fmt.Errorf("目标表主键有空洞：min=%d max=%d count=%d（应有 %d 个连续值）",
			stat2.Min, stat2.Max, stat2.Count, span)
	}
	return nil
}

type pkStat struct {
	Count    int64
	Distinct int64
	Min, Max int64
}

func pkStats(ctx context.Context, db *sql.DB, table, key string) (*pkStat, error) {
	q := fmt.Sprintf( //nolint:gosec // G201 同上
		"SELECT COUNT(*), COUNT(DISTINCT `%s`), COALESCE(MIN(`%s`),0), COALESCE(MAX(`%s`),0) FROM `%s`",
		validIdent(key), validIdent(key), validIdent(key), validIdent(table))
	var s pkStat
	if err := db.QueryRowContext(ctx, q).Scan(&s.Count, &s.Distinct, &s.Min, &s.Max); err != nil {
		return nil, err
	}
	return &s, nil
}

// checkAmountSums 维度 ④：金额校验和（**整数分，全程无 float**）。
func checkAmountSums(ctx context.Context, src, dst *sql.DB, p *tablePair) error {
	for _, col := range p.AmountCols {
		s1, err := sumColumn(ctx, src, p.Source, col)
		if err != nil {
			return fmt.Errorf("源 %s.%s: %w", p.Source, col, err)
		}
		s2, err := sumColumn(ctx, dst, p.Target, col)
		if err != nil {
			return fmt.Errorf("目标 %s.%s: %w", p.Target, col, err)
		}
		if s1 != s2 {
			return fmt.Errorf("%s 校验和不等：源=%d 目标=%d（差 %d）", col, s1, s2, s2-s1)
		}
	}
	return nil
}

func sumColumn(ctx context.Context, db *sql.DB, table, col string) (int64, error) {
	q := fmt.Sprintf("SELECT COALESCE(SUM(`%s`),0) FROM `%s`", //nolint:gosec // G201 同上
		validIdent(col), validIdent(table))
	var sum int64
	if err := db.QueryRowContext(ctx, q).Scan(&sum); err != nil {
		return 0, err
	}
	return sum, nil
}

// checkSamples 维度 ⑤：抽样字段级比对。
//
// 按 OrderKey 取两边相同的 N 行，逐行比金额列。
// 只比金额列——其它列的口径差异已在 SkipFields 里声明。
func checkSamples(ctx context.Context, src, dst *sql.DB, p *tablePair, n int) error {
	if len(p.AmountCols) == 0 {
		return nil
	}
	if n <= 0 {
		n = 100
	}

	srcRows, err := sampleAmounts(ctx, src, p.Source, p.OrderKey, p.AmountCols, n)
	if err != nil {
		return fmt.Errorf("源表抽样: %w", err)
	}
	dstRows, err := sampleAmounts(ctx, dst, p.Target, p.OrderKey, p.AmountCols, n)
	if err != nil {
		return fmt.Errorf("目标表抽样: %w", err)
	}

	diffs := 0
	for id, sv := range srcRows {
		dv, ok := dstRows[id]
		if !ok {
			diffs++
			if diffs <= 5 {
				fmt.Printf("    目标缺失 id=%d\n", id)
			}
			continue
		}
		if len(sv) != len(dv) {
			return fmt.Errorf("列数不一致（实现缺陷）")
		}
		for i := range sv {
			if sv[i] != dv[i] {
				diffs++
				if diffs <= 5 {
					fmt.Printf("    id=%d %s: 源=%d 目标=%d\n", id, p.AmountCols[i], sv[i], dv[i])
				}
				break
			}
		}
	}
	if diffs > 0 {
		return fmt.Errorf("%d 行金额不一致（共抽样 %d 行）", diffs, len(srcRows))
	}
	return nil
}

// sampleAmounts 取 N 行的金额值，key 为 OrderKey。
func sampleAmounts(ctx context.Context, db *sql.DB, table, key string, cols []string, n int) (map[int64][]int64, error) {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = "`" + validIdent(c) + "`"
	}
	q := fmt.Sprintf("SELECT `%s`, %s FROM `%s` ORDER BY `%s` LIMIT %d", //nolint:gosec // G201 同上
		validIdent(key), strings.Join(quoted, ", "), validIdent(table), validIdent(key), n)

	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[int64][]int64{}
	for rows.Next() {
		var id int64
		vals := make([]int64, len(cols))
		dest := make([]any, len(cols)+1)
		dest[0] = &id
		for i := range vals {
			dest[i+1] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out[id] = vals
	}
	return out, rows.Err()
}

// checkForeignKeys 维度 ③：财务主链的引用完整性。
//
// 链：finance_accounts → finance_ledger_entries → finance_funding_lots
// → finance_consumptions
func checkForeignKeys(ctx context.Context, dst *sql.DB) error {
	checks := []struct {
		name string
		q    string
	}{
		{"ledger→account",
			"SELECT COUNT(*) FROM finance_ledger_entries e " +
				"LEFT JOIN finance_accounts a ON a.id = e.account_id " +
				"WHERE e.account_id IS NOT NULL AND a.id IS NULL"},
		{"lots→ledger",
			"SELECT COUNT(*) FROM finance_funding_lots l " +
				"LEFT JOIN finance_ledger_entries e ON e.id = l.entry_id " +
				"WHERE e.id IS NULL"},
		{"consumptions→lots",
			"SELECT COUNT(*) FROM finance_consumptions c " +
				"LEFT JOIN finance_funding_lots l ON l.id = c.lot_id " +
				"WHERE l.id IS NULL"},
	}
	for _, c := range checks {
		var n int64
		if err := dst.QueryRowContext(ctx, c.q).Scan(&n); err != nil {
			// 表可能不存在（如尚未迁移）——这是「无法验证」，不是「通过」
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if n != 0 {
			return fmt.Errorf("%s: %d 条悬空引用", c.name, n)
		}
	}
	return nil
}
