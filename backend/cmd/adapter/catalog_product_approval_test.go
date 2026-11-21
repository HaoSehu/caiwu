package adapter

// catalog 审批决策与营销组适配器的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 审批是本仓风险最高的写路径之一：它同时改审批状态、发布包状态、事件账本。
// 有三类靠字符串断言抓不到的静默错乱：
//
//  1. **事务步骤缺失**：漏掉「推进发布包」会让审批通过但发布包停在 reviewing，
//     运营看到「审批成功」而版本永远发不出去；
//  2. **参数顺序漂移**：`DecideApprovalRequest` 的四个参数
//     （status / decided_by / decided_at / reason / id）错位会把审批人的
//     ID 写进 reason 列，而状态推进本身仍会成功；
//  3. **校验顺序错位**：自审校验若在发布包行锁之后，会让「自审一个已删除的
//     发布包」返回「发布包不存在」——掩盖了真正的拒绝理由。
//
// 因此本文件用 sqlmock 的**有序断言**钉死「语句形状 + 参数 + 执行次序」。
//
// # 覆盖的重点
//
//   - 审批通过的完整十步顺序（审批行锁 → 发布包行锁 → 审批 UPDATE →
//     发布包 UPDATE → 事件 INSERT）；
//   - 驳回把发布包退回 draft（且不写 approved_by）；
//   - 已决策 / 自审 / 内容已变 / 发布包不在待审 四种拒绝都**不发任何写语句**；
//   - 审批不存在 → ErrApprovalNotFound（且不锁发布包）；
//   - 对象类型不是发布包 → ErrApprovalSubjectNotRelease；
//   - 营销组列表的两条查询（组 + 成员）与空组的处理；
//   - 新建营销组的事务顺序（校验商品 → 建组 → 圈品）；
//   - 1062 / 1452 的错误翻译。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// ─────────────────────────────────────────────────────────────
// 审批决策
// ─────────────────────────────────────────────────────────────

// approvalTestColumns 是审批行读的列集（扫描顺序与之对应）。
func approvalTestColumns() []string {
	return []string{
		"id", "subject_type", "subject_id", "action", "risk_level", "payload_hash",
		"status", "requested_by", "decided_by", "reason", "decided_at", "created_at",
	}
}

// approvalTestRow 返回一行待审审批（ID 33，指向发布包 17，提交人 7）。
func approvalTestRow() *sqlmock.Rows {
	return sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "product_release", uint64(17), "publish", "medium", "checksum-abc",
		"pending", int64(7), nil, "", nil, testTime,
	)
}

// releaseLockTestRow 返回一行待审发布包（ID 17，checksum 与审批一致）。
func releaseLockTestRow() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "product_id", "checksum", "status"}).
		AddRow(uint64(17), uint64(9), "checksum-abc", "reviewing")
}

// newApprovalRepo 用 sqlmock 连接池构造审批适配器。
func newApprovalRepo(t *testing.T, db *sql.DB) *CatalogProductApprovalRepo {
	t.Helper()
	r, err := NewCatalogProductApprovalRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogProductApprovalRepo: %v", err)
	}
	return r
}

// approveInput 返回一次「审批人 1 通过审批 33」的输入。
func approveInput() catalog.ApprovalDecideInput {
	return catalog.ApprovalDecideInput{ApprovalID: 33, ActorID: 1, Comment: "核对无误"}
}

// expectAdminName 声明「读管理员显示名」的期望（写事件账本用）。
//
// actor 的昵称优先，为空时退化为账号名。这里给一条固定的账号名。
func expectAdminName(mock sqlmock.Sqlmock, adminID int64) {
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users").
		WithArgs(adminID).
		WillReturnRows(sqlmock.NewRows([]string{"username", "nickname"}).AddRow("alice", nil))
}

// expectEventInsert 声明「写发布事件」的期望。
func expectEventInsert(mock sqlmock.Sqlmock, event string) {
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WithArgs(
			uint64(17), uint64(9), event, int64(1), "alice",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(99, 1))
}

