package adapter

// 营销与场景配置适配器的 sqlmock 单测。
//
// # 断言对象
//
// 每个方法钉死三件事（同 notification_notice_test.go 的口径）：
//   - SQL 文本的**语义承载片段**（UNION / GROUP_CONCAT / CASE 状态机 /
//     LEFT JOIN 的 MIN 子查询 / 参数化占位符）；
//   - 参数顺序与取值（归属条件必须是 WHERE 的一部分，不能只看客户端参数）；
//   - 扫描目标（列顺序漂移会把 name 读进 weekdays 而无人察觉）。
//
// # 重点覆盖的缺陷类型
//
//  1. **回执的 CAS 条件**：`status <> 'delivered'` / `status IN (...)` 是
//     「幂等 + 不倒退」的唯一实现处。少写一个条件会让迟到的失败回执推翻
//     已送达的任务（用户其实收到了却被标成失败）。
//  2. **回执归属**：`r.audience='customer' AND r.account_id=?` 必须出现在
//     WHERE 里——漏掉它，任意一把开放 API 密钥都能改别人的投递状态。
//  3. **1062 翻译**：场景创建撞唯一键必须变成 `ErrSceneExists`（409），
//     不能穿透成 500。
//  4. **RowsAffected=0 的双重含义**：活动创建时 0 行 = 券模板不存在（422）；
//     回执迁移 0 行 = 重复或冲突（仍 204）。两者都不能报错兜底。
//  5. **user_id = 0**：必须直接报错，不得发起查询。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/notification"
)

// newMarketingRepoMust 构造适配器；失败即终止用例。
func newMarketingRepoMust(t *testing.T, db *sql.DB) *NotificationMarketingRepo {
	t.Helper()
	repo, err := NewNotificationMarketingRepo(db)
	if err != nil {
		t.Fatalf("NewNotificationMarketingRepo: %v", err)
	}
	return repo
}

// ── 构造与护栏 ──────────────────────────────────────────────────────────

// TestNewNotificationMarketingRepoRejectsNilDB 验证 fail-closed。
func TestNewNotificationMarketingRepoRejectsNilDB(t *testing.T) {
	if _, err := NewNotificationMarketingRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒绝")
	}
}

// TestMarketingRepoReadyGuard 验证零值适配器不 panic 而是报错。
func TestMarketingRepoReadyGuard(t *testing.T) {
	var repo NotificationMarketingRepo
	if _, _, err := repo.ListScenes(context.Background(),
		&notification.SceneQuery{Limit: 10}); err == nil {
		t.Fatal("零值适配器应报错")
	}
}

// TestMarketingRepoRejectsNilQuery 验证 nil 查询条件被拒绝（不 panic）。
func TestMarketingRepoRejectsNilQuery(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	ctx := context.Background()

	if _, _, err := repo.ListScenes(ctx, nil); err == nil {
		t.Fatal("nil 场景查询应被拒绝")
	}
	if _, _, err := repo.ListCouponCampaigns(ctx, nil); err == nil {
		t.Fatal("nil 活动查询应被拒绝")
	}
	if _, _, err := repo.ListPromotionAmbassadors(ctx, nil); err == nil {
		t.Fatal("nil 大使查询应被拒绝")
	}
	if _, err := repo.CreateScene(ctx, nil); err == nil {
		t.Fatal("nil 场景入参应被拒绝")
	}
	if _, err := repo.CreateCouponCampaign(ctx, nil); err == nil {
		t.Fatal("nil 活动入参应被拒绝")
	}
	if _, err := repo.CreatePromotionAmbassador(ctx, nil); err == nil {
		t.Fatal("nil 大使入参应被拒绝")
	}
	if _, err := repo.ApplyReceipt(ctx, nil); err == nil {
		t.Fatal("nil 回执入参应被拒绝")
	}
}

