// `etl data` 子命令：老库 → 新库的数据迁移。
//
// # 为什么与 `migrate` 分开
//
// `migrate` 只改 schema（幂等、可回滚、不碰业务数据）；`data` 搬业务数据
// （幂等写入、不可回滚、必须对账）。混在一个子命令里会让「我以为只是跑个迁移」
// 变成「把生产数据搬了」——这是两件风险等级完全不同的事。
//
// # 连接
//
// 需要两个库：老库与目标库。目标库沿用 `DB_*`（与 api/etl migrate 同一套）；
// 老库用 `LEGACY_DB_*`。两者都必填——**不能默认老库等于新库**，
// 那会变成「自己迁给自己」，而行数对账还会通过（因为就是同一份数据）。
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"caiwu/reconstruction/cmd/etl/migrate"
	"caiwu/reconstruction/internal/platform/config"
)

// legacyDBConfig 是老库连接配置。
type legacyDBConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	Name     string
}

// loadLegacyDB 从环境变量读老库配置。
func loadLegacyDB() (*legacyDBConfig, error) {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	cfg := &legacyDBConfig{
		Host:     get("LEGACY_DB_HOST"),
		User:     get("LEGACY_DB_USER"),
		Name:     get("LEGACY_DB_NAME"),
		Password: os.Getenv("LEGACY_DB_PASSWORD"),
	}
	if cfg.Host == "" || cfg.User == "" || cfg.Name == "" {
		return nil, errors.New(
			"老库连接未配置：需要 LEGACY_DB_HOST / LEGACY_DB_USER / LEGACY_DB_NAME（以及 LEGACY_DB_PASSWORD）")
	}
	port := 3306
	if p := get("LEGACY_DB_PORT"); p != "" {
		if _, err := fmt.Sscanf(p, "%d", &port); err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("LEGACY_DB_PORT 非法: %q", p)
		}
	}
	cfg.Port = port
	return cfg, nil
}

// dsn 拼出老库 DSN。
//
// 用 `parseTime=true&loc=UTC`：时间列由驱动解析为 time.Time，再由
// `migrate.LegacyTime` 按 +08:00 解释。**这里必须是 UTC**——
// 若驱动就按本地时区解析，LegacyTime 再转一次会双重偏移。
func (c *legacyDBConfig) dsn() string {
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true&loc=UTC&charset=utf8mb4&multiStatements=false",
		c.User, c.Password, c.Host, c.Port, c.Name)
}

// runData 执行 `etl data` 子命令。
func runData(args []string) int {
	dryRun := hasFlag(args, "--dry-run")
	confirm := hasFlag(args, "--yes")
	batch := 0
	if v := flagValue(args, "--batch", ""); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &batch); err != nil || batch <= 0 {
			fmt.Fprintf(os.Stderr, "--batch 必须是正整数: %q\n", v)
			return exitUsage
		}
	}

	// 数据迁移不可回滚：必须显式 --yes（与 down 同口径）。
	if !confirm {
		fmt.Fprintln(os.Stderr, "data 会写入目标库，必须显式传 --yes")
		return exitUsage
	}

	legacyCfg, err := loadLegacyDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return exitConfig
	}
	targetCfg, err := config.LoadFor(config.RoleETL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "目标库配置无效: %v\n", err)
		return exitConfig
	}

	ctx := context.Background()
	legacyDB, err := sql.Open("mysql", legacyCfg.dsn())
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开老库连接失败: %v\n", err)
		return exitConnect
	}
	defer func() { _ = legacyDB.Close() }()
	if perr := legacyDB.PingContext(ctx); perr != nil {
		fmt.Fprintf(os.Stderr, "连接老库失败: %v\n", perr)
		return exitConnect
	}

	targetDB, err := sql.Open("mysql", targetCfg.DB.DSN())
	if err != nil {
		fmt.Fprintf(os.Stderr, "打开目标库连接失败: %v\n", err)
		return exitConnect
	}
	defer func() { _ = targetDB.Close() }()
	if perr := targetDB.PingContext(ctx); perr != nil {
		fmt.Fprintf(os.Stderr, "连接目标库失败: %v\n", perr)
		return exitConnect
	}

	// **顺序即依赖顺序**：被引用的表在前。
	//   roles → admin_users → admin_user_roles → admin_login_logs
	//   users → identity 其余 → finance → billing
	tables := []migrate.Table{
		migrate.RolesTable{},
		migrate.AdminUsersTable{},
		migrate.AdminUserRolesTable{},
		migrate.AdminLoginLogsTable{},

		migrate.UsersTable{},
		migrate.APIKeysTable{},

		migrate.FinanceAccountsTable{},
		migrate.FinanceLedgerTable{},

		migrate.BillingInvoicesTable{},
		migrate.BillingInvoiceItemsTable{},
		migrate.BillingOrdersTable{},
		migrate.BillingPaymentsTable{},
		migrate.BillingRechargeRecordsTable{},

		migrate.ProductTypesTable{},
		migrate.ProductsTable{},
		migrate.ServicesTable{},

		migrate.ContentCategoriesTable{},
		migrate.ContentArticlesTable{},
		migrate.TicketsTable{},
		migrate.TicketRepliesTable{},

		migrate.ReferralRewardsTable{},
		migrate.ReferralWithdrawalsTable{},
		migrate.ReferralAccountLogsTable{},

		migrate.SmsAccountsTable{},
		migrate.SmsSignaturesTable{},
		migrate.SmsMessagesTable{},
		migrate.SmsPricingRulesTable{},
	}
	// 有列名/量纲差异但映射确定的表。
	tables = append(tables,
		migrate.AccountTransactionsTable{},
		migrate.FinanceConsumptionsTable{},
		migrate.FinanceFundingLotsTable{},
		migrate.PaymentCallbacksTable{},
		migrate.GatewayLogsTable{},
		migrate.ActivityLogsTable{},
		migrate.CouponsTable{},
		migrate.CouponCampaignsTable{},
		migrate.UserCouponsTable{},
	)
	// 结构变化较大、但映射确定的表。
	tables = append(tables,
		migrate.UserAccountsTable{},
		migrate.MemberLevelGroupDiscountsTable{},
		migrate.FinanceRefundsTable{},
		migrate.FinanceRefundAllocationsTable{},
	)

	// 同构表（列名一一对应、金额已是分）：用声明式清单批量落地。
	tables = append(tables, migrate.SMSUniformTables()...)
	tables = append(tables, migrate.PlatformUniformTables()...)

	if dryRun {
		fmt.Printf("dry-run：将迁移 %d 张表（%s），不写入\n", len(tables), tableNames(tables))
		return exitOK
	}

	started := time.Now()
	slog.Info("数据迁移开始", slog.Int("tables", len(tables)), slog.Int("batch", batch))
	err = migrate.Run(ctx, legacyDB, targetDB, tables, migrate.Options{
		BatchSize: batch,
		OnProgress: func(table string, afterID uint64, rows int) {
			fmt.Printf("  %s: id<%d 已处理 %d 行\n", table, afterID, rows)
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "数据迁移失败: %v\n", err)
		return exitMigrateFail
	}
	fmt.Printf("数据迁移完成，耗时 %s；对账通过\n", time.Since(started).Round(time.Second))
	return exitOK
}

// tableNames 用于日志。
func tableNames(tables []migrate.Table) string {
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		names = append(names, t.Name())
	}
	return strings.Join(names, ", ")
}
