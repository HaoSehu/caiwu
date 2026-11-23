// 同构表的通用迁移器。
//
// # 为什么需要它
//
// 老库有大量与新库**逐列同构**的表（sms 的 10 张、notification 的若干张、
// platform 日志类）。为每张表各写一遍「SELECT 列 → Scan → INSERT」既啰嗦，
// 又容易在某张表上漏一列或写错参数顺序——而**漏列不会报错**，只是悄悄丢了数据。
//
// 本文件用 `SHOW COLUMNS` 动态取列名，生成 SELECT 与 INSERT。约束：
//
//   - 只用于**列名与语义完全一致**的表（时间仍是 timestamp → DATETIME，
//     需 `timeColumns` 显式声明，否则时区会偏 8 小时）；
//   - 只用于**金额已是分**的表（`decimalColumns` 声明需定点转换的列）；
//   - `id` 必须存在于两边（作为游标与幂等键）。
//
// # 与手写迁移的关系
//
// 手写版本（users / invoices / orders 等）承载**口径换算**（gross-up、type 归一、
// 快照打包、费率基点）。那是每张表独有的逻辑，不能通用化。
// 本文件只覆盖「列完全一致、无需换算」的那一类。
package migrate

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// ColumnKind 声明一列需要怎么处理。
type ColumnKind int

const (
	// KindDirect 原样搬运（字符串/整数/布尔）。
	KindDirect ColumnKind = iota
	// KindTime 老库 timestamp 字面值需按 +08:00 解释再转 UTC。
	KindTime
	// KindDecimalCents 老库 DECIMAL 元 → 新库 BIGINT 分。
	KindDecimalCents
)

// Column 声明一列。
type Column struct {
	Name string
	Kind ColumnKind
}

// UniformTable 是一张「两边列名相同、按声明做类型转换」的表。
type UniformTable struct {
	// TargetName 是新库表名（日志与对账标签）。
	//
	// 不叫 Name：`Table` 接口要求 Name() 方法，同名字段会与它冲突。
	TargetName string
	// LegacyName 是老库表名（通常与 Name 相同；加前缀的域不同）。
	LegacyName string
	// Columns 声明要搬运的列（**顺序即 INSERT 参数顺序**）。
	//
	// `id` 必须包含在内，且作为第一个元素以外也可，但必须存在。
	Columns []Column
}

// NewUniform 构造。
func NewUniform(name, legacyName string, cols []Column) *UniformTable {
	return &UniformTable{TargetName: name, LegacyName: legacyName, Columns: cols}
}

// Name 返回表名（满足 Table 接口）。

// Name 返回新库表名（满足 Table 接口）。
func (t *UniformTable) Name() string { return t.TargetName }

// NewCursor 返回老库最大 id。
func (t *UniformTable) NewCursor(ctx context.Context, legacy *sql.DB) (uint64, error) {
	return maxIDOf(ctx, legacy, t.LegacyName)
}

