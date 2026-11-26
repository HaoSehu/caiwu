package main

// 开放 API 装配的静态校验。
//
// 这些测试不发起请求，只验证「映射表与路由表是否一致」——
// 它们便宜、快速，能挡住以后加端点时最容易犯的两类错：
//   - 加了 open 路由但忘了配 scope；
//   - 配了 scope 但拼错了 scope 名（拼错的 scope 会让所有密钥都被 403）。

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/catalog"
	"caiwu/reconstruction/internal/finance"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/services"
	"caiwu/reconstruction/internal/sms"
)

// TestOpenScopeMapCoversAllOpenRoutes 每条 open 路由都必须有 scope 映射。
//
// 漏配会在装配期 panic（见 mountOpenRoutes），本测试让它在 `go test`
// 就暴露，而不必等到启动进程。
func TestOpenScopeMapCoversAllOpenRoutes(t *testing.T) {
	openRoutes := map[string]bool{}
	for _, rt := range apiRoutes {
		if rt.auth != authOpen {
			continue
		}
		openRoutes[rt.key()] = true
		if _, ok := openScopeMap[rt.key()]; !ok {
			t.Errorf("路由 %s 缺 scope 映射（会导致装配期 panic）", rt.key())
		}
	}
	if len(openRoutes) == 0 {
		t.Fatal("路由表里没有任何 open 路由（可疑）")
	}
}

// TestOpenScopeMapHasNoOrphans scope 映射里不得有路由表之外的路由。
//
// 孤儿条目通常意味着「端点被删了但映射没删」——它不会造成安全问题，
// 但会让人误以为该端点还存在，浪费排查时间。
func TestOpenScopeMapHasNoOrphans(t *testing.T) {
	openRoutes := map[string]bool{}
	for _, rt := range apiRoutes {
		if rt.auth == authOpen {
			openRoutes[rt.key()] = true
		}
	}
	for key := range openScopeMap {
		if !openRoutes[key] {
			t.Errorf("scope 映射里的 %q 不在路由表中（孤儿条目）", key)
		}
	}
}

// TestOpenScopesAreKnown 所有 scope 必须来自 openapi.yaml 声明的 8 个值。
//
// 列出的 8 个来自 spec 中「需要 scope xxx」的汇总。出现新值时：
// 要么是拼写错误（会让所有密钥被 403），要么是 spec 新增了 scope
// （那就该同步更新本清单与 spec，而不是在这里悄悄放行）。
func TestOpenScopesAreKnown(t *testing.T) {
	known := map[string]bool{
		"service:read":    true,
		"service:operate": true,
		"network:read":    true,
		"network:write":   true,
		"billing:read":    true,
		"sms:read":        true,
		"sms:send":        true,
		"key:read":        true,
	}
	var unknown []string
	for key, scopes := range openScopeMap {
		for _, s := range scopes {
			if !known[s] {
				unknown = append(unknown, key+" → "+s)
			}
		}
	}
	sort.Strings(unknown)
	for _, u := range unknown {
		t.Errorf("未声明的 scope：%s", u)
	}
}

// TestOpenRoutesRequireScopes 每条 open 路由都必须至少要求一个 scope。
//
// 空 scope 意味着「只要密钥有效就能访问」。逐条确认没有这种口子：
// 万一将来有人为了「先跑通」把某条写成空切片，本测试会立刻变红。
func TestOpenRoutesRequireScopes(t *testing.T) {
	for key, scopes := range openScopeMap {
		if len(scopes) == 0 {
			t.Errorf("%s 未要求任何 scope（等于对全部密钥开放）", key)
		}
	}
}

// TestOpenWriteScopesMatchWriteMethods 写操作必须要求「非只读」scope。
//
// 反向保护：`POST/DELETE` 若只要求 `*:read`，一把只读密钥就能改数据。
// 非只读的 scope 有三个（spec 的定义）：
//   - `network:write` —— 安全组 / NAT
//   - `sms:send`      —— 发短信（语义上是「写」，但 spec 用 send）
//   - `service:operate` —— 电源 / 密码 / 重装（服务操作，非数据写入）
func TestOpenWriteScopesMatchWriteMethods(t *testing.T) {
	writeMethods := map[string]bool{"POST": true, "PUT": true, "PATCH": true, "DELETE": true}
	for key, scopes := range openScopeMap {
		if !writeMethods[methodOf(key)] {
			continue
		}
		if !containsAny(scopes, "network:write", "sms:send", "service:operate") {
			t.Errorf("%s 是写操作，却只要求读 scope %v", key, scopes)
		}
	}
}

