package adapter

// 充值域适配器（billing_recharge.go）的 sqlmock 用例。
//
// # 测什么、为什么
//
// 这一层是「充值只读端点」的存储接缝，事故形态是：
//
//   - 充值口径写丢（用 INNER JOIN）→ 未挂账单的直达充值支付从列表消失；
//   - 列表与计数 WHERE 分叉 → total 与 list 条数不一致，前端翻页错位；
//   - 状态筛选没翻译成库内枚举 → 按 failed 筛永远是空列表；
//   - 渠道筛选把 NULL 行错误地算进来 → 筛「支付宝」筛出没有渠道的旧支付；
//   - 归属校验被塞进 SQL → 服务层无法区分「不存在」与「属于别人」，
//     404 语义随之漂移；
//   - 渠道投影 JOIN 绑定表 → 一个插件多条绑定把同一渠道翻成多行。
//
// 这些都必须靠「SQL 文本 + 参数顺序 + 扫描目标」三者一起钉死。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
)

// newBillingRechargeRepoMust 构造充值仓储。
func newBillingRechargeRepoMust(t *testing.T, db *sql.DB) *BillingRechargeRepo {
	t.Helper()
	r, err := NewBillingRechargeRepo(db)
	if err != nil {
		t.Fatalf("NewBillingRechargeRepo: %v", err)
	}
	return r
}

// rechargeRowColumns 是充值行结果集的列名（与 SQL 列序一致）。
var rechargeRowColumns = []string{
	"id", "payment_no", "user_id", "invoice_id", "gateway_key", "payment_type",
	"plugin_name", "option_name",
	"amount_cents", "currency", "status", "gateway_trade_no", "paid_at", "created_at",
}

// TestSQLBillingRechargeListColumnsAndOrder 列表的列集、充值口径与排序必须一字不差。
func TestSQLBillingRechargeListColumnsAndOrder(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	mock.ExpectQuery(
		"SELECT p.id, p.payment_no, p.user_id, p.invoice_id, p.gateway_key, p.payment_type, "+
			"p.plugin_name, p.option_name, p.amount_cents, p.currency, p.status, "+
			"p.gateway_trade_no, p.paid_at, p.created_at "+
			"FROM billing_payments p LEFT JOIN billing_invoices i ON i.id = p.invoice_id "+
			"WHERE (p.invoice_id IS NULL OR i.type = 'recharge') "+
			"AND p.status IN (?,?) AND p.gateway_key = ? "+
			"ORDER BY p.id DESC LIMIT ? OFFSET ?").
		WithArgs("cancelled", "refunded", "alipay", int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(rechargeRowColumns).
			AddRow(uint64(12), "PY-1", uint64(508), int64(5), "alipay", "alipay",
				"支付宝插件", "支付宝插件 - 支付宝", int64(10000), "CNY", "succeeded",
				"GW-1", testTime, testTime))

	gateway := "alipay"
	q := &billing.RechargeQuery{
		DBStatuses: []string{"cancelled", "refunded"},
		GatewayKey: &gateway,
		SortBy:     billing.AdminSortByID,
		SortDesc:   true,
	}
	list, err := repo.ListAdmin(context.Background(), q, 20, 40)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	got := list[0]
	if got.PaymentID != 12 || got.PaymentNo != "PY-1" || got.UserID != 508 {
		t.Fatalf("主键/单号/归属映射错误: %+v", got)
	}
	if got.InvoiceID == nil || *got.InvoiceID != 5 {
		t.Fatalf("invoice_id 映射错误: %+v", got.InvoiceID)
	}
	if got.DBStatus != "succeeded" || got.AmountCents != 10000 || got.Currency != "CNY" {
		t.Fatalf("状态/金额映射错误: %+v", got)
	}
	if got.PluginNameRaw != "支付宝插件" || got.OptionNameRaw != "支付宝插件 - 支付宝" {
		t.Fatalf("历史快照列未读回: %+v", got)
	}
	if got.PaidAt == nil || !got.PaidAt.Equal(testTime) {
		t.Fatalf("paid_at 映射错误: %v", got.PaidAt)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeListNoFilter 无筛选时不得出现空的 IN () 或多余参数。
func TestSQLBillingRechargeListNoFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	mock.ExpectQuery(
		"WHERE (p.invoice_id IS NULL OR i.type = 'recharge') "+
			"ORDER BY p.created_at ASC LIMIT ? OFFSET ?").
		WithArgs(int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(rechargeRowColumns))

	list, err := repo.ListAdmin(context.Background(),
		&billing.RechargeQuery{SortBy: billing.AdminSortByCreatedAt}, 10, 0)
	if err != nil {
		t.Fatalf("ListAdmin: %v", err)
	}
	if len(list) != 0 || list == nil {
		t.Fatalf("空结果必须是非 nil 的空切片，实际 %#v", list)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeDeclFileMatchesAdapter 声明文件与适配器的状态筛选口径必须一致。
//
// `db/queries/billing/recharges.sql` 是 sqlc 的唯一真源，而适配器目前手写常量
// SQL（见文件头：生成物只能由协调者串行重生成）。两条路径一旦分叉，
// 协调者跑完 `sqlc generate` 后拿到的是**另一条语义**：`failed` 的
// 「cancelled + refunded 两档」翻译会被单值参数吃掉一半。
//
// 本用例直接读声明文件做文本断言——它不依赖 sqlc 生成物，因此在
// 协调者重新生成之前就能把分叉钉死。
func TestSQLBillingRechargeDeclFileMatchesAdapter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "billing", "recharges.sql"))
	if err != nil {
		t.Fatalf("读取声明文件失败: %v", err)
	}
	decl := string(raw)
	// **声明文件不得出现 sqlc.slice**（2026-11-21 修正）。
	//
	// 这条断言原先要求「必须出现 2 次 sqlc.slice」——那是对的意图
	// （防列表与计数分叉），但钉错了手段：MySQL 引擎的 sqlc 不支持
	// sqlc.slice，生成物会引入 Postgres 驱动类型 `pq.StringArray`，
	// 导致 `db/gen` 编译失败。整个仓库曾因此无法 build。
	//
	// 现在改为：声明文件只登记「不带状态过滤」的查询；带状态集的变长
	// IN 列表由适配器手写常量 SQL 表达（与 billing 其它列表同口径）。
	// 只匹配**实际用法**（`sqlc.slice(` 带左括号），不匹配注释里的文字提及——
	// 文件头保留了「为什么不用它」的说明，那是给人读的，不是给 sqlc 解析的。
	if strings.Contains(decl, "sqlc.slice(") {
		t.Fatal("声明文件含 sqlc.slice 用法：MySQL 引擎的 sqlc 会生成 Postgres 数组类型，导致编译失败")
	}
	if !strings.Contains(decl, "billing_payments") {
		t.Fatal("声明文件缺少 billing_payments 查询")
	}
	if strings.Contains(decl, "p.status = sqlc.narg('status')") {
		t.Fatal("声明文件仍用单值 status 参数：failed 的两档翻译无法表达")
	}
	// 适配器产出的占位符个数必须与切片长度一致（见 ListAdmin 的 IN (?,?)）。
	if !strings.Contains(decl, "AND (p.invoice_id IS NULL OR i.type = 'recharge')") {
		t.Fatal("声明文件缺少充值口径条件")
	}
}