// TestMarketingRepoRejectsBadPaging 验证越界分页在边界处报错（不交给 MySQL）。
func TestMarketingRepoRejectsBadPaging(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	ctx := context.Background()

	cases := []*notification.SceneQuery{
		{Limit: 0},
		{Limit: -1},
		{Limit: 10, Offset: -1},
	}
	for _, q := range cases {
		if _, _, err := repo.ListScenes(ctx, q); err == nil {
			t.Fatalf("分页 %+v 应被拒绝", q)
		}
	}
}

// ── 场景 ────────────────────────────────────────────────────────────────

// sceneRowColumns 与 ListScenes 的扫描顺序一致。
var sceneRowColumns = []string{
	"audience", "scene_code", "config_updated_at", "has_config", "updated_at", "channels",
}

// TestMarketingRepoListScenes 钉死 UNION 归并、GROUP_CONCAT 与扫描映射。
func TestMarketingRepoListScenes(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	configAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	// 配置表**没有** `scene_code` 列（只有 `message_type`），这里必须钉住别名：
	// 少了 `message_type AS` 整条语句会以 1054 Unknown column 失败。
	mock.ExpectQuery("SELECT COUNT(*) FROM ( SELECT audience, message_type AS scene_code FROM notification_message_configurations UNION SELECT audience, scene_code FROM notification_message_scene_templates ) u").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(2)))

	// 列表必须含 UNION ALL 与 GROUP_CONCAT（前者保留只配了模板的场景，
	// 后者折叠渠道集合）。
	mock.ExpectQuery("SELECT audience, scene_code, MAX(CASE WHEN has_config = 1 THEN updated_at END) AS config_updated_at, MAX(has_config) AS has_config, MAX(updated_at) AS updated_at, GROUP_CONCAT(channel ORDER BY channel SEPARATOR ',') AS channels FROM ( SELECT audience AS audience, message_type AS scene_code").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(sceneRowColumns).
			AddRow("customer", "order_paid", configAt, true, configAt, "email,message").
			AddRow("customer", "ticket_reply", nil, false, configAt, "message"))

	items, total, err := repo.ListScenes(context.Background(), &notification.SceneQuery{Limit: 20})
	if err != nil {
		t.Fatalf("ListScenes: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("total/len = %d/%d", total, len(items))
	}
	// 列序漂移会让 audience 与 key 串位，这里逐字段断言。
	if items[0].Audience != notification.AudienceCustomer || items[0].Key != "order_paid" {
		t.Fatalf("第一行映射错误（扫描顺序漂移？）: %+v", items[0])
	}
	if !items[0].SecretsConfigured {
		t.Fatal("has_config=true 应映射为 secrets_configured")
	}
	// 库口径 message 必须翻译成契约口径 inapp。
	if len(items[0].Channels) != 2 ||
		items[0].Channels[0] != notification.SceneChannelEmail ||
		items[0].Channels[1] != notification.SceneChannelInApp {
		t.Fatalf("channels = %v，期望 [email inapp]（库 message → 契约 inapp）", items[0].Channels)
	}
	// 名称回落为 key（密文不可解，见域层文件头错配 2）。
	if items[1].Name != "ticket_reply" {
		t.Fatalf("name = %q，期望回落为 key", items[1].Name)
	}
	if items[1].SecretsConfigured {
		t.Fatal("has_config=false 不应是 secrets_configured")
	}
	if items[1].UpdatedAt.IsZero() {
		t.Fatal("updated_at 取自模板行，不应为零值")
	}
	mustMet(t, mock)
}

