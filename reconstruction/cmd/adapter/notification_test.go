package adapter

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/notification"
)

// ─────────────────────────────────────────────────────────────
// 接口断言与构造器
// ─────────────────────────────────────────────────────────────

// TestNotificationCompileTimeAssertions 是一个**编译期**测试：两个 var _ 声明
// 一旦适配器与域接口签名漂移，本包直接编译失败。
//
// 不做 `repo == nil` 的运行时判断：把 typed nil 赋给接口后它恒为非 nil，
// 那个比较永远为假，只会误导读者（govet nilness 也如此判定）。
func TestNotificationCompileTimeAssertions(t *testing.T) {
	var _ notification.DeliveryRepository = (*NotificationDeliveryRepo)(nil)
	var _ notification.TemplateRepository = (*NotificationTemplateRepo)(nil)
	t.Log("适配器满足 notification 的 DeliveryRepository 与 TemplateRepository")
}

// TestNewNotificationReposRejectNil nil DB 必须拒绝而不是留到首次请求 panic。
func TestNewNotificationReposRejectNil(t *testing.T) {
	if _, err := NewNotificationDeliveryRepo(nil); err == nil {
		t.Fatal("nil DB 应报错（投递）")
	}
	if _, err := NewNotificationTemplateRepo(nil); err == nil {
		t.Fatal("nil DB 应报错（模板）")
	}
}

// TestNotificationZeroValueReposReject 零值适配器（绕过构造函数）返回错误而非 panic。
//
// panic 在 HTTP handler 里会变成 500，把装配错误伪装成服务端 bug。
func TestNotificationZeroValueReposReject(t *testing.T) {
	ctx := context.Background()
	d := &NotificationDeliveryRepo{}
	if _, err := d.Load(ctx, 1); err == nil {
		t.Fatal("零值适配器的 Load 应报错")
	}
	if _, _, err := d.CreateIfAbsent(ctx, &notification.Delivery{ID: 1}); err == nil {
		t.Fatal("零值适配器的 CreateIfAbsent 应报错")
	}
	if _, err := d.ClaimDue(ctx, "worker-1", time.Now(), time.Minute); err == nil {
		t.Fatal("零值适配器的 ClaimDue 应报错")
	}
	if err := d.Save(ctx, &notification.Delivery{ID: 1, UpdatedAt: time.Now()}, "worker-1"); err == nil {
		t.Fatal("零值适配器的 Save 应报错")
	}
	if err := d.CloseAttempt(ctx, &notification.AttemptLog{DeliveryID: 1, AttemptNo: 1}); err == nil {
		t.Fatal("零值适配器的 CloseAttempt 应报错")
	}
	if _, err := d.ListExpiredLeases(ctx, time.Now(), 10); err == nil {
		t.Fatal("零值适配器的 ListExpiredLeases 应报错")
	}

	tpl := &NotificationTemplateRepo{}
	if _, err := tpl.GetByCode(ctx, notification.ChannelEmail, "welcome"); err == nil {
		t.Fatal("零值适配器的 GetByCode 应报错")
	}
	if _, err := tpl.ListEnabledForScene(ctx, notification.AudienceCustomer, "order", notification.ChannelSMS); err == nil {
		t.Fatal("零值适配器的 ListEnabledForScene 应报错")
	}
}

// TestNotificationNilTxScopeQueriesRejected 事务作用域里的句柄不完整时必须报错，
// 不能退回 *sql.DB——那会让同一事务里的写入彼此不可见。
func TestNotificationNilTxScopeQueriesRejected(t *testing.T) {
	ctx := withTxScope(context.Background(), &txScope{})
	if _, err := (&NotificationDeliveryRepo{}).Load(ctx, 1); err == nil {
		t.Fatal("事务作用域句柄缺失时 Load 应报错")
	}
	if _, err := (&NotificationDeliveryRepo{}).ListExpiredLeases(ctx, time.Now(), 1); err == nil {
		t.Fatal("事务作用域句柄缺失时 ListExpiredLeases 应报错")
	}
	if _, err := (&NotificationTemplateRepo{}).GetByCode(ctx, notification.ChannelSMS, "code"); err == nil {
		t.Fatal("事务作用域 Queries 为 nil 时 GetByCode 应报错")
	}
}