// TestSQLBillingRechargeCountSameWhere 计数的 FROM/WHERE 必须与列表同源。
func TestSQLBillingRechargeCountSameWhere(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	mock.ExpectQuery(
		"SELECT COUNT(*) FROM billing_payments p " +
			"LEFT JOIN billing_invoices i ON i.id = p.invoice_id " +
			"WHERE (p.invoice_id IS NULL OR i.type = 'recharge') AND p.status IN (?)").
		WithArgs("pending").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	total, err := repo.CountAdmin(context.Background(),
		&billing.RechargeQuery{DBStatuses: []string{"pending"}})
	if err != nil {
		t.Fatalf("CountAdmin: %v", err)
	}
	if total != 3 {
		t.Fatalf("总数 = %d，期望 3", total)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeGetByPaymentNo 按单号查询的列集与充值口径。
func TestSQLBillingRechargeGetByPaymentNo(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	mock.ExpectQuery(
		"FROM billing_payments p LEFT JOIN billing_invoices i ON i.id = p.invoice_id " +
			"WHERE (p.invoice_id IS NULL OR i.type = 'recharge') AND p.payment_no = ?").
		WithArgs("PY-9").
		WillReturnRows(sqlmock.NewRows(rechargeRowColumns).
			AddRow(uint64(9), "PY-9", uint64(508), nil, nil, "",
				nil, nil, int64(5000), "CNY", "pending", nil, nil, testTime))

	rec, err := repo.GetByPaymentNo(context.Background(), "PY-9")
	if err != nil {
		t.Fatalf("GetByPaymentNo: %v", err)
	}
	if rec == nil || rec.PaymentNo != "PY-9" {
		t.Fatalf("记录映射错误: %+v", rec)
	}
	// 未挂账单的直达充值：invoice_id 为 NULL 必须映射为 nil，而不是 0。
	if rec.InvoiceID != nil {
		t.Fatalf("invoice_id 应为 nil，实际 %v", *rec.InvoiceID)
	}
	// gateway_key / plugin_name / option_name 全 NULL：都应为空串（不是 "null"）。
	if rec.GatewayKey != "" || rec.PluginNameRaw != "" || rec.OptionNameRaw != "" {
		t.Fatalf("可空文本列映射错误: %+v", rec)
	}
	// 未支付时不得到账时间。
	if rec.PaidAt != nil {
		t.Fatalf("paid_at 应为 nil，实际 %v", rec.PaidAt)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeGetByPaymentNoNotFound 契约：不存在返回 (nil, nil)。
func TestSQLBillingRechargeGetByPaymentNoNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	mock.ExpectQuery("FROM billing_payments p LEFT JOIN billing_invoices i ON i.id = p.invoice_id " +
		"WHERE (p.invoice_id IS NULL OR i.type = 'recharge') AND p.payment_no = ?").
		WithArgs("PY-404").WillReturnError(sql.ErrNoRows)
	rec, err := repo.GetByPaymentNo(context.Background(), "PY-404")
	if err != nil || rec != nil {
		t.Fatalf("不存在时应返回 (nil, nil)，实际 (%v, %v)", rec, err)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeSortRejectedUnsafe 白名单外的排序键必须报错，不得拼进 SQL。
func TestSQLBillingRechargeSortRejectedUnsafe(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)
	_, err := repo.ListAdmin(context.Background(),
		&billing.RechargeQuery{SortBy: "amount_cents; DROP TABLE billing_payments"}, 10, 0)
	if err == nil {
		t.Fatal("非法排序键必须报错")
	}
}

// TestSQLBillingRechargeRejectsNilDB 构造器 fail-closed。
func TestSQLBillingRechargeRejectsNilDB(t *testing.T) {
	if _, err := NewBillingRechargeRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造")
	}
	if _, err := NewPluginRechargeChannelRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造渠道仓储")
	}
}

// TestSQLBillingRechargeZeroValueRepo 零值仓储调用必须报错而不是 panic。
func TestSQLBillingRechargeZeroValueRepo(t *testing.T) {
	var repo BillingRechargeRepo
	if _, err := repo.ListAdmin(context.Background(), &billing.RechargeQuery{}, 1, 0); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.CountAdmin(context.Background(), &billing.RechargeQuery{}); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if _, err := repo.GetByPaymentNo(context.Background(), "PY"); err == nil {
		t.Fatal("零值仓储应报错")
	}
	var ch PluginRechargeChannelRepo
	if _, err := ch.ListRechargeChannels(context.Background()); err == nil {
		t.Fatal("零值渠道仓储应报错")
	}
}

// TestSQLBillingRechargeRejectsBadPaging 非法分页参数必须在发 SQL 之前拒绝。
//
// 放行的后果不是慢查询，而是**偏移错位的静默数据**：limit<=0 在 MySQL 里是
// 语法错误（500），offset<0 同理；两者都应在仓储边界变成可诊断的错误，
// 而不是把原始驱动报错当作业务错误冒到 HTTP 层。
func TestSQLBillingRechargeRejectsBadPaging(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	// 没有 ExpectQuery：任何一次真正下发 SQL 都会让 mock 报「调用次数不符」。
	sorted := &billing.RechargeQuery{SortBy: billing.AdminSortByID}
	if _, err := repo.ListAdmin(context.Background(), sorted, 0, 0); err == nil {
		t.Fatal("limit=0 应报错")
	}
	if _, err := repo.ListAdmin(context.Background(), sorted, -1, 0); err == nil {
		t.Fatal("limit<0 应报错")
	}
	if _, err := repo.ListAdmin(context.Background(), sorted, 10, -1); err == nil {
		t.Fatal("offset<0 应报错")
	}
	if _, err := repo.ListAdmin(context.Background(), nil, 10, 0); err == nil {
		t.Fatal("nil 筛选条件应报错")
	}
	// 空排序键同样必须拒绝：仓储不猜默认值（归一在服务层）。
	if _, err := repo.ListAdmin(context.Background(), &billing.RechargeQuery{}, 10, 0); err == nil {
		t.Fatal("空排序键应报错")
	}
	if _, err := repo.CountAdmin(context.Background(), nil); err == nil {
		t.Fatal("count 的 nil 筛选条件应报错")
	}
	if _, err := repo.GetByPaymentNo(context.Background(), "   "); err == nil {
		t.Fatal("空白单号应报错（不得退化成全表首行）")
	}
}

// TestSQLBillingRechargeListDBError DB 故障必须返回错误，不得返回空列表。
//
// 空列表是「这个月没有充值」的语义；把故障吞成空列表会让运营在
// 数据库不可用时看到一张干净的空表，比报错更危险。
func TestSQLBillingRechargeListDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	// 参数用 AnyArg：本用例只关心「故障是否上抛」，占位符个数由
	// TestSQLBillingRechargeListColumnsAndOrder 逐字钉死。
	// 无筛选时列表只有 limit/offset 两个参数，计数没有参数。
	mock.ExpectQuery("FROM billing_payments p").
		WithArgs(anyArgs(2)...).
		WillReturnError(errors.New("db down"))
	// 仓储不做排序归一：空 SortBy 会在发 SQL 之前被拒（归一由服务层负责）。
	list, err := repo.ListAdmin(context.Background(),
		&billing.RechargeQuery{SortBy: billing.AdminSortByID}, 10, 0)
	if err == nil || list != nil {
		t.Fatalf("应返回错误，实际 (%v, %v)", list, err)
	}

	mock.ExpectQuery("SELECT COUNT").
		WillReturnError(errors.New("db down"))
	if _, err := repo.CountAdmin(context.Background(), &billing.RechargeQuery{}); err == nil {
		t.Fatal("count 的 DB 故障应上抛")
	}

	mock.ExpectQuery("FROM billing_payments p").
		WithArgs("PY-1").
		WillReturnError(errors.New("db down"))
	if rec, err := repo.GetByPaymentNo(context.Background(), "PY-1"); err == nil || rec != nil {
		t.Fatalf("按单号查询的 DB 故障应上抛，实际 (%v, %v)", rec, err)
	}
	mustMet(t, mock)
}

// TestSQLBillingRechargeScanError 扫描失败必须报错（列序漂移会在这里暴露）。
func TestSQLBillingRechargeScanError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newBillingRechargeRepoMust(t, db)

	// 列数与扫描目标不一致：sqlmock 会返回 "expected N destination arguments"。
	mock.ExpectQuery("FROM billing_payments p").
		WithArgs(anyArgs(2)...).
		WillReturnRows(sqlmock.NewRows([]string{"id", "payment_no"}).AddRow(uint64(1), "PY-1"))
	if _, err := repo.ListAdmin(context.Background(),
		&billing.RechargeQuery{SortBy: billing.AdminSortByID}, 10, 0); err == nil {
		t.Fatal("列数不符必须报错")
	}
	mustMet(t, mock)
}