// TestMarketingRepoListScenesAudienceFilter 验证受众过滤进 WHERE 且参数重复两次。
func TestMarketingRepoListScenesAudienceFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	audience := notification.AudienceAdmin

	mock.ExpectQuery("FROM notification_message_configurations WHERE 1=1 AND audience = ? UNION SELECT audience, scene_code FROM notification_message_scene_templates WHERE 1=1 AND audience = ?").
		WithArgs("admin", "admin").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(0)))

	mock.ExpectQuery("GROUP BY audience, scene_code ORDER BY audience, scene_code LIMIT ? OFFSET ?").
		WithArgs("admin", "admin", int32(15), int32(15)).
		WillReturnRows(sqlmock.NewRows(sceneRowColumns))

	items, total, err := repo.ListScenes(context.Background(), &notification.SceneQuery{
		Audience: &audience,
		Limit:    15,
		Offset:   15,
	})
	if err != nil {
		t.Fatalf("ListScenes: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("空结果映射错误: %d/%d", total, len(items))
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreateSceneDuplicateIs409Sentinel 验证 1062 翻译成域哨兵。
func TestMarketingRepoCreateSceneDuplicateIs409Sentinel(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectExec("INSERT INTO notification_message_configurations (audience, message_type, configuration_encrypted, revision, created_at, updated_at) VALUES (?, ?, ?, 1, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))").
		WithArgs("customer", "order_paid", "enc:v1:{}").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'customer-order_paid'"})

	_, err := repo.CreateScene(context.Background(), &notification.MessageSceneCreate{
		Audience:               notification.AudienceCustomer,
		Key:                    "order_paid",
		Name:                   "支付成功",
		Channels:               []notification.Channel{notification.ChannelMessage},
		ConfigurationEncrypted: "enc:v1:{}",
	})
	if !errors.Is(err, notification.ErrSceneExists) {
		t.Fatalf("err = %v，期望 ErrSceneExists（409 语义）", err)
	}
	// 错误文本**不得**含驱动原文（1062 的消息里有冲突键值）。
	if strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("错误文本泄露了驱动原文: %v", err)
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreateSceneRejectsEmptyCipher 验证空密文在适配器层也被拒（兜底）。
func TestMarketingRepoCreateSceneRejectsEmptyCipher(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	// 不给 mock 设期望：一旦发出 SQL 会以 unexpected call 失败。
	_, err := repo.CreateScene(context.Background(), &notification.MessageSceneCreate{
		Audience: notification.AudienceCustomer,
		Key:      "order_paid",
		Name:     "支付成功",
		Channels: []notification.Channel{notification.ChannelMessage},
	})
	if err == nil {
		t.Fatal("空密文应被拒绝（绝不回退明文入库）")
	}
}

// ── 发券活动 ────────────────────────────────────────────────────────────

// campaignRowColumns 与 ListCouponCampaigns 的扫描顺序一致。
var campaignRowColumns = []string{
	"id", "name", "weekdays", "trigger_time", "status",
	"last_dispatched_at", "created_at", "last_coupon_template_id", "dispatched_total",
}

// TestMarketingRepoListCouponCampaigns 钉死派生列与扫描映射。
func TestMarketingRepoListCouponCampaigns(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	createdAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	lastAt := time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_coupon_campaigns").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(1)))

	// 派生列的两个子查询都必须过滤 deleted_at（软删的券不计入统计）。
	mock.ExpectQuery("COALESCE((SELECT cp.id FROM billing_coupons cp WHERE cp.coupon_campaign_id = c.id AND cp.deleted_at IS NULL ORDER BY cp.id DESC LIMIT 1), 0) AS last_coupon_template_id").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(campaignRowColumns).
			AddRow(uint64(9), "周末券", []byte(`[1,5]`), "18:00:00", int8(1),
				lastAt, createdAt, uint64(77), int64(3)))

	items, total, err := repo.ListCouponCampaigns(context.Background(),
		&notification.CouponCampaignQuery{Limit: 20})
	if err != nil {
		t.Fatalf("ListCouponCampaigns: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("total/len = %d/%d", total, len(items))
	}
	item := items[0]
	if item.ID != 9 || item.Name != "周末券" {
		t.Fatalf("基础字段映射错误: %+v", item)
	}
	// weekdays JSON → 升序 uint8；HH:mm:ss → HH:mm。
	if len(item.Weekdays) != 2 || item.Weekdays[0] != 1 || item.Weekdays[1] != 5 {
		t.Fatalf("weekdays = %v", item.Weekdays)
	}
	if item.TriggerTime != "18:00" {
		t.Fatalf("trigger_time = %q，期望归一为 18:00", item.TriggerTime)
	}
	if !item.Enabled {
		t.Fatal("status=1 应映射为 enabled")
	}
	if item.CouponID != 77 {
		t.Fatalf("coupon_id = %d，期望从最近券反推的 77", item.CouponID)
	}
	if item.DispatchedTotal != 3 {
		t.Fatalf("dispatched_total = %d", item.DispatchedTotal)
	}
	if item.LastDispatchedAt == nil || !item.LastDispatchedAt.Equal(lastAt) {
		t.Fatalf("last_dispatched_at 不符: %+v", item.LastDispatchedAt)
	}
	// audience 恒为 all（表无定向列）。
	if item.Audience != "all" {
		t.Fatalf("audience = %q", item.Audience)
	}
	mustMet(t, mock)
}

// TestMarketingRepoListCouponCampaignsBadTrigger 验证库里非法时刻报错而不是回落默认值。
func TestMarketingRepoListCouponCampaignsBadTrigger(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_coupon_campaigns").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(1)))
	mock.ExpectQuery("FROM billing_coupon_campaigns c ORDER BY c.sort_order DESC").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(campaignRowColumns).
			AddRow(uint64(9), "坏数据", []byte(`[1]`), "99:99", int8(1),
				nil, time.Now().UTC(), uint64(0), int64(0)))

	_, _, err := repo.ListCouponCampaigns(context.Background(),
		&notification.CouponCampaignQuery{Limit: 20})
	if err == nil {
		t.Fatal("非法时刻应报错（静默回落会让运营看到「配置正确」却永不触发）")
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreateCouponCampaignCopiesFromTemplate 验证 INSERT ... SELECT。
func TestMarketingRepoCreateCouponCampaignCopiesFromTemplate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	createdAt := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)

	// 面额必须来自券模板：INSERT ... SELECT 里的 cp.* 列是唯一来源。
	mock.ExpectExec("INSERT INTO billing_coupon_campaigns (name, description, weekdays, trigger_time, issue_quantity, valid_duration_hours, discount_scope, discount_type, discount_value_cents, discount_percent_bp, min_amount_cents, max_discount_amount_cents, billing_cycles, product_ids, requires_product_ids, first_order_only, only_old_client, is_discount, per_user_limit, status, sort_order, created_at, updated_at) SELECT ?, cp.description, CAST(? AS JSON), ?, 1, NULL, cp.discount_scope, cp.discount_type, cp.discount_value_cents, cp.discount_percent_bp").
		WithArgs("周末券", "[1,5]", "18:00", int8(1), uint64(3)).
		WillReturnResult(sqlmock.NewResult(11, 1))

	mock.ExpectQuery("WHERE c.id = ?").
		WithArgs(uint64(11)).
		WillReturnRows(sqlmock.NewRows(campaignRowColumns).
			// 回读时该活动还没有券：last_coupon_template_id 子查询取不到行 → 0。
			AddRow(uint64(11), "周末券", []byte(`[1,5]`), "18:00", int8(1),
				nil, createdAt, uint64(0), int64(0)))

	created, err := repo.CreateCouponCampaign(context.Background(), &notification.CouponCampaignCreate{
		Name:        "周末券",
		CouponID:    3,
		Weekdays:    []uint8{1, 5},
		TriggerTime: "18:00",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateCouponCampaign: %v", err)
	}
	if created.ID != 11 || created.Name != "周末券" {
		t.Fatalf("回读映射错误: %+v", created)
	}
	// 回读时该活动还没有券 → coupon_id 反推为 0（handler 用入参补齐）。
	if created.CouponID != 0 {
		t.Fatalf("coupon_id = %d，期望 0（尚未生成券）", created.CouponID)
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreateCouponCampaignTemplateMissingIs422 验证 RowsAffected=0 的语义。
func TestMarketingRepoCreateCouponCampaignTemplateMissingIs422(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectExec("FROM billing_coupons cp WHERE cp.id = ? AND cp.deleted_at IS NULL").
		WithArgs("周末券", "[1]", "18:00", int8(0), uint64(999)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	_, err := repo.CreateCouponCampaign(context.Background(), &notification.CouponCampaignCreate{
		Name:        "周末券",
		CouponID:    999,
		Weekdays:    []uint8{1},
		TriggerTime: "18:00",
	})
	if !errors.Is(err, notification.ErrCouponTemplateNotFound) {
		t.Fatalf("err = %v，期望 ErrCouponTemplateNotFound", err)
	}
	mustMet(t, mock)
}

// ── 推广大使 ────────────────────────────────────────────────────────────

// ambassadorRowColumns 与 ListPromotionAmbassadors 的扫描顺序一致。
var ambassadorRowColumns = []string{
	"id", "name", "reward_rate_bp", "renewal_reward_rate_bp",
	"status", "remark", "created_at", "updated_at",
	"user_id", "account", "display_name", "phone_masked", "customer_type",
}

// TestMarketingRepoListPromotionAmbassadors 钉死 LEFT JOIN 与「NULL 会员」映射。
func TestMarketingRepoListPromotionAmbassadors(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("SELECT COUNT(*) FROM marketing_promotion_ambassadors").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(2)))

	// MIN 子查询是「一个档位只出现一次」的唯一保证（多会员共享档位时不重复行）。
	mock.ExpectQuery("LEFT JOIN identity_users AS u ON u.id = ( SELECT MIN(u2.id) FROM identity_users u2 WHERE u2.promotion_ambassador_id = a.id AND u2.deleted_at IS NULL )").
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(ambassadorRowColumns).
			AddRow(uint64(1), "张三", uint32(500), uint32(300), true, nil, now, now,
				uint64(42), "13800000000", "张三", "138****0000", "personal").
			AddRow(uint64(2), "李四", uint32(100), uint32(100), false, nil, now, now,
				nil, nil, nil, nil, nil))

	items, total, err := repo.ListPromotionAmbassadors(context.Background(),
		&notification.AmbassadorQuery{Limit: 20})
	if err != nil {
		t.Fatalf("ListPromotionAmbassadors: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("total/len = %d/%d", total, len(items))
	}
	if items[0].User == nil || items[0].User.ID != 42 || items[0].User.Account != "13800000000" {
		t.Fatalf("指派会员映射错误: %+v", items[0].User)
	}
	if items[0].User.PhoneMasked != "138****0000" {
		t.Fatalf("phone_masked = %q", items[0].User.PhoneMasked)
	}
	// 无指派：User 必须为 nil（handler 负责渲染成零值对象）。
	if items[1].User != nil {
		t.Fatalf("无指派档位的 User 应为 nil: %+v", items[1].User)
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreatePromotionAmbassadorUserMissing 验证会员不存在时的域哨兵。
func TestMarketingRepoCreatePromotionAmbassadorUserMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectQuery("SELECT id, account, display_name, phone_masked, customer_type FROM identity_users WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(999)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.CreatePromotionAmbassador(context.Background(),
		&notification.AmbassadorCreate{UserID: 999, RebateBp: 500})
	if !errors.Is(err, notification.ErrAmbassadorUserNotFound) {
		t.Fatalf("err = %v，期望 ErrAmbassadorUserNotFound", err)
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreatePromotionAmbassadorDuplicateName 验证名称判重是 409 语义。
func TestMarketingRepoCreatePromotionAmbassadorDuplicateName(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectQuery("SELECT id, account, display_name, phone_masked, customer_type FROM identity_users").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(42), "13800000000", "张三", "138****0000", "personal"))
	mock.ExpectQuery("SELECT COUNT(*) FROM marketing_promotion_ambassadors WHERE name = ?").
		WithArgs("张三").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(1)))

	_, err := repo.CreatePromotionAmbassador(context.Background(),
		&notification.AmbassadorCreate{UserID: 42, RebateBp: 500})
	if !errors.Is(err, notification.ErrAmbassadorNameExists) {
		t.Fatalf("err = %v，期望 ErrAmbassadorNameExists（409）", err)
	}
	mustMet(t, mock)
}

// TestMarketingRepoCreatePromotionAmbassadorSuccess 验证创建与回读的扫描。
func TestMarketingRepoCreatePromotionAmbassadorSuccess(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	now := time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("FROM identity_users WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account", "display_name", "phone_masked", "customer_type"}).
			AddRow(uint64(42), "13800000000", "张三", "138****0000", "personal"))
	mock.ExpectQuery("SELECT COUNT(*) FROM marketing_promotion_ambassadors WHERE name = ?").
		WithArgs("张三").
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(int64(0)))
	// 两个比率写成同值（契约只有一个 rebate_bp）。
	mock.ExpectExec("INSERT INTO marketing_promotion_ambassadors (name, reward_rate_bp, renewal_reward_rate_bp, status, remark, created_at, updated_at) VALUES (?, ?, ?, 1, NULL, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))").
		WithArgs("张三", uint32(500), uint32(500)).
		WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectQuery("WHERE a.id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows(ambassadorRowColumns).
			AddRow(uint64(7), "张三", uint32(500), uint32(500), true, nil, now, now,
				nil, nil, nil, nil, nil))

	created, err := repo.CreatePromotionAmbassador(context.Background(),
		&notification.AmbassadorCreate{UserID: 42, RebateBp: 500})
	if err != nil {
		t.Fatalf("CreatePromotionAmbassador: %v", err)
	}
	if created.ID != 7 || created.Name != "张三" {
		t.Fatalf("回读映射错误: %+v", created)
	}
	if created.RewardRateBp != 500 || created.RenewalRewardRateBp != 500 {
		t.Fatalf("两个比率应同值: %+v", created)
	}
	// 指派关系没有落库（跨域写权），但响应必须带上已校验的会员。
	if created.User == nil || created.User.ID != 42 {
		t.Fatalf("创建响应应回显会员: %+v", created.User)
	}
	mustMet(t, mock)
}