// methodOf 从 "GET /open/x" 里取方法。
func methodOf(key string) string {
	for i := 0; i < len(key); i++ {
		if key[i] == ' ' {
			return key[:i]
		}
	}
	return key
}

// containsAny 报告 scopes 是否含 candidates 中任意一项。
func containsAny(scopes []string, candidates ...string) bool {
	for _, s := range scopes {
		for _, c := range candidates {
			if s == c {
				return true
			}
		}
	}
	return false
}

// TestOpenWiredRoutesGetRealHandlers `wired=true` 的 open 路由必须拿到真实 handler。
//
// # 为什么需要这条（红队 M-3 / T-1）
//
// `mountOpenRoutes` 用 `openBillingRoutes` 的 `chi.Walk` 键去匹配
// `apiRoute.key()`。两者格式若漂移（chi 升级改 Walk 输出、MountOpen 里
// 路径改名），`wired=true` 的路由会静默退回 503 桩，而此时：
// spec 说 x-implemented:true、路由表说 wired=true、启动日志说已接线、
// 实际返回 503——四重矛盾且无测试发现。
//
// 实现已改为「键失配即返回 error 拒绝启动」，本测试是这个行为的下游保证：
// 真正用 OpenBillingHandler 走一遍装配，确认它能产出预期的键。
func TestOpenWiredRoutesGetRealHandlers(t *testing.T) {
	// 构造一个 nil 依赖的 handler 会失败（fail-closed），
	// 因此这里只验证映射键的格式——用真实的构造器 + 空实现仓储。
	billingH, err := buildingOpenBillingHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenBillingHandler 失败: %v", err)
	}
	ordersH, err := buildingOpenOrdersHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenOrdersHandler 失败: %v", err)
	}
	ledgerH, err := buildingOpenLedgerHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenLedgerHandler 失败: %v", err)
	}
	callLogsH, err := buildingOpenCallLogsHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenCallLogsHandler 失败: %v", err)
	}
	svcOpenH, err := buildingOpenServicesHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenServicesHandler 失败: %v", err)
	}
	smsH, err := buildingOpenSmsHandlerForTest()
	if err != nil {
		t.Fatalf("构造 OpenSmsHandler 失败: %v", err)
	}
	receiptSvc, err := sms.NewSmsReceiptService(noopSmsReceiptStore{})
	if err != nil {
		t.Fatalf("构造 SmsReceiptService 失败: %v", err)
	}
	receiptH, err := sms.NewReceiptHandler(receiptSvc, nil)
	if err != nil {
		t.Fatalf("构造 ReceiptHandler 失败: %v", err)
	}
	sendSvc, err := buildingSendMessageServiceForTest()
	if err != nil {
		t.Fatalf("构造 SendMessageService 失败: %v", err)
	}
	m := openRealHandlers(&apiHandlers{
		openBilling:  billingH,
		openOrders:   ordersH,
		openLedger:   ledgerH,
		openCallLogs: callLogsH,
		openSms:      smsH,
		smsSend:      sendSvc,
		smsReceipt:   receiptH,
		openServices: svcOpenH,
		// marketing 为 nil 时回执不应被登记——但那样 apiRoutes 里那条
		// wired=true 的 open 路由就无人服务，下面的循环会报出来。
		marketing: mustMarketingHandlerForTest(t),
	})
	if len(m) == 0 {
		t.Fatal("openRealHandlers 返回空映射（没有任何域注册开放路由？）")
	}

	// 每条 wired=true 的 open 路由都必须能在映射里找到
	for _, rt := range apiRoutes {
		if rt.auth != authOpen || !rt.wired {
			continue
		}
		// 服务写端点的接线由 TestOpenServiceWriteRoutesMounted 单独覆盖
		// （它们复用 client handler，需要一整套上游用例依赖才能构造，
		//  在键格式测试里构造代价过大且测不到真实逻辑）。
		if strings.HasPrefix(rt.path, "/open/services/{id}/") &&
			rt.path != "/open/services/{id}" &&
			rt.path != "/open/services/{id}/power_status" {
			continue
		}
		if _, ok := m[rt.key()]; !ok {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Errorf("wired=true 的 %s 在 handler 映射里找不到；映射键为 %v", rt.key(), keys)
		}
	}
}