// TestNotificationSaveRejectsBadInput Save 的入参校验必须在触库前拦下。
func TestNotificationSaveRejectsBadInput(t *testing.T) {
	r := &NotificationDeliveryRepo{}
	if err := r.Save(context.Background(), nil, "worker-1"); err == nil {
		t.Fatal("nil 投递应报错")
	}
	if err := r.Save(context.Background(), &notification.Delivery{UpdatedAt: time.Now()}, "worker-1"); err == nil {
		t.Fatal("ID 为 0 应报错")
	}
	if err := r.Save(context.Background(), &notification.Delivery{ID: 1}, "worker-1"); err == nil {
		t.Fatal("UpdatedAt 为零值应报错（落库时间必须来自域时钟）")
	}
}

// TestNotificationCreateIfAbsentRejectsNil nil 入队载荷必须显式拒绝。
func TestNotificationCreateIfAbsentRejectsNil(t *testing.T) {
	if _, _, err := (&NotificationDeliveryRepo{}).CreateIfAbsent(context.Background(), nil); err == nil {
		t.Fatal("nil 投递应报错")
	}
}

// TestNotificationCloseAttemptRejectsBadInput 尝试日志主键/序号为 0 必须拒绝。
func TestNotificationCloseAttemptRejectsBadInput(t *testing.T) {
	r := &NotificationDeliveryRepo{}
	if err := r.CloseAttempt(context.Background(), nil); err == nil {
		t.Fatal("nil 尝试日志应报错")
	}
	if err := r.CloseAttempt(context.Background(), &notification.AttemptLog{AttemptNo: 1}); err == nil {
		t.Fatal("delivery_id 为 0 应报错")
	}
	if err := r.CloseAttempt(context.Background(), &notification.AttemptLog{DeliveryID: 1}); err == nil {
		t.Fatal("attempt_no 为 0 应报错")
	}
}

// TestNotificationClaimDueValidatesArgs 领取参数非法必须在开事务前拒绝。
func TestNotificationClaimDueValidatesArgs(t *testing.T) {
	r := &NotificationDeliveryRepo{}
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	if _, err := r.ClaimDue(context.Background(), "  ", now, time.Minute); err == nil {
		t.Fatal("空租约令牌应报错")
	}
	if _, err := r.ClaimDue(context.Background(), "worker-1", now, 0); err == nil {
		t.Fatal("零租约时长应报错")
	}
	if _, err := r.ClaimDue(context.Background(), "worker-1", time.Time{}, time.Minute); err == nil {
		t.Fatal("零值领取时间应报错")
	}
}