// ── 渠道回执 ────────────────────────────────────────────────────────────

// ownedDeliveryQuery 是回执归属查询的语义片段（三处断言共用）。
const ownedDeliveryQuery = "SELECT d.status FROM notification_message_deliveries d JOIN notification_message_recipients r ON r.id = d.recipient_id WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?"

// TestMarketingRepoReceiptDeliveredApplied 验证 delivered 的 CAS 与参数顺序。
func TestMarketingRepoReceiptDeliveredApplied(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	// 归属条件与状态白名单必须在这**同一条 UPDATE** 里：分成「前置 SELECT 校验
	// + 裸 UPDATE」会让两条语句之间的窗口与「有人删掉前置读」都成为越权写入口。
	mock.ExpectExec("UPDATE notification_message_deliveries d JOIN notification_message_recipients r ON r.id = d.recipient_id SET d.status = 'delivered', d.error_code = '', d.lease_key = '', d.lease_until = NULL, d.updated_at = CURRENT_TIMESTAMP(3) WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ? AND d.status <> 'delivered'").
		WithArgs(uint64(55), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	outcome, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     42,
		Status:     notification.ReceiptDelivered,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if outcome != notification.ReceiptApplied {
		t.Fatalf("outcome = %v，期望 Applied", outcome)
	}
	mustMet(t, mock)
}

// TestMarketingRepoReceiptFailedCASOnlyFromNonTerminal 验证 failed 的 CAS 白名单。
//
// 这是「不倒退」的唯一实现处：少一个 status 条件就会让迟到的失败回执
// 推翻已送达的任务。
func TestMarketingRepoReceiptFailedCASOnlyFromNonTerminal(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	// 占位符顺序：error_code（SET）→ d.id → r.account_id（WHERE）。
	mock.ExpectExec("UPDATE notification_message_deliveries d JOIN notification_message_recipients r ON r.id = d.recipient_id SET d.status = 'failed', d.error_code = ?, d.lease_key = '', d.lease_until = NULL, d.updated_at = CURRENT_TIMESTAMP(3) WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ? AND d.status IN ('pending', 'processing', 'accepted')").
		WithArgs(notification.ReceiptFailureCode, uint64(55), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	outcome, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     42,
		Status:     notification.ReceiptFailed,
		Reason:     "provider timeout",
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if outcome != notification.ReceiptApplied {
		t.Fatalf("outcome = %v", outcome)
	}
	mustMet(t, mock)
}

// TestMarketingRepoReceiptDuplicateIsClassified 验证重复上报分类为 Duplicate（仍 204）。
func TestMarketingRepoReceiptDuplicateIsClassified(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	// 已是 delivered：CAS 影响 0 行。
	mock.ExpectExec("WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ? AND d.status <> 'delivered'").
		WithArgs(uint64(55), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 读回用于分类。
	mock.ExpectQuery(ownedDeliveryQuery).
		WithArgs(uint64(55), uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("delivered"))

	outcome, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     42,
		Status:     notification.ReceiptDelivered,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if outcome != notification.ReceiptDuplicate {
		t.Fatalf("outcome = %v，期望 Duplicate", outcome)
	}
	mustMet(t, mock)
}

// TestMarketingRepoReceiptFailedOnDeliveredIsIgnored 验证失败回执不能推翻已送达。
func TestMarketingRepoReceiptFailedOnDeliveredIsIgnored(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectExec("WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ? AND d.status IN ('pending', 'processing', 'accepted')").
		WithArgs(notification.ReceiptFailureCode, uint64(55), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(ownedDeliveryQuery).
		WithArgs(uint64(55), uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"status"}).AddRow("delivered"))

	outcome, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     42,
		Status:     notification.ReceiptFailed,
	})
	if err != nil {
		t.Fatalf("ApplyReceipt: %v", err)
	}
	if outcome != notification.ReceiptIgnored {
		t.Fatalf("outcome = %v，期望 Ignored（不倒退）", outcome)
	}
	mustMet(t, mock)
}