// anyArgs 构造 n 个「任意参数」匹配器。
//
// 存在的理由：sqlmock 的 ExpectQuery 不带 WithArgs 时要求**零参数**，
// 而充值查询恒有参数（充值口径条件本身不带参数，但筛选与分页带）。
// 只关心调用是否发生的用例用它占位，参数顺序由专门的列集用例负责。
func anyArgs(n int) []driver.Value {
	out := make([]driver.Value, n)
	for i := range out {
		out[i] = sqlmock.AnyArg()
	}
	return out
}

// TestSQLBillingRechargeChannelsDBError 渠道投影的 DB 故障必须上抛（不得静默空列表）。
func TestSQLBillingRechargeChannelsDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewPluginRechargeChannelRepo(db)
	if err != nil {
		t.Fatalf("NewPluginRechargeChannelRepo: %v", err)
	}
	mock.ExpectQuery("FROM plugin_integration_plugins p").
		WillReturnError(errors.New("db down"))
	if _, err := repo.ListRechargeChannels(context.Background()); err == nil {
		t.Fatal("插件读取故障应上抛")
	}
	mustMet(t, mock)
}

// TestSQLRechargeChannelsQuery 渠道投影：必须用 EXISTS 去重，且只取三列。
func TestSQLRechargeChannelsQuery(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewPluginRechargeChannelRepo(db)
	if err != nil {
		t.Fatalf("NewPluginRechargeChannelRepo: %v", err)
	}

	mock.ExpectQuery(
		"SELECT p.id, p.plugin_key, p.name FROM plugin_integration_plugins p " +
			"WHERE p.domain = 'payment' AND p.status = 1 AND EXISTS (" +
			"SELECT 1 FROM plugin_integration_plugin_bindings b " +
			"WHERE b.plugin_id = p.id AND b.status = 1 AND b.binding_type = 'payment') " +
			"ORDER BY p.id ASC").
		WillReturnRows(sqlmock.NewRows([]string{"id", "plugin_key", "name"}).
			AddRow(uint64(3), "alipay", "支付宝插件").
			AddRow(uint64(4), "yipay", nil))

	channels, err := repo.ListRechargeChannels(context.Background())
	if err != nil {
		t.Fatalf("ListRechargeChannels: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("渠道数 = %d，期望 2", len(channels))
	}
	if channels[0].Code != "alipay" || channels[0].Name != "支付宝插件" || !channels[0].Enabled {
		t.Fatalf("首个渠道映射错误: %+v", channels[0])
	}
	// NULL 名称必须映射成空串（由域层兜底），不能是 "null"。
	if channels[1].Code != "yipay" || channels[1].Name != "" || !channels[1].Enabled {
		t.Fatalf("第二个渠道映射错误: %+v", channels[1])
	}
	mustMet(t, mock)
}
