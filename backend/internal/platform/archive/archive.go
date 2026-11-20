// Package archive 提供数据归档的批次账本与流程守卫。
//
// 设计依据：
//   - docs/ARCHIVE-STRATEGY.md §2.3「四阶段：导出 → 校验 → 清除 → 演练」
//   - 同文档 §2.3 的 6 条红线（尤其：财务/交易表永不 purge；purge 只能对 published 批次）
//
// 本包**不执行**导出/删除（那由 cmd/etl 的独立二进制做，见 ARCHIVE-STRATEGY §2.4），
// 只提供两件事：
//  1. **状态机守卫**：批次必须按 staged → published → purged 推进，禁止跳步
//  2. **可归档性判定**：哪些表允许 purge（财务与交易表永远不允许）
//
// 为什么把守卫单独成包：归档是唯一会**删除生产数据**的常规操作，
// 其约束必须是可单测的纯逻辑，而不是散落在 CLI 的 if 里。
package archive

import (
	"errors"
	"fmt"
)

// 批次状态。
const (
	StatusStaged    = "staged"    // 已导出，未校验
	StatusPublished = "published" // 已校验通过，可 purge
	StatusPurged    = "purged"    // 源数据已清除
)

// ErrImmutableTable 表示该表被禁止归档清除。
var ErrImmutableTable = errors.New("archive: 该表为永久保留（财务/交易/账户），禁止 purge")

// permanentTables 是**永不 purge** 的表（ARCHIVE-STRATEGY §2.1 保留期矩阵）。
//
// 为什么用白名单而不是黑名单：新增财务表时若忘记登记，
// 黑名单会默认允许删除——那是不可接受的事故。
var permanentTables = map[string]bool{
	// 财务（永久）
	"finance_accounts":             true,
	"finance_ledger_entries":       true,
	"finance_funding_lots":         true,
	"finance_consumptions":         true,
	"finance_refunds":              true,
	"finance_refund_allocations":   true,
	"finance_operations":           true,
	"finance_reconciliation_diffs": true,
	// 交易（永久）
	"billing_invoices":          true,
	"billing_invoice_items":     true,
	"billing_orders":            true,
	"billing_payments":          true,
	"billing_payment_callbacks": true,
	"billing_recharge_records":  true,
	"billing_refunds":           true,
	// 账户（永久）
	"referral_accounts": true,
	// 归档账本自身（元数据，量小）
	"platform_archive_audit_logs": true,
}

// IsPermanent 报告该表是否为永久保留表。
func IsPermanent(table string) bool { return permanentTables[table] }

// Batch 是一个归档批次。
type Batch struct {
	ID       string
	Table    string
	RowCount int64
	Status   string
	// Checksum 是导出数据的 sha256（校验阶段写入）
	Checksum string
}

// CanPurge 判定该批次是否允许执行清除。
//
// 条件（全部满足）：
//  1. 表不是永久保留表
//  2. 状态为 published（已校验通过）
//  3. 有非空 Checksum（没校验过的批次不得删）
//
// 这三条对应 ARCHIVE-STRATEGY §2.3 的红线 1/2，以及「校验后发布」的前置。
func CanPurge(b Batch) error {
	if IsPermanent(b.Table) {
		return fmt.Errorf("%w: %s", ErrImmutableTable, b.Table)
	}
	if b.Status != StatusPublished {
		return fmt.Errorf("archive: 批次 %s 状态为 %q，只有 published 可 purge", b.ID, b.Status)
	}
	if b.Checksum == "" {
		return fmt.Errorf("archive: 批次 %s 没有校验和，不得 purge", b.ID)
	}
	return nil
}

// CanDeleteArtifact 判定归档物（冷存储文件）是否可删除。
//
// 条件：批次已 purged 且超过文件保留期（由调用方传入是否超期）。
// 未 purged 就删文件 = 数据永久丢失。
func CanDeleteArtifact(b Batch, fileExpired bool) error {
	if b.Status != StatusPurged {
		return fmt.Errorf("archive: 批次 %s 未 purged，不得删除归档物（会永久丢数据）", b.ID)
	}
	if !fileExpired {
		return fmt.Errorf("archive: 批次 %s 的归档物未到保留期", b.ID)
	}
	return nil
}

// NextStatus 返回状态机的下一个合法状态。
//
// 用显式状态机而非「字符串比较散落各处」：归档不可逆，
// 任何跳步（staged → purged）都必须被拒绝。
func NextStatus(cur string) (string, error) {
	switch cur {
	case StatusStaged:
		return StatusPublished, nil
	case StatusPublished:
		return StatusPurged, nil
	case StatusPurged:
		return "", errors.New("archive: purged 是终态，不可再推进")
	default:
		return "", fmt.Errorf("archive: 未知状态 %q", cur)
	}
}

// AllowedTransitions 返回全部合法转移（供测试与文档核对）。
func AllowedTransitions() map[string]string {
	return map[string]string{
		StatusStaged:    StatusPublished,
		StatusPublished: StatusPurged,
	}
}