// mustMarketingHandlerForTest 构造一个只满足 fail-closed 检查的
// MarketingHandler：本测试只验证映射键，不发起请求。
//
// **构造失败必须让测试失败**，不能返回 nil 吞掉：那样回执路由会从映射里
// 消失，而测试会把「构造失败」误判成「这条路由本就不该在映射里」。
func mustMarketingHandlerForTest(t *testing.T) *notification.MarketingHandler {
	t.Helper()
	svc, err := notification.NewMarketingService(&notification.MarketingServiceDeps{
		Scenes:      noopSceneStore{},
		Campaigns:   noopCampaignStore{},
		Ambassadors: noopAmbassadorStore{},
		Receipts:    noopReceiptStore{},
		Cipher:      noopSceneCipher{},
	})
	if err != nil {
		t.Fatalf("NewMarketingService: %v", err)
	}
	h, err := notification.NewMarketingHandler(notification.MarketingHandlerDeps{
		Service: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return nil, false
		},
	})
	if err != nil {
		t.Fatalf("NewMarketingHandler: %v", err)
	}
	return h
}

// ── marketing 的空实现（只用于本文件的映射键断言）──

type noopSceneStore struct{}

func (noopSceneStore) ListScenes(context.Context, *notification.SceneQuery) ([]notification.MessageScene, int64, error) {
	return nil, 0, nil
}
func (noopSceneStore) CreateScene(context.Context, *notification.MessageSceneCreate) (*notification.MessageScene, error) {
	return nil, nil
}

type noopCampaignStore struct{}

func (noopCampaignStore) ListCouponCampaigns(context.Context, *notification.CouponCampaignQuery) ([]notification.CouponCampaign, int64, error) {
	return nil, 0, nil
}
func (noopCampaignStore) CreateCouponCampaign(context.Context, *notification.CouponCampaignCreate) (*notification.CouponCampaign, error) {
	return nil, nil
}

type noopAmbassadorStore struct{}

func (noopAmbassadorStore) ListPromotionAmbassadors(context.Context, *notification.AmbassadorQuery) ([]notification.PromotionAmbassador, int64, error) {
	return nil, 0, nil
}
func (noopAmbassadorStore) CreatePromotionAmbassador(context.Context, *notification.AmbassadorCreate) (*notification.PromotionAmbassador, error) {
	return nil, nil
}

type noopSceneCipher struct{}

func (noopSceneCipher) Encrypt(plaintext string) (string, error) { return plaintext, nil }

type noopReceiptStore struct{}

func (noopReceiptStore) ApplyReceipt(context.Context, *notification.ReceiptInput) (notification.ReceiptOutcome, error) {
	return notification.ReceiptIgnored, nil
}

// buildingOpenBillingHandlerForTest 构造一个只有最小非 nil 依赖的
// OpenBillingHandler。
//
// 本测试只验证「映射键的格式与 apiRoutes 口径一致」，不发起任何请求，
// 因此依赖可以是空实现——真正的业务行为由 billing 包的测试覆盖。
func buildingOpenBillingHandlerForTest() (*billing.OpenBillingHandler, error) {
	svc, err := billing.NewInvoiceService(noopInvoiceRepo{})
	if err != nil {
		return nil, err
	}
	return billing.NewOpenBillingHandler(svc)
}

// noopInvoiceRepo 是一个不实现任何查询逻辑的 InvoiceRepository。
type noopInvoiceRepo struct{}

func (noopInvoiceRepo) Get(context.Context, uint64) (*billing.Invoice, error) {
	return nil, billing.ErrInvoiceNotFound
}
func (noopInvoiceRepo) ListByUser(context.Context, uint64, string, bool, int32, int32) ([]billing.Invoice, error) {
	return nil, nil
}
func (noopInvoiceRepo) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }
func (noopInvoiceRepo) ListByOrder(context.Context, uint64) ([]billing.Invoice, error) {
	return nil, nil
}
func (noopInvoiceRepo) ListRequiringRefund(context.Context, int32) ([]billing.Invoice, error) {
	return nil, nil
}