// TestSQLApprovalApproveSteps 审批通过的十步顺序与参数。
func TestSQLApprovalApproveSteps(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(releaseLockTestRow())
	mock.ExpectExec("UPDATE catalog_approval_requests").
		WithArgs("approved", int64(1), sqlmock.AnyArg(), "核对无误", uint64(33)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE catalog_product_releases").
		WithArgs(int64(1), uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectAdminName(mock, 1)
	expectEventInsert(mock, "approved")
	mock.ExpectCommit()
	// 事务外回读
	decided := sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "product_release", uint64(17), "publish", "medium", "checksum-abc",
		"approved", int64(7), int64(1), "核对无误", testTime, testTime,
	)
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(decided)

	row, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if row.Status != "approved" {
		t.Errorf("决策后的状态应为 approved，实际 %q", row.Status)
	}
	if row.DecidedBy == nil || *row.DecidedBy != 1 {
		t.Errorf("decided_by 应为 1，实际 %v", row.DecidedBy)
	}
	mustMet(t, mock)
}

// TestSQLApprovalRejectReturnsToDraft 驳回把发布包退回 draft 且不写 approved_by。
func TestSQLApprovalRejectReturnsToDraft(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(releaseLockTestRow())
	mock.ExpectExec("UPDATE catalog_approval_requests").
		WithArgs("rejected", int64(1), sqlmock.AnyArg(), "价格与合同不符", uint64(33)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 驳回只传 releaseID 一个参数：不写 approved_by（没通过的版本不该有审批人）。
	mock.ExpectExec("UPDATE catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	expectAdminName(mock, 1)
	expectEventInsert(mock, "rejected")
	mock.ExpectCommit()
	rejected := sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "product_release", uint64(17), "publish", "medium", "checksum-abc",
		"rejected", int64(7), int64(1), "价格与合同不符", testTime, testTime,
	)
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(rejected)

	row, err := repo.Decide(context.Background(), catalog.DecisionReject,
		catalog.ApprovalDecideInput{ApprovalID: 33, ActorID: 1, Comment: "价格与合同不符"})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if row.Status != "rejected" {
		t.Errorf("决策后的状态应为 rejected，实际 %q", row.Status)
	}
	mustMet(t, mock)
}

// TestSQLApprovalNotFound 审批不存在 → ErrApprovalNotFound，且不锁发布包。
func TestSQLApprovalNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(sqlmock.NewRows(approvalTestColumns()))
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalNotFound) {
		t.Fatalf("期望 ErrApprovalNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalAlreadyDecided 已决策的行不再推进任何状态。
func TestSQLApprovalAlreadyDecided(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	decided := sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "product_release", uint64(17), "publish", "medium", "checksum-abc",
		"approved", int64(7), int64(1), "已通过", testTime, testTime,
	)
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(decided)
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionReject, approveInput())
	if !errors.Is(err, catalog.ErrApprovalAlreadyDecided) {
		t.Fatalf("期望 ErrApprovalAlreadyDecided，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalSelfDecision 自审在发布包行锁**之前**被拒绝。
//
// 顺序很重要：先判身份冲突，才能让「自审一个已删除的发布包」拿到
// 「不得自审」而不是「发布包不存在」——后者掩盖了真正的拒绝理由。
func TestSQLApprovalSelfDecision(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow()) // requested_by = 7
	mock.ExpectRollback()

	// 审批人也是 7（= 提交人）
	_, err := repo.Decide(context.Background(), catalog.DecisionApprove,
		catalog.ApprovalDecideInput{ApprovalID: 33, ActorID: 7, Comment: "自己批"})
	if !errors.Is(err, catalog.ErrApprovalSelfDecision) {
		t.Fatalf("期望 ErrApprovalSelfDecision，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalSubjectNotRelease 对象类型不是发布包 → 拒绝。
func TestSQLApprovalSubjectNotRelease(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	template := sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "template", uint64(17), "publish", "medium", "h",
		"pending", int64(7), nil, "", nil, testTime,
	)
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(template)
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalSubjectNotRelease) {
		t.Fatalf("期望 ErrApprovalSubjectNotRelease，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalPayloadChanged 发布包 checksum 与审批 payload_hash 不一致 → 拒绝。
func TestSQLApprovalPayloadChanged(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	tampered := sqlmock.NewRows([]string{"id", "product_id", "checksum", "status"}).
		AddRow(uint64(17), uint64(9), "different-checksum", "reviewing")
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(tampered)
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalPayloadChanged) {
		t.Fatalf("期望 ErrApprovalPayloadChanged，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalEmptyPayloadHashRejected 空 payload_hash **不**视为匹配。
//
// 提交审批时一定会写 checksum，空值说明这是历史脏数据或绕过路径写入的。
// 当成匹配等于放行一次无法验证内容的审批。
func TestSQLApprovalEmptyPayloadHashRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	emptyHash := sqlmock.NewRows(approvalTestColumns()).AddRow(
		uint64(33), "product_release", uint64(17), "publish", "medium", "",
		"pending", int64(7), nil, "", nil, testTime,
	)
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(emptyHash)
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(releaseLockTestRow())
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalPayloadChanged) {
		t.Fatalf("空 payload_hash 必须拒绝，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalReleaseNotReviewing 发布包已不在 reviewing → 拒绝，不发写。
func TestSQLApprovalReleaseNotReviewing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	published := sqlmock.NewRows([]string{"id", "product_id", "checksum", "status"}).
		AddRow(uint64(17), uint64(9), "checksum-abc", "published")
	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(published)
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalReleaseNotReviewing) {
		t.Fatalf("期望 ErrApprovalReleaseNotReviewing，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalReleaseMissing 发布包不存在 → ErrApprovalReleaseMissing。
func TestSQLApprovalReleaseMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "product_id", "checksum", "status"}))
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalReleaseMissing) {
		t.Fatalf("期望 ErrApprovalReleaseMissing，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalConcurrentDecision 审批状态推进影响 0 行 → ErrApprovalAlreadyDecided。
//
// 行锁已读到 pending，但 UPDATE 的 WHERE status='pending' 命中 0 行：
// 说明另一个连接绕过锁已完成决策。整个事务回滚，不产生半完成状态。
func TestSQLApprovalConcurrentDecision(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(releaseLockTestRow())
	mock.ExpectExec("UPDATE catalog_approval_requests").
		WithArgs("approved", int64(1), sqlmock.AnyArg(), "核对无误", uint64(33)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalAlreadyDecided) {
		t.Fatalf("期望 ErrApprovalAlreadyDecided，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalReleaseStateRace 发布包状态推进影响 0 行 → 整个事务回滚。
//
// 关键断言：**审批行也不能留在 approved**。否则会出现「审批通过但发布包没动」。
func TestSQLApprovalReleaseStateRace(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_approval_requests").
		WithArgs(uint64(33)).
		WillReturnRows(approvalTestRow())
	mock.ExpectQuery("FROM catalog_product_releases").
		WithArgs(uint64(17)).
		WillReturnRows(releaseLockTestRow())
	mock.ExpectExec("UPDATE catalog_approval_requests").
		WithArgs("approved", int64(1), sqlmock.AnyArg(), "核对无误", uint64(33)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE catalog_product_releases").
		WithArgs(int64(1), uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	_, err := repo.Decide(context.Background(), catalog.DecisionApprove, approveInput())
	if !errors.Is(err, catalog.ErrApprovalReleaseNotReviewing) {
		t.Fatalf("期望 ErrApprovalReleaseNotReviewing，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLApprovalUnknownDecision 未知决策枚举 → 错误，且**不开事务**。
func TestSQLApprovalUnknownDecision(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newApprovalRepo(t, db)

	_, err := repo.Decide(context.Background(), catalog.ApprovalDecision("bogus"), approveInput())
	if err == nil {
		t.Fatal("未知决策枚举必须报错")
	}
	mustMet(t, mock)
}

// TestSQLApprovalZeroDBRejected nil DB 与零值适配器都拒绝。
func TestSQLApprovalZeroDBRejected(t *testing.T) {
	if _, err := NewCatalogProductApprovalRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
	zero := &CatalogProductApprovalRepo{}
	if _, err := zero.Decide(context.Background(), catalog.DecisionApprove, approveInput()); err == nil {
		t.Fatal("零值适配器应拒绝调用")
	}
}

// ─────────────────────────────────────────────────────────────
// 营销组
// ─────────────────────────────────────────────────────────────

// newMarketingRepo 用 sqlmock 连接池构造营销组适配器。
func newMarketingRepo(t *testing.T, db *sql.DB) *CatalogMarketingGroupRepo {
	t.Helper()
	r, err := NewCatalogMarketingGroupRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogMarketingGroupRepo: %v", err)
	}
	return r
}

// marketingGroupColumns 是营销组行读的列集。
func marketingGroupColumns() []string {
	return []string{"id", "name", "sort_order", "created_at", "updated_at"}
}

// TestSQLMarketingGroupListEmpty 无组时不发第二条查询（`IN ()` 是语法错误）。
func TestSQLMarketingGroupListEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectQuery("FROM catalog_product_groups").
		WillReturnRows(sqlmock.NewRows(marketingGroupColumns()))

	groups, err := repo.ListMarketingGroups(context.Background())
	if err != nil {
		t.Fatalf("ListMarketingGroups: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("应返回空列表，实际 %d 个", len(groups))
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupListWithItems 两条查询 + 按 group_id 归组。
func TestSQLMarketingGroupListWithItems(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectQuery("FROM catalog_product_groups").
		WillReturnRows(sqlmock.NewRows(marketingGroupColumns()).
			AddRow(uint64(3), "双十一组", uint32(0), testTime, testTime).
			AddRow(uint64(4), "空组", uint32(5), testTime, testTime))
	// 成员查询：`?` 展开成两个占位符。
	mock.ExpectQuery("FROM catalog_product_group_items").
		WithArgs(uint64(3), uint64(4)).
		WillReturnRows(sqlmock.NewRows([]string{"marketing_product_group_id", "product_id"}).
			AddRow(uint64(3), uint64(7)).
			AddRow(uint64(3), uint64(9)))

	groups, err := repo.ListMarketingGroups(context.Background())
	if err != nil {
		t.Fatalf("ListMarketingGroups: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("应返回 2 个组，实际 %d", len(groups))
	}
	if len(groups[0].ProductIDs) != 2 ||
		groups[0].ProductIDs[0] != 7 || groups[0].ProductIDs[1] != 9 {
		t.Fatalf("组 3 的成员应为 [7 9]，实际 %v", groups[0].ProductIDs)
	}
	// 空组必须是空切片而不是 nil（响应要输出 []）。
	if groups[1].ProductIDs == nil {
		t.Fatal("空组的 ProductIDs 不应为 nil")
	}
	if len(groups[1].ProductIDs) != 0 {
		t.Fatalf("组 4 应为空，实际 %v", groups[1].ProductIDs)
	}
	if groups[0].SortOrder != 0 || groups[1].SortOrder != 5 {
		t.Errorf("sort_order 映射不正确: %d / %d", groups[0].SortOrder, groups[1].SortOrder)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupCreateSteps 新建的四步顺序与参数。
func TestSQLMarketingGroupCreateSteps(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectBegin()
	// 1. 校验商品存在（两个 ID 两个占位符）
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9), uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"matched"}).AddRow(int64(2)))
	// 2. 建组（sort_order 恒 0：契约的请求体没有这个字段）
	mock.ExpectExec("INSERT INTO catalog_product_groups").
		WithArgs("双十一组", uint32(0)).
		WillReturnResult(sqlmock.NewResult(21, 1))
	// 3. 圈两个商品
	mock.ExpectExec("INSERT INTO catalog_product_group_items").
		WithArgs(uint64(21), uint64(9)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("INSERT INTO catalog_product_group_items").
		WithArgs(uint64(21), uint64(7)).
		WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()
	// 4. 回读组本体
	mock.ExpectQuery("FROM catalog_product_groups").
		WithArgs(uint64(21)).
		WillReturnRows(sqlmock.NewRows(marketingGroupColumns()).
			AddRow(uint64(21), "双十一组", uint32(0), testTime, testTime))
	// 5. 回读成员
	mock.ExpectQuery("FROM catalog_product_group_items").
		WithArgs(uint64(21)).
		WillReturnRows(sqlmock.NewRows([]string{"product_id"}).
			AddRow(uint64(7)).
			AddRow(uint64(9)))

	g, err := repo.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{
		Name:       "双十一组",
		ProductIDs: []uint64{9, 7},
	})
	if err != nil {
		t.Fatalf("CreateMarketingGroup: %v", err)
	}
	if g.ID != 21 || g.Name != "双十一组" {
		t.Errorf("组字段不正确: %+v", g)
	}
	if len(g.ProductIDs) != 2 || g.ProductIDs[0] != 7 || g.ProductIDs[1] != 9 {
		t.Errorf("成员应为升序 [7 9]，实际 %v", g.ProductIDs)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupCreateNoProducts 不圈品时跳过存在性校验与成员插入。
func TestSQLMarketingGroupCreateNoProducts(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectBegin()
	// 无商品：**不**发 COUNT 查询（`IN ()` 是语法错误）
	mock.ExpectExec("INSERT INTO catalog_product_groups").
		WithArgs("空组", uint32(0)).
		WillReturnResult(sqlmock.NewResult(22, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("FROM catalog_product_groups").
		WithArgs(uint64(22)).
		WillReturnRows(sqlmock.NewRows(marketingGroupColumns()).
			AddRow(uint64(22), "空组", uint32(0), testTime, testTime))
	mock.ExpectQuery("FROM catalog_product_group_items").
		WithArgs(uint64(22)).
		WillReturnRows(sqlmock.NewRows([]string{"product_id"}))

	g, err := repo.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{
		Name: "空组",
	})
	if err != nil {
		t.Fatalf("CreateMarketingGroup: %v", err)
	}
	if g.ProductIDs == nil || len(g.ProductIDs) != 0 {
		t.Fatalf("空组应返回空切片，实际 %v", g.ProductIDs)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupCreateProductMissing 商品数不匹配 → ErrMarketingGroupProductMissing。
func TestSQLMarketingGroupCreateProductMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9), uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"matched"}).AddRow(int64(1)))
	mock.ExpectRollback()

	_, err := repo.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{
		Name:       "组",
		ProductIDs: []uint64{9, 7},
	})
	if !errors.Is(err, catalog.ErrMarketingGroupProductMissing) {
		t.Fatalf("期望 ErrMarketingGroupProductMissing，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupCreateNameConflict 1062 → ErrMarketingGroupNameConflict。
func TestSQLMarketingGroupCreateNameConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO catalog_product_groups").
		WithArgs("已存在", uint32(0)).
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	mock.ExpectRollback()

	_, err := repo.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{
		Name: "已存在",
	})
	if !errors.Is(err, catalog.ErrMarketingGroupNameConflict) {
		t.Fatalf("期望 ErrMarketingGroupNameConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupCreateFKMissing 圈品时 1452 → ErrMarketingGroupProductMissing。
//
// 理论上前面的 COUNT 已挡住，但并发删除商品会走到这里。
func TestSQLMarketingGroupCreateFKMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"matched"}).AddRow(int64(1)))
	mock.ExpectExec("INSERT INTO catalog_product_groups").
		WithArgs("组", uint32(0)).
		WillReturnResult(sqlmock.NewResult(23, 1))
	mock.ExpectExec("INSERT INTO catalog_product_group_items").
		WithArgs(uint64(23), uint64(9)).
		WillReturnError(&mysql.MySQLError{Number: 1452, Message: "FK constraint fails"})
	mock.ExpectRollback()

	_, err := repo.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{
		Name:       "组",
		ProductIDs: []uint64{9},
	})
	if !errors.Is(err, catalog.ErrMarketingGroupProductMissing) {
		t.Fatalf("期望 ErrMarketingGroupProductMissing，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarketingGroupZeroDBRejected nil DB 与零值适配器都拒绝。
func TestSQLMarketingGroupZeroDBRejected(t *testing.T) {
	if _, err := NewCatalogMarketingGroupRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
	zero := &CatalogMarketingGroupRepo{}
	if _, err := zero.ListMarketingGroups(context.Background()); err == nil {
		t.Fatal("零值适配器的列表应拒绝调用")
	}
	if _, err := zero.CreateMarketingGroup(context.Background(), catalog.MarketingGroupCreateInput{Name: "x"}); err == nil {
		t.Fatal("零值适配器的新建应拒绝调用")
	}
}

// TestExpandInList 占位符展开只替换第一个 `?`。
func TestExpandInList(t *testing.T) {
	got := expandInList("SELECT a FROM t WHERE x IN (?) AND y = ?", 3)
	want := "SELECT a FROM t WHERE x IN (?, ?, ?) AND y = ?"
	if got != want {
		t.Fatalf("展开结果不正确\n期望: %s\n实际: %s", want, got)
	}
	// n<=0 时原样返回（调用方不该走到这里，但不应产生畸形 SQL）
	if got := expandInList("SELECT 1", 0); got != "SELECT 1" {
		t.Fatalf("n=0 时应原样返回，实际 %q", got)
	}
}

// TestApprovalHashMatches 空的 payload_hash 不视为匹配。
func TestApprovalHashMatches(t *testing.T) {
	cases := []struct {
		payload, checksum string
		want              bool
	}{
		{"abc", "abc", true},
		{"abc", "def", false},
		{"", "", false}, // 空哈希不可举证
		{"", "abc", false},
	}
	for _, tc := range cases {
		if got := approvalHashMatches(tc.payload, tc.checksum); got != tc.want {
			t.Errorf("approvalHashMatches(%q, %q) = %v，期望 %v",
				tc.payload, tc.checksum, got, tc.want)
		}
	}
}
