package referral

// 本文件是「推荐余额真源缺口」的**解除条件守卫**。
//
// # 为什么要有它
//
// referral 有 5 个端点因为缺 `referral_accounts` 表而登记为 skipped
// （见 service.go / doc.go 文件头、docs/QUEUE.md 的 BLOCKED 清单）：
//
//	GET  /client/referral/overview                四列余额（必填字段）
//	POST /client/referral/withdrawals             available → pending_withdrawal
//	POST /admin/referral_withdrawals/{id}/approve pending_withdrawal → withdrawn（+ balance 方式转现金）
//	POST /admin/referral_withdrawals/{id}/reject  pending_withdrawal → available
//	POST /admin/referral_withdrawals/{id}/payment_failures
//	                                              withdrawn → available
//
// 「skipped」若只写在文档里，很容易在表落地之后继续被复制粘贴成 skipped ——
// 那时缺的已经不是表，而是没人记得要补代码。本用例把**前提**变成可执行断言：
// 一旦迁移里出现该表，立即变红并指出必须同批完成的工作。
//
// # 为什么只认非注释行
//
// 000021_referral.up.sql 与 000014_identity.up.sql 的文件头都多次提到
// `referral_accounts`（记录缺口与设计依据）。直接全文 grep 会恒为命中，
// 断言就变成永远失败的死测试。真正建表只可能出现在非注释的 CREATE TABLE 行。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// referralAccountsTablePattern 匹配独立的表名 `referral_accounts`。
//
// 用词边界而不是裸子串：`referral_referral_account_logs` 这类同域表名
// 含有 `referral_account` 前缀，裸子串匹配容易在将来误报。
var referralAccountsTablePattern = regexp.MustCompile(`\breferral_accounts\b`)

// TestReferralAccountsTableStillAbsent 钉住「推荐余额真源尚未建表」这一前提。
//
// 变红时该做什么（顺序即依赖顺序）：
//  1. 补迁移 `0000xx_referral_accounts.up.sql`：四列 BIGINT 分
//     （frozen_cents / available_cents / pending_withdrawal_cents / withdrawn_cents）、
//     `version` 乐观锁、`uk_user (user_id)`、四列非负 CHECK
//     （与 000021_referral.up.sql:88-94 的 account_logs 快照口径一致）；
//  2. `db/queries/finance/referral_accounts.sql` + `sqlc generate`
//     （行锁 GetForUpdate / 带 version 的 CAS 更新）；
//  3. `cmd/adapter/referral_account_repo.go` 实现 `finance.ReferralRepository`
//     （四列语义与 `internal/finance/referral.go` 的 `ReferralAccount` 对齐）；
//  4. 域层实现上述 5 个端点（写路径必须行锁 + 事务 + 状态机，非法迁移 409）；
//  5. 接线（`cmd/api/routes.go` 的 apiRoutes / mountAPIRoutes / probeCovered）
//     并把 spec 的 `x-implemented` 改 true；
//  6. **删除本用例**——前提已消失，守卫没有存在意义。
func TestReferralAccountsTableStillAbsent(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "db", "migrations", "*.up.sql"))
	if err != nil {
		t.Fatalf("枚举迁移文件失败: %v", err)
	}
	if len(paths) == 0 {
		// 路径写错时不能让本用例「静默通过」——那会把守卫变成摆设。
		t.Fatal("db/migrations/*.up.sql 零命中：相对路径可能已失效（测试工作目录应为 internal/referral）")
	}

	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("读取迁移 %s 失败: %v", path, err)
		}
		for lineno, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			// 注释行不算建表：缺口说明里必然出现这个表名。
			if trimmed == "" || strings.HasPrefix(trimmed, "--") {
				continue
			}
			if !strings.Contains(strings.ToUpper(trimmed), "CREATE TABLE") {
				continue
			}
			if referralAccountsTablePattern.MatchString(trimmed) {
				t.Fatalf(
					"%s:%d 已建表 referral_accounts。解除条件已满足："+
						"必须同批实现 overview / create / approve / reject / payment_failures "+
						"五个端点（行锁 + 事务 + 状态机，非法迁移 409）并删除本守卫",
					path, lineno+1)
			}
		}
	}
}