// buildingOpenOrdersHandlerForTest 构造只验证键格式的订单开放 handler。
func buildingOpenOrdersHandlerForTest() (*billing.OpenOrdersHandler, error) {
	svc, err := billing.NewOrderService(noopOrderRepo{})
	if err != nil {
		return nil, err
	}
	return billing.NewOpenOrdersHandler(svc)
}

// noopOrderRepo 是空实现的订单仓储。
type noopOrderRepo struct{}

func (noopOrderRepo) Get(context.Context, uint64) (*billing.Order, error) {
	return nil, billing.ErrOrderNotFound
}
func (noopOrderRepo) ListByUser(context.Context, uint64, string, bool, int32, int32) ([]billing.Order, error) {
	return nil, nil
}
func (noopOrderRepo) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }

// buildingOpenLedgerHandlerForTest 构造只验证键格式的流水开放 handler。
func buildingOpenLedgerHandlerForTest() (*finance.OpenLedgerHandler, error) {
	return finance.NewOpenLedgerHandler(noopLedgerReader{})
}

// noopLedgerReader 是空实现的流水查询。
type noopLedgerReader struct{}

func (noopLedgerReader) QueryClient(context.Context, uint64, *finance.LedgerQuery) ([]finance.LedgerEntry, int64, error) {
	return nil, 0, nil
}
func (noopLedgerReader) QueryAdmin(context.Context, *finance.LedgerQuery) ([]finance.LedgerEntry, int64, error) {
	return nil, 0, nil
}
func (noopLedgerReader) ReadServiceLedger(context.Context, uint64, uint64, int, int) (finance.ServiceLedgerResult, error) {
	return finance.ServiceLedgerResult{}, nil
}

// buildingOpenCallLogsHandlerForTest 构造只验证键格式的调用记录开放 handler。
func buildingOpenCallLogsHandlerForTest() (*identity.OpenCallLogsHandler, error) {
	secrets, err := identity.NewCodeSecrets("test-secret-key-for-call-logs-only")
	if err != nil {
		return nil, err
	}
	_ = secrets
	svc, err := identity.NewAPIKeyService(identity.APIKeyServiceDeps{
		Repo:   noopAPIKeyAdminRepo{},
		Cipher: noopCipher{},
		IsDup:  func(error) bool { return false },
	})
	if err != nil {
		return nil, err
	}
	return identity.NewOpenCallLogsHandler(svc)
}

// noopAPIKeyAdminRepo 是空实现的密钥仓储。
type noopAPIKeyAdminRepo struct{}

func (noopAPIKeyAdminRepo) Create(context.Context, identity.APIKey, string) (uint64, error) {
	return 0, nil
}
func (noopAPIKeyAdminRepo) GetByIDForUser(context.Context, uint64, uint64) (identity.APIKey, error) {
	return identity.APIKey{}, identity.ErrAPIKeyNotFound
}
func (noopAPIKeyAdminRepo) ListByUser(context.Context, uint64) ([]identity.APIKey, error) {
	return nil, nil
}
func (noopAPIKeyAdminRepo) Update(context.Context, uint64, uint64, identity.APIKeyPatch) (int64, error) {
	return 0, nil
}
func (noopAPIKeyAdminRepo) Delete(context.Context, uint64, uint64) (int64, error) { return 0, nil }
func (noopAPIKeyAdminRepo) SetDisabled(context.Context, uint64, uint64, bool, time.Time) (int64, error) {
	return 0, nil
}
func (noopAPIKeyAdminRepo) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }
func (noopAPIKeyAdminRepo) ListCallLogs(context.Context, uint64, uint64, int32, int32) ([]identity.APICallLog, int64, error) {
	return nil, 0, nil
}

// noopCipher 是空实现的密钥加密器。
type noopCipher struct{}

func (noopCipher) Encrypt(string) (string, error) { return "x", nil }