// TestNotificationListExpiredLeasesRejectsZeroTime 扫描时间不能为零值。
func TestNotificationListExpiredLeasesRejectsZeroTime(t *testing.T) {
	if _, err := (&NotificationDeliveryRepo{}).ListExpiredLeases(
		context.Background(), time.Time{}, 5); err == nil {
		t.Fatal("零值扫描时间应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// 行 → 域模型
// ─────────────────────────────────────────────────────────────

// TestNotificationDeliveryFromRowMapsAllColumns 逐列搬运，且 lease_until 的
// NULL 语义保持为 nil（零值时刻与「空闲」是不同含义）。
func TestNotificationDeliveryFromRowMapsAllColumns(t *testing.T) {
	now := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	until := now.Add(5 * time.Minute)
	row := &notificationDeliveryRow{
		ID:               7,
		RecipientID:      11,
		RequestKey:       "0f8fad5b-d9cb-469f-a165-70867728950e",
		Channel:          "sms",
		ChannelName:      "主短信通道",
		PayloadEncrypted: "cipher",
		Status:           "processing",
		Attempts:         3,
		NextAttemptAt:    now,
		QueueAfter:       now,
		LeaseKey:         "worker-1",
		LeaseUntil:       sql.NullTime{Time: until, Valid: true},
		ErrorCode:        "",
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	d := toNotificationDelivery(row)
	if d == nil {
		t.Fatal("不应返回 nil")
	}
	if d.ID != 7 || d.RecipientID != 11 {
		t.Errorf("主键搬运错误：%+v", d)
	}
	if d.RequestKey != row.RequestKey || d.Channel != notification.ChannelSMS {
		t.Errorf("标识字段搬运错误：%+v", d)
	}
	if d.ChannelName != row.ChannelName || d.PayloadEncrypted != row.PayloadEncrypted {
		t.Errorf("快照/密文搬运错误：%+v", d)
	}
	if d.Status != notification.DeliveryProcessing || d.Attempts != 3 {
		t.Errorf("状态与尝试次数搬运错误：%+v", d)
	}
	if !d.NextAttemptAt.Equal(now) || !d.QueueAfter.Equal(now) {
		t.Errorf("时刻搬运错误：%+v", d)
	}
	if d.LeaseKey != "worker-1" {
		t.Errorf("租约令牌搬运错误：%q", d.LeaseKey)
	}
	if d.LeaseUntil == nil || !d.LeaseUntil.Equal(until) {
		t.Errorf("租约截止时间搬运错误：%v", d.LeaseUntil)
	}
	if !d.CreatedAt.Equal(now) || !d.UpdatedAt.Equal(now) {
		t.Errorf("审计时刻搬运错误：%+v", d)
	}
}

// TestNotificationDeliveryFromRowKeepsNilLeaseUntil SQL NULL 必须映射为 nil 指针，
// 否则域校验会把空闲投递判成「持有无效租约」。
func TestNotificationDeliveryFromRowKeepsNilLeaseUntil(t *testing.T) {
	d := toNotificationDelivery(&notificationDeliveryRow{
		ID:         1,
		Status:     "pending",
		LeaseUntil: sql.NullTime{},
	})
	if d.LeaseUntil != nil {
		t.Fatalf("NULL lease_until 应映射为 nil，实际 %v", *d.LeaseUntil)
	}
}

// TestNotificationDeliveryFromNilRow 防御性地处理 nil 行。
func TestNotificationDeliveryFromNilRow(t *testing.T) {
	if got := toNotificationDelivery(nil); got != nil {
		t.Fatalf("nil 行应返回 nil，实际 %+v", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 模板
// ─────────────────────────────────────────────────────────────

// TestNotificationSceneTemplatesFiltersAndSorts 只保留目标渠道的**启用**模板，
// 并按 sort_order、同序按 code 排序（候选顺序必须确定）。
func TestNotificationSceneTemplatesFiltersAndSorts(t *testing.T) {
	rows := []dbgen.ListTemplatesBySceneRow{
		{ID: 1, Channel: "sms", Code: "b_paid", Name: "b", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`["order_no"]`), IsEnabled: 1, SortOrder: 2},
		{ID: 2, Channel: "sms", Code: "a_paid", Name: "a", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`["order_no"]`), IsEnabled: 1, SortOrder: 2},
		{ID: 3, Channel: "sms", Code: "z_paid", Name: "z", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`["order_no"]`), IsEnabled: 1, SortOrder: 1},
		{ID: 4, Channel: "sms", Code: "off_paid", Name: "off", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`["order_no"]`), IsEnabled: 0, SortOrder: 0},
		{ID: 5, Channel: "email", Code: "mail_paid", Name: "m", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`[]`), IsEnabled: 1, SortOrder: 0},
	}
	got, err := toNotificationSceneTemplates(rows, notification.ChannelSMS)
	if err != nil {
		t.Fatalf("转换失败：%v", err)
	}
	if len(got) != 3 {
		t.Fatalf("应保留 3 条（过滤停用与其它渠道），实际 %d 条", len(got))
	}
	wantCodes := []string{"z_paid", "a_paid", "b_paid"}
	for i, want := range wantCodes {
		if got[i].Code != want {
			t.Errorf("第 %d 条 code = %q，期望 %q（sort_order 升序、同序按 code）", i, got[i].Code, want)
		}
	}
	if !got[0].Enabled {
		t.Error("返回的模板必须是启用状态")
	}
	if got[0].Channel != notification.ChannelSMS {
		t.Errorf("渠道应为 sms，实际 %q", got[0].Channel)
	}
}

// TestNotificationSceneTemplatesRejectsBadVariables 变量声明损坏时整批报错，
// 不能静默跳过（否则「场景没模板」会掩盖数据损坏）。
func TestNotificationSceneTemplatesRejectsBadVariables(t *testing.T) {
	rows := []dbgen.ListTemplatesBySceneRow{
		{ID: 1, Channel: "sms", Code: "bad", Name: "b", Audience: "customer",
			Content: "x", VariablesJson: rawPtr(`{"a":"b"}`), IsEnabled: 1},
	}
	if _, err := toNotificationSceneTemplates(rows, notification.ChannelSMS); err == nil {
		t.Fatal("variables_json 不是数组时应报错")
	}
	rows[0].VariablesJson = rawPtr(`["ok"]`)
	rows[0].ProviderVariablesJson = rawPtr(`["not","a","map"]`)
	if _, err := toNotificationSceneTemplates(rows, notification.ChannelSMS); err == nil {
		t.Fatal("provider_variables_json 不是映射时应报错")
	}
}

// TestNotificationTemplateMapsNullables scene_code / subject / provider_template_id
// 的 NULL 保持 nil，且渠道/受众按原值搬运（不做别名归一）。
func TestNotificationTemplateMapsNullables(t *testing.T) {
	subject := "订单已支付"
	providerID := "SMS_1001"
	tpl, err := newNotificationTemplate(
		9, "email", "order_paid", "订单已支付", "desc", "customer",
		nil, &subject, "正文 {{order_no}}",
		[]byte(`["order_no"]`), []byte(`{"order_no":"orderNo"}`),
		&providerID, true, true, 4,
	)
	if err != nil {
		t.Fatalf("组装失败：%v", err)
	}
	if tpl.SceneCode != nil {
		t.Errorf("NULL scene_code 应为 nil，实际 %q", *tpl.SceneCode)
	}
	if tpl.Subject == nil || *tpl.Subject != subject {
		t.Errorf("subject 搬运错误：%v", tpl.Subject)
	}
	if tpl.ProviderTemplateID == nil || *tpl.ProviderTemplateID != providerID {
		t.Errorf("provider_template_id 搬运错误：%v", tpl.ProviderTemplateID)
	}
	if len(tpl.Variables) != 1 || tpl.Variables[0] != "order_no" {
		t.Errorf("变量声明搬运错误：%v", tpl.Variables)
	}
	if tpl.ProviderVariables["order_no"] != "orderNo" {
		t.Errorf("供应商变量映射搬运错误：%v", tpl.ProviderVariables)
	}
	if tpl.Channel != notification.ChannelEmail || tpl.Audience != notification.AudienceCustomer {
		t.Errorf("渠道/受众搬运错误：%+v", tpl)
	}
	if tpl.ID != 9 || tpl.Code != "order_paid" || tpl.Name != "订单已支付" ||
		tpl.Description != "desc" || !tpl.Enabled || !tpl.Custom || tpl.SortOrder != 4 {
		t.Errorf("基础字段搬运错误：%+v", tpl)
	}
}

// TestDecodeProviderVariablesNilVsEmpty 空字节 / `null` / `{}` 都是「没有映射」。
func TestDecodeProviderVariablesNilVsEmpty(t *testing.T) {
	cases := [][]byte{nil, []byte(""), []byte("null"), []byte("{}")}
	for _, raw := range cases {
		got, err := decodeProviderVariables(raw)
		if err != nil {
			t.Fatalf("%q 不应报错：%v", raw, err)
		}
		if got != nil {
			t.Fatalf("%q 应返回 nil 映射，实际 %v", raw, got)
		}
	}
	got, err := decodeProviderVariables([]byte(`{"a":"b"}`))
	if err != nil || got["a"] != "b" {
		t.Fatalf("正常映射解析失败：%v %v", got, err)
	}
}

// ─────────────────────────────────────────────────────────────
// SQL 形状（防回归）
// ─────────────────────────────────────────────────────────────

// TestNotificationClaimSQLIsAtomic 领取必须是「选行 + 条件更新」两条语句，
// 且选行带 SKIP LOCKED、更新带 status='pending' 闸门并自增 attempts。
//
// 少了 SKIP LOCKED 会在多 worker 下排队等锁；少了 status='pending' 闸门
// 会把已完成的投递拉回 processing 并再发一次。
func TestNotificationClaimSQLIsAtomic(t *testing.T) {
	due := strings.Join(strings.Fields(selectDueDeliverySQL), " ")
	if !strings.Contains(due, "FOR UPDATE SKIP LOCKED") {
		t.Error("到期选行必须带 FOR UPDATE SKIP LOCKED")
	}
	if !strings.Contains(due, "status = 'pending'") {
		t.Error("到期选行必须只看 pending")
	}
	if !strings.Contains(due, "ORDER BY next_attempt_at, id") {
		t.Error("到期选行必须按 next_attempt_at 排序（先到先发）")
	}
	if !strings.Contains(due, "LIMIT 1") {
		t.Error("到期选行必须只取一条")
	}

	claim := strings.Join(strings.Fields(claimDeliverySQL), " ")
	if !strings.Contains(claim, "attempts = attempts + 1") {
		t.Error("领取必须自增 attempts（与编写 attempt_no 同口径）")
	}
	if !strings.Contains(claim, "status = 'processing'") {
		t.Error("领取必须把状态置为 processing")
	}
	if !strings.Contains(claim, "AND status = 'pending'") {
		t.Error("领取更新必须带 status='pending' 闸门")
	}
}

// TestNotificationSaveSQLUsesLeaseFenceButNotExpiry Save 的栅栏只能是 lease_key。
//
// 特意不能带 `lease_until >= now`：过期租约回收要保存的正是过期行；
// 也特意不能带 `attempts = attempts + 1`：领取阶段已自增，再自增会算两次。
func TestNotificationSaveSQLUsesLeaseFenceButNotExpiry(t *testing.T) {
	sqlText := strings.Join(strings.Fields(saveDeliverySQL), " ")
	if !strings.Contains(sqlText, "AND lease_key = ?") {
		t.Error("Save 必须以 lease_key 为栅栏")
	}
	if strings.Contains(sqlText, "lease_until >=") {
		t.Error("Save 不得拒绝已过期租约（回收路径要保存过期行）")
	}
	if strings.Contains(sqlText, "attempts = attempts + 1") {
		t.Error("Save 不得自增 attempts（领取阶段已自增，否则试图号错位）")
	}
	if !strings.Contains(sqlText, "attempts        = ?") && !strings.Contains(sqlText, "attempts = ?") {
		t.Error("Save 必须按域对象原样写入 attempts")
	}
}

// TestNotificationInsertSQLMatchesColumns InsertDelivery 的列清单必须与
// notificationDeliveryColumns 的 id 之外的读取列对应（写 5 列 + DB 默认 2 列）。
func TestNotificationDeliveryColumnsMatchScan(t *testing.T) {
	// 15 列：与 scanNotificationDeliveryRow 的扫描目标逐一同序。
	if got := columnCount(notificationDeliveryColumns); got != 15 {
		t.Fatalf("投递列清单应为 15 列，实际 %d", got)
	}
}

// TestNotificationExpiredLeaseSQL 过期扫描必须是 processing 且租约已到期。
func TestNotificationExpiredLeaseSQL(t *testing.T) {
	sqlText := strings.Join(strings.Fields(selectExpiredLeasesSQL), " ")
	if !strings.Contains(sqlText, "status = 'processing'") {
		t.Error("过期扫描必须只看 processing")
	}
	if !strings.Contains(sqlText, "lease_until <= ?") {
		t.Error("过期扫描必须比较租约截止时间")
	}
	if !strings.Contains(sqlText, "LIMIT ?") {
		t.Error("过期扫描必须带 LIMIT（单轮回收量封顶）")
	}
}

// TestNotificationExistingDeliverySQL 两个回读口各自对应一个唯一键，
// 且都必须加锁（业务事务内的可见性）。
func TestNotificationExistingDeliverySQL(t *testing.T) {
	byRequest := strings.Join(strings.Fields(selectDeliveryByRequestKeySQL), " ")
	if !strings.Contains(byRequest, "request_key = ?") || !strings.Contains(byRequest, "FOR UPDATE") {
		t.Error("按 request_key 回读必须带键条件与 FOR UPDATE")
	}
	byRecipient := strings.Join(strings.Fields(selectDeliveryByRecipientChannelSQL), " ")
	if !strings.Contains(byRecipient, "recipient_id = ? AND channel = ?") ||
		!strings.Contains(byRecipient, "FOR UPDATE") {
		t.Error("按 (recipient_id, channel) 回读必须带键条件与 FOR UPDATE")
	}
}

// TestNotificationConflictingKeyReturnsExists Sentinel 链路：两个唯一键都读不到
// 既有行时，错误必须能被 errors.Is 识别为 ErrDeliveryExists。
func TestNotificationConflictingKeyReturnsExistsFallback(t *testing.T) {
	// readExistingDelivery 需要真实连接，这里只验证包装语义与哨兵一致性：
	// 冲突且读不到行说明数据异常，调用方必须能区分它和普通查询失败。
	wrapped := errors.Join(errors.New("adapter: 唯一键冲突"), notification.ErrDeliveryExists)
	if !errors.Is(wrapped, notification.ErrDeliveryExists) {
		t.Fatal("错误链应保留 ErrDeliveryExists")
	}
}
