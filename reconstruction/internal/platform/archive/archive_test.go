package archive

import (
	"errors"
	"strings"
	"testing"
)

func pubBatch(table string) Batch {
	return Batch{ID: "202611-0001", Table: table, RowCount: 100,
		Status: StatusPublished, Checksum: "sha256:abc"}
}

// TestPermanentTablesCannotBePurged 财务/交易/账户表永远不得 purge。
//
// 这是 ARCHIVE-STRATEGY §2.1 保留期矩阵的「永久」类目，
// 也是红线「财务数据必须可被独立脚本重算」的前提——
// 数据被删了就无从重算。
func TestPermanentTablesCannotBePurged(t *testing.T) {
	tables := []string{
		"finance_accounts", "finance_ledger_entries", "finance_funding_lots",
		"finance_consumptions", "finance_refunds", "finance_operations",
		"billing_invoices", "billing_orders", "billing_payments",
		"referral_accounts",
	}
	for _, tbl := range tables {
		t.Run(tbl, func(t *testing.T) {
			b := pubBatch(tbl)
			err := CanPurge(b)
			if err == nil {
				t.Fatalf("%s 必须禁止 purge", tbl)
			}
			if !errors.Is(err, ErrImmutableTable) {
				t.Errorf("应返回 ErrImmutableTable，实际 %v", err)
			}
		})
	}
}

// TestPurgeableTableCanBePurged 非永久表且状态正确时允许 purge。
func TestPurgeableTableCanBePurged(t *testing.T) {
	if err := CanPurge(pubBatch("platform_audit_logs")); err != nil {
		t.Fatalf("审计日志表应在保留期后允许 purge: %v", err)
	}
}

// TestPurgeRequiresPublished 只有 published 可 purge（不许跳步）。
func TestPurgeRequiresPublished(t *testing.T) {
	for _, st := range []string{StatusStaged, StatusPurged, "", "unknown"} {
		b := pubBatch("platform_audit_logs")
		b.Status = st
		if err := CanPurge(b); err == nil {
			t.Errorf("状态 %q 不应允许 purge", st)
		}
	}
}

// TestPurgeRequiresChecksum 没校验和的批次不得 purge（没校验就删 = 赌运气）。
func TestPurgeRequiresChecksum(t *testing.T) {
	b := pubBatch("platform_audit_logs")
	b.Checksum = ""
	if err := CanPurge(b); err == nil {
		t.Fatal("无校验和不得 purge")
	}
}

// TestArtifactDeletionRequiresPurged 未 purge 就删归档物 = 数据永久丢失。
func TestArtifactDeletionRequiresPurged(t *testing.T) {
	b := pubBatch("platform_audit_logs")
	if err := CanDeleteArtifact(b, true); err == nil {
		t.Fatal("未 purged 时不得删除归档物")
	}
	b.Status = StatusPurged
	if err := CanDeleteArtifact(b, false); err == nil {
		t.Fatal("未到保留期不得删除归档物")
	}
	if err := CanDeleteArtifact(b, true); err != nil {
		t.Errorf("已 purged 且超期应允许删除: %v", err)
	}
}

// TestStateMachine 状态机只允许 staged→published→purged。
func TestStateMachine(t *testing.T) {
	steps := []struct{ from, want string }{
		{StatusStaged, StatusPublished},
		{StatusPublished, StatusPurged},
	}
	for _, s := range steps {
		got, err := NextStatus(s.from)
		if err != nil {
			t.Fatalf("%s: %v", s.from, err)
		}
		if got != s.want {
			t.Errorf("%s → %s，期望 %s", s.from, got, s.want)
		}
	}
	if _, err := NextStatus(StatusPurged); err == nil {
		t.Error("purged 是终态，不应再推进")
	}
	if _, err := NextStatus("bogus"); err == nil {
		t.Error("未知状态应报错")
	}
}

// TestNoSkippingStagedToPurged 显式验证「跳步」被拒。
func TestNoSkippingStagedToPurged(t *testing.T) {
	b := pubBatch("platform_audit_logs")
	b.Status = StatusStaged
	b.Checksum = "" // staged 阶段还没有校验和
	if err := CanPurge(b); err == nil {
		t.Fatal("staged 直接 purge 必须被拒（跳过了校验）")
	}
}

// TestAllowedTransitionsMatches 转移表与状态机一致。
func TestAllowedTransitionsMatches(t *testing.T) {
	tr := AllowedTransitions()
	for from, want := range tr {
		got, err := NextStatus(from)
		if err != nil {
			t.Fatalf("%s: %v", from, err)
		}
		if got != want {
			t.Errorf("%s: 状态机给 %s，转移表给 %s", from, got, want)
		}
	}
	if len(tr) != 2 {
		t.Errorf("只应有 2 条合法转移，实际 %d", len(tr))
	}
}

// TestIsPermanentCoversCriticalTables 关键金额表必须都在永久名单里。
//
// 这是防「新增财务表忘了登记」的回归：一旦有人把新表加进 schema
// 却没加进 permanentTables，这个测试不会自动发现——但它至少锁定了
// 现有已知的、绝不能被 purge 的表。
func TestIsPermanentCoversCriticalTables(t *testing.T) {
	mustBePermanent := []string{
		"finance_ledger_entries", // 台账，账务恒等式的载体
		"finance_accounts",       // 余额真源
		"billing_invoices",       // 结算凭证
		"billing_payments",       // 第三方资金流入
	}
	for _, tbl := range mustBePermanent {
		if !IsPermanent(tbl) {
			t.Errorf("%s 必须在永久保留名单中", tbl)
		}
	}
}

// TestErrorMessagesAreActionable 错误文案必须说明原因（运维要据此处置）。
func TestErrorMessagesAreActionable(t *testing.T) {
	err := CanPurge(pubBatch("finance_accounts"))
	if err == nil {
		t.Fatal("应报错")
	}
	if !strings.Contains(err.Error(), "禁止 purge") {
		t.Errorf("文案应说明是「禁止 purge」: %v", err)
	}

	b := pubBatch("platform_audit_logs")
	b.Status = StatusStaged
	if e := CanPurge(b); e == nil || !strings.Contains(e.Error(), "published") {
		t.Errorf("文案应指明需要 published 状态: %v", e)
	}
}
