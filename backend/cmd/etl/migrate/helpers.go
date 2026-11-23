// 表实现共用的辅助：游标、对账、转换小工具。
//
// 集中在这里是为了让每张新表的实现只有「读 → 转 → 写」三段，
// 而分批/对账的错误处理与口径不会各写一遍。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// maxIDOf 返回老库某表的 MAX(id)；空表返回 0。
func maxIDOf(ctx context.Context, legacy *sql.DB, table string) (uint64, error) {
	var maxID sql.NullInt64
	// table 只来自代码常量（各表实现的 Name），不含用户输入；
	// 反引号包裹以兼容保留字。
	q := "SELECT MAX(id) FROM `" + table + "`"
	if err := legacy.QueryRowContext(ctx, q).Scan(&maxID); err != nil {
		return 0, fmt.Errorf("读取 %s 最大 id 失败: %w", table, err)
	}
	if !maxID.Valid {
		return 0, nil
	}
	return uint64(maxID.Int64), nil
}

// compareCount 对账行数。
func compareCount(ctx context.Context, legacy, target *sql.DB, legacyTable, targetTable string) error {
	var lc, tc int64
	if err := legacy.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM `"+legacyTable+"`").Scan(&lc); err != nil {
		return fmt.Errorf("统计老库 %s 失败: %w", legacyTable, err)
	}
	if err := target.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM `"+targetTable+"`").Scan(&tc); err != nil {
		return fmt.Errorf("统计新库 %s 失败: %w", targetTable, err)
	}
	if lc != tc {
		return fmt.Errorf("行数不一致：老库 %s=%d，新库 %s=%d", legacyTable, lc, targetTable, tc)
	}
	return nil
}

// compareMoneySum 对账金额合计（老库 DECIMAL 元 → 分，新库 BIGINT 分）。
//
// 直接用 SUM 而不是逐行比对：逐行要读全表两次，而合计能发现「某一行小数
// 解析错」这类最隐蔽的问题（行数照样对得上，只有合计能暴露）。
func compareMoneySum(ctx context.Context, legacy, target *sql.DB,
	legacyQuery, targetQuery, label string) error {
	var legacyCents float64
	if err := legacy.QueryRowContext(ctx, legacyQuery).Scan(&legacyCents); err != nil {
		return fmt.Errorf("统计老库%s失败: %w", label, err)
	}
	var targetCents int64
	if err := target.QueryRowContext(ctx, targetQuery).Scan(&targetCents); err != nil {
		return fmt.Errorf("统计新库%s失败: %w", label, err)
	}
	if int64(legacyCents) != targetCents {
		return fmt.Errorf("%s不一致：老库 %d 分，新库 %d 分（差 %d）",
			label, int64(legacyCents), targetCents, targetCents-int64(legacyCents))
	}
	return nil
}

// LegacyTime0 返回老库时间列的兜底值。
//
// 用 Unix 纪元而不是 time.Now()：兜底值必须**确定**（同样的输入跑两次得到
// 同样的结果），否则重跑迁移会让「NULL 时间」变成不同的时刻，
// 破坏幂等比对。
func LegacyTime0() time.Time {
	return time.Unix(0, 0).UTC()
}
