package adapter

// catalog 发布包写路径适配器的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 发布/回滚是本仓风险最高的写路径之一，有三类靠字符串断言抓不到的静默错乱：
//
//  1. **事务步骤缺失**：漏掉「标其它 published 为 superseded」会让商品同时
//     存在两个 published 行，读路径 `ReleaseService.GetCurrent` 会报 500，
//     整条商品读路径不可用；
//  2. **参数顺序漂移**：`SupersedeOtherPublishedReleases` 的三个参数
//     （superseded_by / product_id / id）错位会让商品 A 的版本被商品 B 的
//     发布「替代」；
//  3. **状态判定被绕过**：draft 版本若能走到 UPDATE 语句，SQL 本身仍会成功
//     （语句不带状态白名单），只是线上配置被一份未审批的快照替换。
//
// 因此本文件用 sqlmock 的**有序断言**钉死「语句形状 + 参数 + 执行次序」。
//
// # 覆盖的重点
//
//   - CreateDraft 的三步：商品行锁 → 取版本号 → INSERT draft；
//   - CreateDraft 对软删商品的拒绝（不得发出 INSERT）；
//   - Publish 的六步顺序与灰度替换；
//   - Publish 对 draft 状态的拒绝（不得发出任何 UPDATE）；
//   - Publish/Rollback 对「目标已是当前版本」的拒绝（必须在 UPDATE 之前判）；
//   - Rollback 写原因与 rolled_back 事件；
//   - 1062 / 1452 的错误翻译；
//   - 回读时非法状态值显式报错。

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/catalog"
)

// newCatalogReleaseWriteRepo 用 sqlmock 连接池构造发布包写适配器。
func newCatalogReleaseWriteRepo(t *testing.T, db *sql.DB) *CatalogReleaseWriteRepo {
	t.Helper()
	r, err := NewCatalogReleaseWriteRepo(db)
	if err != nil {
		t.Fatalf("NewCatalogReleaseWriteRepo: %v", err)
	}
	return r
}

// releaseWriteRowColumns 返回发布包行读的列集（扫描顺序与之对应）。
func releaseWriteRowColumns() []string {
	return []string{
		"id", "product_id", "version", "manifest_json", "checksum", "status",
		"requested_by", "approved_by", "publish_at", "published_at",
		"superseded_by", "reason", "created_at", "updated_at",
	}
}

// releaseWriteRow 返回一行发布包值（主键固定为 17，商品 9）。
func releaseWriteRow(status string) *sqlmock.Rows {
	return releaseWriteRowWithID(17, status)
}

// releaseWriteRowWithID 返回指定主键的发布包行。
//
// 回滚用例需要「目标 ID ≠ 商品当前生效 ID」：主键写死会让
// `ErrReleaseAlreadyCurrent` 的判定误命中，测出一条假绿的用例。
func releaseWriteRowWithID(id uint64, status string) *sqlmock.Rows {
	return sqlmock.NewRows(releaseWriteRowColumns()).AddRow(
		id, uint64(9), uint32(3), []byte(`{"name":"S1"}`), "checksum-abc", status,
		nil, nil, nil, nil,
		nil, "初始版本", testTime, testTime,
	)
}

// productLockColumns 返回商品行锁读的列集（只三列，见 release_write.sql）。
func productLockColumns() []string {
	return []string{"id", "deleted_at", "active_release_id"}
}

// ── 构造器 ──