// MigrateBatch 迁移一批。
func (t *UniformTable) MigrateBatch(ctx context.Context, legacy, target *sql.DB,
	afterID uint64, limit int) (uint64, int, error) {
	colNames := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		colNames[i] = "`" + c.Name + "`"
	}
	selectSQL := "SELECT " + strings.Join(colNames, ", ") +
		" FROM `" + t.LegacyName + "` WHERE `id` > ? ORDER BY `id` ASC LIMIT ?"

	rows, err := legacy.QueryContext(ctx, selectSQL, afterID, limit)
	if err != nil {
		return afterID, 0, fmt.Errorf("读取老库 %s 失败: %w", t.LegacyName, err)
	}
	defer func() { _ = rows.Close() }()

	placeholders := make([]string, len(t.Columns))
	updates := make([]string, 0, len(t.Columns))
	for i, c := range t.Columns {
		placeholders[i] = "?"
		if c.Name != "id" {
			updates = append(updates, "`"+c.Name+"` = VALUES(`"+c.Name+"`)")
		}
	}
	insertSQL := "INSERT INTO `" + t.TargetName + "` (" + strings.Join(colNames, ", ") + ")" +
		" VALUES (" + strings.Join(placeholders, ", ") + ")" +
		" ON DUPLICATE KEY UPDATE " + strings.Join(updates, ", ")

	var (maxID uint64 = afterID; count int)
	for rows.Next() {
		// 用 any 切片接收：各列类型不同，由 driver 给出原生值。
		raw := make([]any, len(t.Columns))
		ptrs := make([]any, len(t.Columns))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if serr := rows.Scan(ptrs...); serr != nil {
			return maxID, count, fmt.Errorf("扫描 %s 失败: %w", t.LegacyName, serr)
		}

		args := make([]any, len(t.Columns))
		for i, c := range t.Columns {
			v, cerr := convertValue(raw[i], c.Kind)
			if cerr != nil {
				return maxID, count, fmt.Errorf("%s 列 %s 转换失败: %w", t.LegacyName, c.Name, cerr)
			}
			args[i] = v
		}
		if _, eerr := target.ExecContext(ctx, insertSQL, args...); eerr != nil {
			return maxID, count, fmt.Errorf("写入 %s id=%v 失败: %w", t.TargetName, raw[0], eerr)
		}
		if id, ok := asUint64(raw[0]); ok {
			maxID = id
		}
		count++
	}
	return maxID, count, rows.Err()
}

// Reconcile 对账行数 + 每个 DECIMAL 列的金额合计。
func (t *UniformTable) Reconcile(ctx context.Context, legacy, target *sql.DB) error {
	if err := compareCount(ctx, legacy, target, t.LegacyName, t.TargetName); err != nil {
		return err
	}
	for _, c := range t.Columns {
		if c.Kind != KindDecimalCents {
			continue
		}
		// 新库列名与老库相同（同构表），只是量纲不同。
		if err := compareMoneySum(ctx, legacy, target,
			"SELECT COALESCE(SUM(ROUND(`"+c.Name+"` * 100)), 0) FROM `"+t.LegacyName+"`",
			"SELECT COALESCE(SUM(`"+c.Name+"`), 0) FROM `"+t.TargetName+"`",
			t.TargetName+"."+c.Name); err != nil {
			return err
		}
	}
	return nil
}

// convertValue 按列类型转换单个值。
func convertValue(v any, kind ColumnKind) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch kind {
	case KindTime:
		switch tv := v.(type) {
		case time.Time:
			return LegacyTime(tv), nil
		case []byte:
			// 驱动用 []byte 返回文本时间时，按「老库时区字面值」解析。
			parsed, err := time.ParseInLocation("2006-01-02 15:04:05", string(tv), LegacyLocation)
			if err != nil {
				return tv, nil // 解析不了就原样交给驱动（可能是零值串）
			}
			return parsed.UTC(), nil
		case string:
			parsed, err := time.ParseInLocation("2006-01-02 15:04:05", tv, LegacyLocation)
			if err != nil {
				return tv, nil
			}
			return parsed.UTC(), nil
		default:
			return v, nil
		}
	case KindDecimalCents:
		switch dv := v.(type) {
		case []byte:
			return ParseDecimalCents(string(dv))
		case string:
			return ParseDecimalCents(dv)
		default:
			// DECIMAL 列被 driver 返回为 float64 的情况：**不能直接用**——
			// 那已经丢了精度。显式报错让人检查 DSN/驱动。
			return nil, fmt.Errorf("DECIMAL 列返回类型 %T（期望 []byte/string，检查连接参数）", v)
		}
	default:
		return v, nil
	}
}

// asUint64 尝试把扫描值转成 uint64（用于推进游标）。
func asUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case uint64:
		return n, true
	case []byte:
		var u uint64
		if _, err := fmt.Sscanf(string(n), "%d", &u); err == nil {
			return u, true
		}
	}
	return 0, false
}

// SortedColumnNames 取列名列表（供调试输出）。
func (t *UniformTable) SortedColumnNames() []string {
	out := make([]string, 0, len(t.Columns))
	for _, c := range t.Columns {
		out = append(out, c.Name)
	}
	sort.Strings(out)
	return out
}