// buildingOpenSmsHandlerForTest 构造只验证键格式的短信开放 handler。
func buildingOpenSmsHandlerForTest() (*sms.OpenSmsHandler, error) {
	msgSvc, err := sms.NewMessageReadService(noopMessageReadRepo{})
	if err != nil {
		return nil, err
	}
	sigSvc, err := sms.NewSignatureService(noopSignatureRepo{}, nil)
	if err != nil {
		return nil, err
	}
	packSvc, err := sms.NewPackageService(noopResourcePackRepo{}, nil)
	if err != nil {
		return nil, err
	}
	return sms.NewOpenSmsHandler(msgSvc, sigSvc, packSvc)
}

type noopMessageReadRepo struct{}

func (noopMessageReadRepo) ListMessages(context.Context, sms.MessageListQuery) ([]sms.MessageRecord, int64, error) {
	return nil, 0, nil
}
func (noopMessageReadRepo) GetMessage(context.Context, uint64, uint64) (*sms.MessageRecord, error) {
	return nil, errs.New(errs.CodePLTNotFound, "not found")
}
func (noopMessageReadRepo) ListRecipients(context.Context, uint64, int, int) ([]sms.RecipientRecord, int64, error) {
	return nil, 0, nil
}
func (noopMessageReadRepo) AggregateMessages(context.Context, sms.MessageAggregateQuery) ([]sms.AggregateRecord, error) {
	return nil, nil
}

type noopSignatureRepo struct{}

func (noopSignatureRepo) List(context.Context, sms.SignatureQuery) ([]sms.Signature, error) {
	return nil, nil
}
func (noopSignatureRepo) Count(context.Context, sms.SignatureQuery) (int64, error) { return 0, nil }
func (noopSignatureRepo) GetForAdmin(context.Context, uint64) (*sms.SignatureWithUser, error) {
	return nil, sms.ErrSignatureNotFound
}
func (noopSignatureRepo) GetOwned(context.Context, uint64, uint64) (*sms.Signature, error) {
	return nil, errs.New(errs.CodePLTNotFound, "not found")
}

type noopResourcePackRepo struct{}

func (noopResourcePackRepo) ListByUser(context.Context, uint64, time.Time, int32, int32) ([]sms.ResourcePack, error) {
	return nil, nil
}
func (noopResourcePackRepo) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }
func (noopResourcePackRepo) GetOwned(context.Context, uint64, uint64) (*sms.ResourcePack, error) {
	return nil, errs.New(errs.CodePLTNotFound, "not found")
}
func (noopResourcePackRepo) ListTransactions(context.Context, uint64, uint64, int32, int32) ([]sms.PackTransaction, error) {
	return nil, nil
}
func (noopResourcePackRepo) CountTransactions(context.Context, uint64, uint64) (int64, error) {
	return 0, nil
}
func (noopResourcePackRepo) ListCatalog(context.Context) ([]sms.PackageSKU, error) {
	return nil, nil
}

// buildingOpenServicesHandlerForTest 构造只验证键格式的服务开放 handler。
func buildingOpenServicesHandlerForTest() (*catalog.OpenServicesHandler, error) {
	svc, err := catalog.NewServiceService(noopCatalogServiceRepo{})
	if err != nil {
		return nil, err
	}
	return catalog.NewOpenServicesHandler(svc, nil)
}

// noopCatalogServiceRepo 是空实现的服务实例仓储。
type noopCatalogServiceRepo struct{}

func (noopCatalogServiceRepo) Get(context.Context, uint64) (*catalog.Service, error) {
	return nil, errs.New(errs.CodePLTNotFound, "not found")
}
func (noopCatalogServiceRepo) ListByUser(context.Context, uint64, int32, int32) ([]catalog.Service, error) {
	return nil, nil
}
func (noopCatalogServiceRepo) CountByUser(context.Context, uint64) (int64, error) { return 0, nil }
func (noopCatalogServiceRepo) ListByUserFiltered(context.Context, catalog.ServiceListFilter) ([]catalog.Service, error) {
	return nil, nil
}
func (noopCatalogServiceRepo) CountByUserFiltered(context.Context, catalog.ServiceListFilter) (int64, error) {
	return 0, nil
}
func (noopCatalogServiceRepo) CountByProductType(context.Context, uint64, time.Time) ([]catalog.ProductTypeCount, error) {
	return nil, nil
}
func (noopCatalogServiceRepo) ListExpiring(context.Context, time.Time, time.Time, int32) ([]catalog.Service, error) {
	return nil, nil
}