// TestCatalogReleaseWriteRepoRejectsNilDB 构造器拒绝 nil DB。
func TestCatalogReleaseWriteRepoRejectsNilDB(t *testing.T) {
	if _, err := NewCatalogReleaseWriteRepo(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
}

// TestCatalogReleaseWriteRepoZeroValue 零值适配器返回具名错误而不是 panic。
func TestCatalogReleaseWriteRepoZeroValue(t *testing.T) {
	var r CatalogReleaseWriteRepo
	_, err := r.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{ProductID: 9})
	if !errors.Is(err, errCatalogReleaseWriteNotReady) {
		t.Fatalf("应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.Publish(context.Background(), 1, 17, catalog.ReleasePublishInput{}); !errors.Is(err, errCatalogReleaseWriteNotReady) {
		t.Fatalf("Publish 应返回未初始化错误，实际 %v", err)
	}
	if _, err := r.Rollback(context.Background(), 1, 17, "配置回退到上一版"); !errors.Is(err, errCatalogReleaseWriteNotReady) {
		t.Fatalf("Rollback 应返回未初始化错误，实际 %v", err)
	}
}

// ── CreateDraft ──

// TestSQLReleaseCreateDraftSequence 创建草稿的三步顺序与参数。
func TestSQLReleaseCreateDraftSequence(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, deleted_at, active_release_id FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectQuery("SELECT CAST(COALESCE(MAX(version), 0) AS SIGNED) AS max_version FROM catalog_product_releases WHERE product_id = ?").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(2)))
	mock.ExpectExec("INSERT INTO catalog_product_releases").
		WithArgs(uint64(9), uint32(3), []byte(`{"name":"S1"}`), sqlmock.AnyArg(),
			sql.NullInt64{Int64: 42, Valid: true}, "首发").
		WillReturnResult(sqlmock.NewResult(17, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("draft"))

	got, err := repo.CreateDraft(context.Background(), 42, catalog.ReleaseCreateInput{
		ProductID: 9,
		Snapshot:  []byte(`{"name":"S1"}`),
		Note:      "首发",
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if got.ID != 17 || got.Version != 3 || got.Status != catalog.ReleaseStatusDraft {
		t.Fatalf("返回值错误: %+v", got)
	}
	mustMet(t, mock)
}

// TestSQLReleaseCreateDraftRejectsDeletedProduct 软删商品不得生成新版本。
//
// 软删商品已从售卖与站点路径消失，新版本没有任何读路径会用，
// 却会永久留在版本历史里，让「这个商品有几版」变成误导。
func TestSQLReleaseCreateDraftRejectsDeletedProduct(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), testTime, nil))
	mock.ExpectRollback()

	_, err := repo.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{
		ProductID: 9, Snapshot: []byte(`{"a":1}`),
	})
	if !errors.Is(err, catalog.ErrProductNotFound) {
		t.Fatalf("应返回 ErrProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseCreateDraftProductMissing 商品不存在 → ErrProductNotFound（不发出 INSERT）。
func TestSQLReleaseCreateDraftProductMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(99)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	_, err := repo.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{
		ProductID: 99, Snapshot: []byte(`{"a":1}`),
	})
	if !errors.Is(err, catalog.ErrProductNotFound) {
		t.Fatalf("应返回 ErrProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseCreateDraftDuplicateVersion 1062 必须翻译成版本号冲突哨兵。
func TestSQLReleaseCreateDraftDuplicateVersion(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectQuery("MAX(version)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(0)))
	mock.ExpectExec("INSERT INTO catalog_product_releases").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry '9-1' for key 'uk_product_version'"})
	mock.ExpectRollback()

	_, err := repo.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{
		ProductID: 9, Snapshot: []byte(`{"a":1}`),
	})
	if !errors.Is(err, catalog.ErrReleaseVersionConflict) {
		t.Fatalf("应返回 ErrReleaseVersionConflict，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseCreateDraftVersionOverflow 版本号异常（>= uint32 上限）必须拒绝。
func TestSQLReleaseCreateDraftVersionOverflow(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectQuery("MAX(version)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(4294967295)))
	mock.ExpectRollback()

	_, err := repo.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{
		ProductID: 9, Snapshot: []byte(`{"a":1}`),
	})
	if err == nil {
		t.Fatal("版本号溢出应报错")
	}
	mustMet(t, mock)
}

// ── Publish ──

// TestSQLReleasePublishSequence 发布的六步顺序与参数。
//
// 参数顺序是本用例的核心：supersede 的 (superseded_by, product_id, id)
// 错位会让「商品 A 的旧版本被商品 B 的新版本替代」。
func TestSQLReleasePublishSequence(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	// 1. 行锁读发布包（status=approved）
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("approved"))
	// 2. 商品行锁读（active_release_id = 上一版 12）
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, sql.NullInt64{Int64: 12, Valid: true}))
	// 3. 目标标 published
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'published'").
		WithArgs(sqlmock.AnyArg(), uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 4. 其它 published 标 superseded：(superseded_by=17, product_id=9, id<>17)
	mock.ExpectExec("SET status = 'superseded', superseded_by = ?").
		WithArgs(uint64(17), uint64(9), uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 5. 切 active_release_id
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ? WHERE id = ?").
		WithArgs(uint64(17), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// 6a. 清理旧灰度
	mock.ExpectExec("DELETE FROM marketing_release_rollouts WHERE release_id = ?").
		WithArgs(uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 6b. 插入新灰度（percentage=5 → scope_type=percent）
	mock.ExpectExec("INSERT INTO marketing_release_rollouts").
		WithArgs(uint64(17), "percent", nil, uint8(5)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	// 7a. 取管理员昵称
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"username", "nickname"}).AddRow("zhangsan", sql.NullString{String: "张三", Valid: true}))
	// 7b. 追加发布事件
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WithArgs(uint64(17), uint64(9), "published",
			sql.NullInt64{Int64: 42, Valid: true}, "张三",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("published"))

	got, err := repo.Publish(context.Background(), 42, 17, catalog.ReleasePublishInput{
		Rollout: &catalog.ReleaseRollout{Strategy: catalog.RolloutPercentage, Percentage: 5},
	})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got.Status != catalog.ReleaseStatusPublished {
		t.Fatalf("状态应为 published，实际 %s", got.Status)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishRejectsDraft draft 版本不得发布：**任何 UPDATE 都不应发出**。
//
// 状态判定必须在 SQL 之前：语句本身不带状态白名单，一旦发出就会把一份
// 未审批的快照切成线上配置。
func TestSQLReleasePublishRejectsDraft(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("draft"))
	mock.ExpectRollback()

	_, err := repo.Publish(context.Background(), 1, 17, catalog.ReleasePublishInput{})
	if !errors.Is(err, catalog.ErrReleaseNotPublishable) {
		t.Fatalf("应返回 ErrReleaseNotPublishable，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishRejectsAlreadyCurrent 目标已是当前版本 → 不得先 UPDATE 再报错。
//
// 判定必须在「标 published」之前：否则会把一条已生效的版本先改一次，
// 白白刷新 published_at，让审计分不清真实上线时间。
func TestSQLReleasePublishRejectsAlreadyCurrent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("approved"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, sql.NullInt64{Int64: 17, Valid: true}))
	mock.ExpectRollback()

	_, err := repo.Publish(context.Background(), 1, 17, catalog.ReleasePublishInput{})
	if !errors.Is(err, catalog.ErrReleaseAlreadyCurrent) {
		t.Fatalf("应返回 ErrReleaseAlreadyCurrent，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishReleaseMissing 发布包不存在 → ErrReleaseRecordNotFound。
func TestSQLReleasePublishReleaseMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(99)).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()

	_, err := repo.Publish(context.Background(), 1, 99, catalog.ReleasePublishInput{})
	if !errors.Is(err, catalog.ErrReleaseRecordNotFound) {
		t.Fatalf("应返回 ErrReleaseRecordNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishProductDeleted 商品已软删 → ErrReleaseProductNotFound。
func TestSQLReleasePublishProductDeleted(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("approved"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), testTime, nil))
	mock.ExpectRollback()

	_, err := repo.Publish(context.Background(), 1, 17, catalog.ReleasePublishInput{})
	if !errors.Is(err, catalog.ErrReleaseProductNotFound) {
		t.Fatalf("应返回 ErrReleaseProductNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishNoRolloutDeletesOnly 不传灰度时只删不插（= 全量）。
//
// 残留一条百分比规则会让刚发布的版本仍只对部分用户生效。
func TestSQLReleasePublishNoRolloutDeletesOnly(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("approved"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'published'").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SET status = 'superseded'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ?").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM marketing_release_rollouts").
		WithArgs(uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 不期望任何 INSERT INTO marketing_release_rollouts
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users").
		WillReturnError(sql.ErrNoRows) // 管理员已被删除：不阻断，账本用空名
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WithArgs(uint64(17), uint64(9), "published",
			sql.NullInt64{Int64: 42, Valid: true}, "",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("published"))

	if _, err := repo.Publish(context.Background(), 42, 17, catalog.ReleasePublishInput{}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleasePublishWhitelistRollout 白名单灰度落库：scope_type=user + JSON 数组。
func TestSQLReleasePublishWhitelistRollout(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("approved"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'published'").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SET status = 'superseded'").
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ?").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM marketing_release_rollouts").
		WithArgs(uint64(17)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO marketing_release_rollouts").
		WithArgs(uint64(17), "user", []byte(`[3,5]`), uint8(100)).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("published"))

	if _, err := repo.Publish(context.Background(), 42, 17, catalog.ReleasePublishInput{
		Rollout: &catalog.ReleaseRollout{
			Strategy: catalog.RolloutWhitelist, Percentage: 100,
			WhitelistUserIDs: []uint64{3, 5},
		},
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	mustMet(t, mock)
}

// ── Rollback ──

// TestSQLReleaseRollbackSequence 回滚的步骤：不要求 approved 状态 + 写原因 + rolled_back 事件。
func TestSQLReleaseRollbackSequence(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	// 目标是一个已 superseded 的历史版本
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(releaseWriteRowWithID(11, "superseded"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, sql.NullInt64{Int64: 17, Valid: true}))
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'published'").
		WithArgs(sqlmock.AnyArg(), uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SET status = 'superseded'").
		WithArgs(uint64(11), uint64(9), uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ?").
		WithArgs(uint64(11), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM marketing_release_rollouts").
		WithArgs(uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users").
		WillReturnError(sql.ErrNoRows)
	// 事件类型必须是 rolled_back（不是 published）
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WithArgs(uint64(11), uint64(9), "rolled_back",
			sql.NullInt64{Int64: 42, Valid: true}, "",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"上线后价格异常，回退上一版", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	// 最后把原因写进目标版本
	mock.ExpectExec("UPDATE catalog_product_releases SET reason = ?").
		WithArgs("上线后价格异常，回退上一版", uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(11)).
		WillReturnRows(releaseWriteRowWithID(11, "published"))

	if _, err := repo.Rollback(context.Background(), 42, 11, "上线后价格异常，回退上一版"); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseRollbackAlreadyCurrent 回滚到当前版本 → ErrReleaseAlreadyCurrent。
func TestSQLReleaseRollbackAlreadyCurrent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("published"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, sql.NullInt64{Int64: 17, Valid: true}))
	mock.ExpectRollback()

	_, err := repo.Rollback(context.Background(), 1, 17, "配置回退到上一版")
	if !errors.Is(err, catalog.ErrReleaseAlreadyCurrent) {
		t.Fatalf("应返回 ErrReleaseAlreadyCurrent，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseRollbackRejectsNeverLive 回滚未生效过的版本：**任何 UPDATE 都不应发出**。
//
// 缺陷背景（2026-11-21 修复）：Rollback 刻意不要求 approved，但若连
// 「曾生效过」也不要求，一条 draft 快照就能经 rollback 直接切成线上配置——
// 绕过 spec 明文规定的「未审批通过的发布包不可发布」。语句本身不带状态
// 白名单，只要发出就会生效，因此判定必须在 SQL 之前。
func TestSQLReleaseRollbackRejectsNeverLive(t *testing.T) {
	for _, dbStatus := range []string{"draft", "reviewing", "approved", "scheduled"} {
		t.Run(dbStatus, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newCatalogReleaseWriteRepo(t, db)

			mock.ExpectBegin()
			mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
				WithArgs(uint64(17)).
				WillReturnRows(releaseWriteRow(dbStatus))
			mock.ExpectRollback()

			_, err := repo.Rollback(context.Background(), 1, 17, "配置回退到上一版")
			if !errors.Is(err, catalog.ErrReleaseNotRollbackable) {
				t.Fatalf("%s 回滚应返回 ErrReleaseNotRollbackable，实际 %v", dbStatus, err)
			}
			mustMet(t, mock) // 没有 ExpectExec = 没有 UPDATE
		})
	}
}

// TestSQLReleaseRollbackAllowsOffline 已下线（offline）的历史版本可以回滚。
//
// 与 draft 用例成对：只测「拒绝」不够——把门禁写成恒 false 也能让那条测试
// 变绿，却会废掉回滚这个功能本身。
func TestSQLReleaseRollbackAllowsOffline(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_product_releases WHERE id = ? FOR UPDATE").
		WithArgs(uint64(11)).
		WillReturnRows(releaseWriteRowWithID(11, "offline"))
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, sql.NullInt64{Int64: 17, Valid: true}))
	mock.ExpectExec("UPDATE catalog_product_releases SET status = 'published'").
		WithArgs(sqlmock.AnyArg(), uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("SET status = 'superseded'").
		WithArgs(uint64(11), uint64(9), uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE catalog_products SET active_release_id = ?").
		WithArgs(uint64(11), uint64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM marketing_release_rollouts").
		WithArgs(uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT username, nickname FROM identity_admin_users").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectExec("INSERT INTO marketing_release_events").
		WithArgs(uint64(11), uint64(9), "rolled_back",
			sql.NullInt64{Int64: 42, Valid: true}, "",
			sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			"上线后价格异常，回退上一版", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE catalog_product_releases SET reason = ?").
		WithArgs("上线后价格异常，回退上一版", uint64(11)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(11)).
		WillReturnRows(releaseWriteRowWithID(11, "published"))

	if _, err := repo.Rollback(context.Background(), 42, 11, "上线后价格异常，回退上一版"); err != nil {
		t.Fatalf("offline 版本应允许回滚: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReleaseCreateDraftChecksumIsSHA256OfRawBytes checksum 必须是**提交字节**的 sha256。
//
// 本批要点要求「发布包的 manifest 要算 sha256」。此前的用例一律用
// `sqlmock.AnyArg()` 跳过这个参数，于是「算错了/算了别的字段」不会被发现：
// 而 checksum 是审批时比对「批下来的内容」与「实际落库的内容」的唯一依据。
//
// 口径与旧实现 `hash('sha256', json_encode($manifest, JSON_UNESCAPED_UNICODE))`
// 一致：对原样落库的那串字节求 sha256，**不得**先解码再重编码——重编码会改
// 键序与空白（`{ "name" : "S1" }` 会变成 `{"name":"S1"}`），checksum 随之失效。
func TestSQLReleaseCreateDraftChecksumIsSHA256OfRawBytes(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	// 刻意带多余空白与非字母键序：任何重编码都会改变字节。
	raw := []byte(`{ "name" : "S1" }`)
	const wantChecksum = "e1969286d752dbe045860a7a5195d3f1a31e7864627eef77518bc7fd484b3c84"

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, deleted_at, active_release_id FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).AddRow(uint64(9), nil, nil))
	mock.ExpectQuery("MAX(version)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(0)))
	mock.ExpectExec("INSERT INTO catalog_product_releases").
		// 第三个参数是 manifest 原文、第四个是 checksum：两者都按字面断言。
		WithArgs(uint64(9), uint32(1), raw, wantChecksum,
			sql.NullInt64{Int64: 7, Valid: true}, "").
		WillReturnResult(sqlmock.NewResult(17, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("draft"))

	if _, err := repo.CreateDraft(context.Background(), 7, catalog.ReleaseCreateInput{
		ProductID: 9,
		Snapshot:  raw,
	}); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	mustMet(t, mock)
}

// TestReleaseComputeChecksumMatchesKnownVectors 域层 checksum 与已知向量一致。
//
// 钉死口径本身（而非仅「两个值不同」）：`{"a":1}` 的 sha256 是常量，
// 一旦有人把实现换成「先 json.Marshal(map) 再哈希」，这条会立刻变红。
func TestReleaseComputeChecksumMatchesKnownVectors(t *testing.T) {
	cases := []struct{ raw, want string }{
		{`{"a":1}`, "015abd7f5cc57a2dd94b7590f04ad8084273905ee33ec5cebeae62276a97f862"},
		{`{"name":"S1"}`, "535296f3fafeeb33a97b1c0aa02f020367855d9bcf15acd2a9d302f3ea59dd0e"},
	}
	for _, tc := range cases {
		if got := catalog.ComputeReleaseChecksum([]byte(tc.raw)); got != tc.want {
			t.Errorf("ComputeReleaseChecksum(%s) = %s，期望 %s", tc.raw, got, tc.want)
		}
	}
}

// ── 读回的错误路径 ──

// TestSQLReleaseGetIllegalStatus 回读时非法状态必须显式报错（不是猜一个默认值）。
func TestSQLReleaseGetIllegalStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCatalogReleaseWriteRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM catalog_products WHERE id = ? FOR UPDATE").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows(productLockColumns()).
			AddRow(uint64(9), nil, nil))
	mock.ExpectQuery("MAX(version)").
		WithArgs(uint64(9)).
		WillReturnRows(sqlmock.NewRows([]string{"max_version"}).AddRow(int64(0)))
	mock.ExpectExec("INSERT INTO catalog_product_releases").
		WillReturnResult(sqlmock.NewResult(17, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT id, product_id, version, manifest_json").
		WithArgs(uint64(17)).
		WillReturnRows(releaseWriteRow("bogus_status"))

	_, err := repo.CreateDraft(context.Background(), 1, catalog.ReleaseCreateInput{
		ProductID: 9, Snapshot: []byte(`{"a":1}`),
	})
	if err == nil {
		t.Fatal("非法状态应报错")
	}
	mustMet(t, mock)
}