// TestMarketingRepoReceiptNotOwnedIs404 验证归属不符 / 不存在都是 ErrDeliveryNotFound。
//
// 场景：UPDATE 因归属条件不匹配而 0 行，读回也取不到行 → 404。
func TestMarketingRepoReceiptNotOwnedIs404(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectExec("WHERE d.id = ? AND r.audience = 'customer' AND r.account_id = ?").
		WithArgs(uint64(55), uint64(43)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(ownedDeliveryQuery).
		WithArgs(uint64(55), uint64(43)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     43,
		Status:     notification.ReceiptDelivered,
	})
	if !errors.Is(err, notification.ErrDeliveryNotFound) {
		t.Fatalf("err = %v，期望 ErrDeliveryNotFound", err)
	}
	mustMet(t, mock)
}

// TestMarketingRepoReceiptZeroUserID 验证 0 归属用户直接报错且不发任何查询。
func TestMarketingRepoReceiptZeroUserID(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newMarketingRepoMust(t, db)
	// 不给 mock 设期望：一旦查询发出会以 unexpected call 失败。
	_, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     0,
		Status:     notification.ReceiptDelivered,
	})
	if err == nil {
		t.Fatal("user_id=0 应被拒绝（会把鉴权故障伪装成「没有数据」）")
	}
}

// TestMarketingRepoReceiptDBErrorNotSwallowed 验证 DB 故障不被吞成 204。
func TestMarketingRepoReceiptDBErrorNotSwallowed(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newMarketingRepoMust(t, db)

	mock.ExpectExec("UPDATE notification_message_deliveries d JOIN notification_message_recipients r").
		WithArgs(uint64(55), uint64(42)).
		WillReturnError(errors.New("db: 连接断开"))

	_, err := repo.ApplyReceipt(context.Background(), &notification.ReceiptInput{
		DeliveryID: 55,
		UserID:     42,
		Status:     notification.ReceiptDelivered,
	})
	if err == nil {
		t.Fatal("DB 故障必须报错（不得吞成 204）")
	}
	if errors.Is(err, notification.ErrDeliveryNotFound) {
		t.Fatal("DB 故障不得伪装成 404")
	}
	mustMet(t, mock)
}