// TestOpenServiceWriteRoutesMounted：服务写端点的开放挂载必须产出正确的键。
//
// 不复用 openRealHandlers：那需要构造一整套上游用例。这里直接调用
// ConsoleHandlersMountOpen，验证「路径与契约逐字一致」这一唯一关心点——
// 路径写错会让接线静默失效（handler 在但路由匹配不到）。
func TestOpenServiceWriteRoutesMounted(t *testing.T) {
	// 四个 handler 只用于取方法值，不发起请求，因此用零值指针即可。
	sub := chi.NewRouter()
	services.ConsoleHandlersMountOpen(&services.PowerHandler{}, &services.ReinstallHandler{},
		&services.SecurityGroupHandler{}, &services.VncNatHandler{},
		services.OpenUserResolver(), sub)

	got := map[string]bool{}
	if err := chi.Walk(sub, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		got[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}

	want := []string{
		"POST /open/services/{id}/power_actions",
		"POST /open/services/{id}/password_resets",
		"GET /open/services/{id}/reinstallations/options",
		"POST /open/services/{id}/reinstallations",
		"GET /open/services/{id}/security_groups",
		"POST /open/services/{id}/security_groups",
		"GET /open/services/{id}/security_groups/{group_id}/rules",
		"POST /open/services/{id}/security_groups/{group_id}/rules",
		"POST /open/services/{id}/security_groups/{group_id}/apply",
		"GET /open/services/{id}/nat_forwardings",
		"POST /open/services/{id}/nat_forwardings",
		"DELETE /open/services/{id}/nat_forwardings/{forwarding_id}",
	}
	for _, k := range want {
		if !got[k] {
			t.Errorf("开放写端点 %s 未注册（路径与契约不一致）", k)
		}
	}
}

// buildingSendMessageServiceForTest 构造只验证键格式的发送服务。
func buildingSendMessageServiceForTest() (*sms.SendMessageService, error) {
	return sms.NewSendMessageService(noopMessageSender{}, stubSenderForTest{},
		stubCipherForTest{}, stubHasherForTest{}, nil)
}

type noopMessageSender struct{}

func (noopMessageSender) LoadApprovedSignature(context.Context, uint64, uint64) (*sms.Signature, error) {
	return nil, sms.ErrSignatureNotApproved
}
func (noopMessageSender) LoadApprovedTemplate(context.Context, uint64, *uint64) (*sms.TemplateView, error) {
	return nil, nil
}
func (noopMessageSender) AccountReady(context.Context, uint64) error { return nil }
func (noopMessageSender) PlanBilling(context.Context, uint64, int64) (*sms.BillingPlan, error) {
	return &sms.BillingPlan{}, nil
}
func (noopMessageSender) InsertBatch(context.Context, sms.TestBatchInsert) (uint64, error) {
	return 0, nil
}
func (noopMessageSender) ChargeBilling(context.Context, uint64, uint64, *sms.BillingPlan) error {
	return nil
}
func (noopMessageSender) RefundBilling(context.Context, uint64, uint64, *sms.BillingPlan) error {
	return nil
}
func (noopMessageSender) MarkResult(context.Context, uint64, *sms.TestSendResult, string, int64) error {
	return nil
}
func (noopMessageSender) SettleBilling(context.Context, uint64, uint64, *sms.BillingPlan, int64) error {
	return nil
}

type stubSenderForTest struct{}

func (stubSenderForTest) SendTest(context.Context, sms.TestSendRequest) (*sms.TestSendResult, error) {
	return &sms.TestSendResult{ProviderBatchID: "x"}, nil
}

type stubCipherForTest struct{}

func (stubCipherForTest) Encrypt(string) (string, error) { return "enc", nil }

type stubHasherForTest struct{}

func (stubHasherForTest) Hash(string) string { return "h" }

// noopSmsReceiptStore 是空实现的**短信**回执存储（与 notification 的同名桩区分）。
type noopSmsReceiptStore struct{}

func (noopSmsReceiptStore) ApplyReceipt(context.Context, *sms.SmsReceiptInput) (sms.ReceiptOutcome, error) {
	return sms.ReceiptIgnored, nil
}
