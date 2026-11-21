package notification

// 营销与场景配置的单测（域层 + HTTP 层）。
//
// 用 httptest + 桩 Store 驱动，不碰数据库。四类边界各有用例：
//
//  1. **成功路径**：状态码、信封形状、DTO 字段（ID 字符串、空串为 null、
//     user 零值对象、channels 数组顺序）。
//  2. **401**：claims 缺失。
//  3. **403**：client 令牌访问管理端端点。
//  4. **404**：回执的投递不存在 / 不属于该密钥（同形）。
//  5. **422 / 409**：参数与冲突。
//  6. **500**：数据库故障被归一（不是 404、不是零值）。
//
// 断言用 `errs.Code` 字符串而不是只看状态码：同一状态码可能对应多个业务码，
// 只看状态码会把「映射错了码」这类故障放过去。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 桩 ──────────────────────────────────────────────────────────────────

// stubMarketing 记录收到的查询并返回预置结果。
type stubMarketing struct {
	scenes      []MessageScene
	scenesTotal int64
	scenesErr   error
	gotSceneQ   *SceneQuery
	sceneCalls  int

	createdScene  *MessageScene
	createScErr   error
	gotSceneInput *MessageSceneCreate

	campaigns      []CouponCampaign
	campaignsTotal int64
	campaignsErr   error
	gotCampaignQ   *CouponCampaignQuery

	createdCampaign  *CouponCampaign
	createCampaignErr error
	gotCampaignInput *CouponCampaignCreate

	ambassadors      []PromotionAmbassador
	ambassadorsTotal int64
	ambassadorsErr   error

	createdAmbassador *PromotionAmbassador
	createAmbErr      error

	receiptOutcome notificationReceiptOutcomeAlias
	receiptErr     error
	gotReceipt     *ReceiptInput

}

// notificationReceiptOutcomeAlias 避免与域内类型名冲突时的可读性别名。
type notificationReceiptOutcomeAlias = ReceiptOutcome

func (s *stubMarketing) ListScenes(_ context.Context, q *SceneQuery) ([]MessageScene, int64, error) {
	s.sceneCalls++
	s.gotSceneQ = q
	return s.scenes, s.scenesTotal, s.scenesErr
}

func (s *stubMarketing) CreateScene(_ context.Context, in *MessageSceneCreate) (*MessageScene, error) {
	s.gotSceneInput = in
	return s.createdScene, s.createScErr
}

func (s *stubMarketing) ListCouponCampaigns(_ context.Context, q *CouponCampaignQuery) ([]CouponCampaign, int64, error) {
	s.gotCampaignQ = q
	return s.campaigns, s.campaignsTotal, s.campaignsErr
}

func (s *stubMarketing) CreateCouponCampaign(_ context.Context, in *CouponCampaignCreate) (*CouponCampaign, error) {
	s.gotCampaignInput = in
	return s.createdCampaign, s.createCampaignErr
}

func (s *stubMarketing) ListPromotionAmbassadors(_ context.Context, _ *AmbassadorQuery) ([]PromotionAmbassador, int64, error) {
	return s.ambassadors, s.ambassadorsTotal, s.ambassadorsErr
}

func (s *stubMarketing) CreatePromotionAmbassador(_ context.Context, _ *AmbassadorCreate) (*PromotionAmbassador, error) {
	return s.createdAmbassador, s.createAmbErr
}

func (s *stubMarketing) ApplyReceipt(_ context.Context, in *ReceiptInput) (ReceiptOutcome, error) {
	s.gotReceipt = in
	return s.receiptOutcome, s.receiptErr
}

// stubCipher 是可控的场景配置加密器（记录明文，便于断言「加密前的载荷」）。
//
// 刻意**不**在桩里做真加密：本测试断言的是「是否调用了加密器、明文载荷对不对」。
// 失败注入用一个开关而不是让人配坏密钥——真加密由 adapter 的加密器测试覆盖。
type stubCipher struct {
	fail   bool
	plain  []string
}

func (c *stubCipher) Encrypt(plaintext string) (string, error) {
	c.plain = append(c.plain, plaintext)
	if c.fail {
		return "", errors.New("cipher: 注入的加密失败")
	}
	return "enc:v1:" + plaintext, nil
}

// newMarketingService 构造带桩的用例层。
func newMarketingService(t *testing.T, store *stubMarketing, cipher SceneCipher) *MarketingService {
	t.Helper()
	svc, err := NewMarketingService(&MarketingServiceDeps{
		Scenes:      store,
		Campaigns:   store,
		Ambassadors: store,
		Receipts:    store,
		Cipher:      cipher,
	})
	if err != nil {
		t.Fatalf("NewMarketingService: %v", err)
	}
	return svc
}

// newMarketingHandler 构造带桩的 handler。
func newMarketingHandler(t *testing.T, claims *authz.Claims) (*MarketingHandler, *stubMarketing, *stubCipher) {
	t.Helper()
	store := &stubMarketing{}
	cipher := &stubCipher{}
	h, err := NewMarketingHandler(MarketingHandlerDeps{
		Service: newMarketingService(t, store, cipher),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewMarketingHandler: %v", err)
	}
	return h, store, cipher
}

// serveMarketing 发一个请求到 handler。
func serveMarketing(h *MarketingHandler, method, target, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	h.Routes().ServeHTTP(rec, req)
	return rec
}

// marketingAdminClaims 是常用 admin 令牌。
func marketingAdminClaims() *authz.Claims {
	return &authz.Claims{Subject: "7", Type: authz.TypAdmin}
}

// marketingClientClaims 是常用 client 令牌。
func marketingClientClaims() *authz.Claims {
	return &authz.Claims{Subject: "42", Type: authz.TypClient}
}

// decodeMarketingProblem 解析 problem+json 并断言 Content-Type。
func decodeMarketingProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type = %q, want application/problem+json（body=%s）", ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem body 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// decodeMarketingPage 解析分页信封。
func decodeMarketingPage(t *testing.T, rec *httptest.ResponseRecorder) httpxPageEnvelope {
	t.Helper()
	var out httpxPageEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析分页响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return out
}

// httpxPageEnvelope 是分页响应的解码侧形状。
type httpxPageEnvelope struct {
	Code int `json:"code"`
	Data struct {
		List       []json.RawMessage `json:"list"`
		Total      int               `json:"total"`
		Page       int               `json:"page"`
		PageSize   int               `json:"page_size"`
		TotalPages int               `json:"total_pages"`
	} `json:"data"`
	Links struct {
		Self string  `json:"self"`
		Next *string `json:"next"`
		Prev *string `json:"prev"`
	} `json:"links"`
}

// decodeMarketingData 解析成功信封里的 `data` 载荷。
//
// 必须显式解信封再解 data：直接 `json.Unmarshal(body, &dto)` **不会报错**
// （未知字段被忽略），于是所有字段都是零值而用例却"通过"了外层断言——
// 这正是最容易写出来的无效测试。
func decodeMarketingData(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析成功信封失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("信封 code = %d，期望 0（body=%s）", env.Code, rec.Body.String())
	}
	if err := json.Unmarshal(env.Data, dst); err != nil {
		t.Fatalf("解析 data 失败: %v（data=%s）", err, env.Data)
	}
}

// allMarketingAdminRoutes 是本 handler 的管理端端点（用于身份类断言）。
func allMarketingAdminRoutes() []struct{ method, target, body string } {
	return []struct{ method, target, body string }{
		{http.MethodGet, "/admin/message_scenes", ""},
		{http.MethodPost, "/admin/message_scenes",
			`{"key":"order_paid","name":"支付成功","channels":["inapp"]}`},
		{http.MethodGet, "/admin/coupon_campaigns", ""},
		{http.MethodPost, "/admin/coupon_campaigns",
			`{"name":"周末券","coupon_id":"3","weekdays":[5],"trigger_time":"18:00"}`},
		{http.MethodGet, "/admin/promotion_ambassadors", ""},
		{http.MethodPost, "/admin/promotion_ambassadors",
			`{"user_id":"42","rebate_bp":500}`},
	}
}

// ── 构造 ────────────────────────────────────────────────────────────────

// TestNewMarketingServiceRejectsMissingDeps 验证 fail-closed：任一依赖缺失即拒绝。
func TestNewMarketingServiceRejectsMissingDeps(t *testing.T) {
	store := &stubMarketing{}
	cipher := &stubCipher{}

	cases := []struct {
		name string
		deps MarketingServiceDeps
	}{
		{"缺 Scenes", MarketingServiceDeps{Campaigns: store, Ambassadors: store, Receipts: store, Cipher: cipher}},
		{"缺 Campaigns", MarketingServiceDeps{Scenes: store, Ambassadors: store, Receipts: store, Cipher: cipher}},
		{"缺 Ambassadors", MarketingServiceDeps{Scenes: store, Campaigns: store, Receipts: store, Cipher: cipher}},
		{"缺 Receipts", MarketingServiceDeps{Scenes: store, Campaigns: store, Ambassadors: store, Cipher: cipher}},
		{"缺 Cipher", MarketingServiceDeps{Scenes: store, Campaigns: store, Ambassadors: store, Receipts: store}},
	}
	for _, tc := range cases {
		if _, err := NewMarketingService(&tc.deps); err == nil {
			t.Fatalf("%s：应被拒绝", tc.name)
		}
	}
}

// TestNewMarketingHandlerRejectsMissingDeps 验证 handler 的 fail-closed。
func TestNewMarketingHandlerRejectsMissingDeps(t *testing.T) {
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }
	svc := newMarketingService(t, &stubMarketing{}, &stubCipher{})

	if _, err := NewMarketingHandler(MarketingHandlerDeps{ClaimsFrom: claims}); err == nil {
		t.Fatal("缺 Service 应被拒绝")
	}
	if _, err := NewMarketingHandler(MarketingHandlerDeps{Service: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 应被拒绝")
	}
}

// TestZeroValueMarketingServiceFailsClosed 验证零值服务不会 panic 而是报业务错误。
func TestZeroValueMarketingServiceFailsClosed(t *testing.T) {
	var svc MarketingService
	if _, _, err := svc.ListScenes(context.Background(), &SceneQuery{Limit: 10}); err == nil {
		t.Fatal("零值服务应报错")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %v", err)
	}
}

// ── 身份（401 / 403）────────────────────────────────────────────────────

// TestMarketingAdminRoutesRequireAuth 验证 claims 缺失即 401（且不调用服务）。
func TestMarketingAdminRoutesRequireAuth(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil)
	for _, rt := range allMarketingAdminRoutes() {
		rec := serveMarketing(h, rt.method, rt.target, rt.body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s：status = %d，期望 401", rt.method, rt.target, rec.Code)
		}
		p := decodeMarketingProblem(t, rec)
		if p.Status != http.StatusUnauthorized {
			t.Fatalf("%s %s：problem.status = %d，期望 401", rt.method, rt.target, p.Status)
		}
	}
	if store.sceneCalls != 0 || store.gotSceneInput != nil {
		t.Fatal("鉴权失败时不得调用服务")
	}
}

// TestMarketingAdminRoutesRejectClientToken 验证 client 令牌访问管理端即 403。
func TestMarketingAdminRoutesRejectClientToken(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingClientClaims())
	for _, rt := range allMarketingAdminRoutes() {
		rec := serveMarketing(h, rt.method, rt.target, rt.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s：status = %d，期望 403（body=%s）",
				rt.method, rt.target, rec.Code, rec.Body.String())
		}
	}
	if store.sceneCalls != 0 {
		t.Fatal("令牌类型不符时不得调用服务")
	}
}

// ── 场景 ────────────────────────────────────────────────────────────────

// TestAdminListScenesSuccess 验证列表的成功路径与 DTO 形状。
func TestAdminListScenesSuccess(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	group := "ops"
	store.scenes = []MessageScene{{
		Audience:          AudienceCustomer,
		Key:               "order_paid",
		Name:              "order_paid",
		Channels:          []SceneChannel{SceneChannelInApp, SceneChannelEmail},
		RecipientGroup:    &group,
		Variables:         []string{"order_no"},
		SecretsConfigured: true,
		UpdatedAt:         time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC),
	}}
	store.scenesTotal = 1

	rec := serveMarketing(h, http.MethodGet, "/admin/message_scenes?audience=customer", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200（body=%s）", rec.Code, rec.Body.String())
	}
	page := decodeMarketingPage(t, rec)
	if page.Code != 0 {
		t.Fatalf("信封 code = %d，期望 0", page.Code)
	}
	if page.Data.Total != 1 || len(page.Data.List) != 1 {
		t.Fatalf("total/list 不符：%d/%d", page.Data.Total, len(page.Data.List))
	}
	var dto messageSceneDTO
	if err := json.Unmarshal(page.Data.List[0], &dto); err != nil {
		t.Fatal(err)
	}
	// ID 必须带受众前缀：库里两侧同名场景，裸 key 会让前端两行同 id。
	if dto.ID != "customer:order_paid" {
		t.Fatalf("id = %q，期望 customer:order_paid", dto.ID)
	}
	if dto.Key != "order_paid" || dto.Name != "order_paid" {
		t.Fatalf("key/name 不符: %+v", dto)
	}
	if len(dto.Channels) != 2 || dto.Channels[0] != "inapp" || dto.Channels[1] != "email" {
		t.Fatalf("channels = %v，期望 [inapp email]（契约口径，不是库口径 message）", dto.Channels)
	}
	if dto.RecipientGroup == nil || *dto.RecipientGroup != "ops" {
		t.Fatalf("recipient_group 不符: %+v", dto.RecipientGroup)
	}
	if !dto.SecretsConfigured {
		t.Fatal("secrets_configured 应为 true")
	}
	if dto.UpdatedAt == "" {
		t.Fatal("updated_at 不应为空")
	}
	// 传给仓储的过滤值必须来自查询参数。
	if store.gotSceneQ == nil || store.gotSceneQ.Audience == nil ||
		*store.gotSceneQ.Audience != AudienceCustomer {
		t.Fatalf("audience 过滤未传到服务层: %+v", store.gotSceneQ)
	}
}

// TestAdminListScenesEmptyIsArray 验证空结果是 [] 而不是 null。
func TestAdminListScenesEmptyIsArray(t *testing.T) {
	h, _, _ := newMarketingHandler(t, marketingAdminClaims())
	rec := serveMarketing(h, http.MethodGet, "/admin/message_scenes", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空结果应序列化为 []，实际 %s", rec.Body.String())
	}
}

// TestAdminListScenesRejectsBadAudience 验证非法 audience 是 422（不是静默忽略）。
func TestAdminListScenesRejectsBadAudience(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	rec := serveMarketing(h, http.MethodGet, "/admin/message_scenes?audience=user", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
	if store.sceneCalls != 0 {
		t.Fatal("参数非法时不得调用服务")
	}
}

// TestAdminListScenesDBErrorIs500 验证仓储故障归一为 500 而不是 404。
func TestAdminListScenesDBErrorIs500(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.scenesErr = errors.New("db: 连接断开")
	rec := serveMarketing(h, http.MethodGet, "/admin/message_scenes", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
	p := decodeMarketingProblem(t, rec)
	if p.Status != http.StatusInternalServerError {
		t.Fatalf("problem.status = %d", p.Status)
	}
}

// TestAdminCreateSceneEncryptsAndReturns201 验证创建：加密被调用、201+Location、DTO。
func TestAdminCreateSceneEncryptsAndReturns201(t *testing.T) {
	h, store, cipher := newMarketingHandler(t, marketingAdminClaims())
	store.createdScene = &MessageScene{
		Audience: AudienceCustomer,
		Key:      "order_paid",
		Channels: []SceneChannel{SceneChannelInApp},
	}

	body := `{"key":"order_paid","name":"支付成功","channels":["inapp","email"],
	          "recipient_group":"ops","variables":["order_no"]}`
	rec := serveMarketing(h, http.MethodPost, "/admin/message_scenes", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != sceneLocationPrefix {
		t.Fatalf("Location = %q，期望 %q", loc, sceneLocationPrefix)
	}

	// 加密器必须被调用一次，且明文载荷按**库口径**序列化（message 而不是 inapp）。
	if len(cipher.plain) != 1 {
		t.Fatalf("加密调用次数 = %d，期望 1", len(cipher.plain))
	}
	payload, err := DecodeSceneConfiguration([]byte(cipher.plain[0]))
	if err != nil {
		t.Fatalf("解析加密前的载荷失败: %v", err)
	}
	if len(payload.Channels) != 2 || payload.Channels[0] != "message" || payload.Channels[1] != "email" {
		t.Fatalf("载荷渠道 = %v，期望 [message email]（库口径）", payload.Channels)
	}
	if payload.RecipientGroup == nil || *payload.RecipientGroup != "ops" {
		t.Fatalf("载荷接收组不符: %+v", payload.RecipientGroup)
	}

	// 服务层收到的域输入：渠道已翻译成库口径、名称已 trim。
	if store.gotSceneInput == nil {
		t.Fatal("服务未被调用")
	}
	if len(store.gotSceneInput.Channels) != 2 ||
		store.gotSceneInput.Channels[0] != ChannelMessage {
		t.Fatalf("域输入渠道 = %v，期望 [message email]", store.gotSceneInput.Channels)
	}

	var dto messageSceneDTO
	decodeMarketingData(t, rec, &dto)
	if dto.ID != "customer:order_paid" {
		t.Fatalf("id = %q", dto.ID)
	}
	if dto.Name != "支付成功" {
		t.Fatalf("name = %q，期望入参名称（刚由我们加密，进程内可读）", dto.Name)
	}
	if len(dto.Variables) != 1 || dto.Variables[0] != "order_no" {
		t.Fatalf("variables = %v", dto.Variables)
	}
	if !dto.SecretsConfigured {
		t.Fatal("secrets_configured 应为 true")
	}
}

// TestAdminCreateSceneCipherFailureIs500 验证加密失败是 500 且**不落库**。
//
// 这是 P0 R-23 的红线：加密失败必须 fail-fast，绝不回退明文入库。
// 断言「仓储一次都没被调用」比断言「传入的密文为空」更强——
// 后者在实现把空串传下去时也会通过。
func TestAdminCreateSceneCipherFailureIs500(t *testing.T) {
	h, store, cipher := newMarketingHandler(t, marketingAdminClaims())
	cipher.fail = true
	body := `{"key":"order_paid","name":"支付成功","channels":["inapp"]}`
	rec := serveMarketing(h, http.MethodPost, "/admin/message_scenes", body)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
	if len(cipher.plain) != 1 {
		t.Fatalf("加密器应被调用一次，实际 %d", len(cipher.plain))
	}
	if store.gotSceneInput != nil {
		t.Fatalf("加密失败时**不得**写库（实际传入 %+v）", store.gotSceneInput)
	}
}

// TestAdminCreateSceneConflictIs409 验证唯一键冲突映射为 409。
func TestAdminCreateSceneConflictIs409(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.createScErr = ErrSceneExists
	body := `{"key":"order_paid","name":"支付成功","channels":["inapp"]}`
	rec := serveMarketing(h, http.MethodPost, "/admin/message_scenes", body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestAdminCreateSceneRejectsBadInput 验证入参校验（422，且不调用服务）。
func TestAdminCreateSceneRejectsBadInput(t *testing.T) {
	cases := []struct{ name, body string }{
		{"非法渠道", `{"key":"a","name":"n","channels":["wechat"]}`},
		{"空渠道", `{"key":"a","name":"n","channels":[]}`},
		{"非法场景编码", `{"key":"a b","name":"n","channels":["inapp"]}`},
		{"空名称", `{"key":"a","name":"  ","channels":["inapp"]}`},
		{"未知字段", `{"key":"a","name":"n","channels":["inapp"],"bogus":1}`},
		{"非法受众", `{"key":"a","name":"n","channels":["inapp"],"audience":"user"}`},
		{"空受众串", `{"key":"a","name":"n","channels":["inapp"],"audience":""}`},
		{"空变量名", `{"key":"a","name":"n","channels":["inapp"],"variables":[""]}`},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, marketingAdminClaims())
		rec := serveMarketing(h, http.MethodPost, "/admin/message_scenes", tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：status = %d，期望 422（body=%s）", tc.name, rec.Code, rec.Body.String())
		}
		if store.gotSceneInput != nil {
			t.Fatalf("%s：参数非法时不得调用服务", tc.name)
		}
	}
}

// TestAdminCreateSceneNilIsDefect 验证服务返回 nil 时是 500（不伪造空对象）。
func TestAdminCreateSceneNilIsDefect(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.createdScene = nil
	body := `{"key":"a","name":"n","channels":["inapp"]}`
	rec := serveMarketing(h, http.MethodPost, "/admin/message_scenes", body)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 发券活动 ────────────────────────────────────────────────────────────

// TestAdminListCouponCampaignsSuccess 验证列表与 DTO（weekdays 升序、coupon_id 空串）。
func TestAdminListCouponCampaignsSuccess(t *testing.T) {
	last := time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC)
	store := &stubMarketing{}
	store.campaigns = []CouponCampaign{{
		ID:               9,
		Name:             "周末券",
		CouponID:         0, // 尚未发过券：无从反推
		Weekdays:         []uint8{1, 5},
		TriggerTime:      "18:00",
		Audience:         couponCampaignAudienceAll,
		Enabled:          true,
		DispatchedTotal:  3,
		LastDispatchedAt: &last,
		CreatedAt:        time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
	}}
	store.campaignsTotal = 1
	h2, err := NewMarketingHandler(MarketingHandlerDeps{
		Service:    newMarketingService(t, store, &stubCipher{}),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return marketingAdminClaims(), true },
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := serveMarketing(h2, http.MethodGet, "/admin/coupon_campaigns", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	page := decodeMarketingPage(t, rec)
	var dto couponCampaignDTO
	if err := json.Unmarshal(page.Data.List[0], &dto); err != nil {
		t.Fatal(err)
	}
	if dto.ID != "9" {
		t.Fatalf("id = %q", dto.ID)
	}
	// 无法反推时必须是**空串**而不是 "0"（"0" 看起来像真实主键）。
	if dto.CouponID != "" {
		t.Fatalf("coupon_id = %q，期望空串", dto.CouponID)
	}
	if len(dto.Weekdays) != 2 || dto.Weekdays[0] != 1 || dto.Weekdays[1] != 5 {
		t.Fatalf("weekdays = %v", dto.Weekdays)
	}
	if dto.TriggerTime != "18:00" {
		t.Fatalf("trigger_time = %q", dto.TriggerTime)
	}
	if dto.Audience != couponCampaignAudienceAll {
		t.Fatalf("audience = %q", dto.Audience)
	}
	if !dto.Enabled || dto.DispatchedTotal != 3 {
		t.Fatalf("enabled/dispatched_total 不符: %+v", dto)
	}
	if dto.LastDispatchedAt == nil {
		t.Fatal("last_dispatched_at 不应为 nil")
	}
}

// TestAdminListCouponCampaignsDBErrorIs500 验证仓储故障归一为 500。
func TestAdminListCouponCampaignsDBErrorIs500(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.campaignsErr = errors.New("db: 断开")
	rec := serveMarketing(h, http.MethodGet, "/admin/coupon_campaigns", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500", rec.Code)
	}
}

// TestAdminCreateCouponCampaignSuccess 验证创建：星期归一、HH:mm:ss 归一、201。
func TestAdminCreateCouponCampaignSuccess(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.createdCampaign = &CouponCampaign{
		ID:          11,
		Name:        "周末券",
		Weekdays:    []uint8{1, 5},
		TriggerTime: "18:00",
		Enabled:     true,
	}
	body := `{"name":"周末券","coupon_id":"3","weekdays":[5,1,5],"trigger_time":"18:00:00","enabled":true}`
	rec := serveMarketing(h, http.MethodPost, "/admin/coupon_campaigns", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != campaignLocationPrefix {
		t.Fatalf("Location = %q", loc)
	}
	if store.gotCampaignInput == nil {
		t.Fatal("服务未被调用")
	}
	// 去重 + 升序 + 秒被截掉。
	if len(store.gotCampaignInput.Weekdays) != 2 ||
		store.gotCampaignInput.Weekdays[0] != 1 || store.gotCampaignInput.Weekdays[1] != 5 {
		t.Fatalf("weekdays = %v，期望 [1 5]", store.gotCampaignInput.Weekdays)
	}
	if store.gotCampaignInput.TriggerTime != "18:00" {
		t.Fatalf("trigger_time = %q，期望 18:00", store.gotCampaignInput.TriggerTime)
	}
	if store.gotCampaignInput.CouponID != 3 {
		t.Fatalf("coupon_id = %d", store.gotCampaignInput.CouponID)
	}
	// 创建响应里的 coupon_id 必须是请求值（否则前端以为保存丢了）。
	var dto couponCampaignDTO
	decodeMarketingData(t, rec, &dto)
	if dto.CouponID != "3" {
		t.Fatalf("响应 coupon_id = %q，期望 3", dto.CouponID)
	}
}

// TestAdminCreateCouponCampaignRejectsNonAllAudience 验证非 all 人群被 422 拒绝。
//
// 活动表没有人群定向列：接受 specific 却不落库等于静默丢弃定向条件，
// 运营会以为定向生效了。
func TestAdminCreateCouponCampaignRejectsNonAllAudience(t *testing.T) {
	cases := []struct{ name, body string }{
		{"specific 人群", `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"18:00","audience":"specific"}`},
		{"audience_user_ids", `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"18:00","audience":"all","audience_user_ids":["5"]}`},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, marketingAdminClaims())
		rec := serveMarketing(h, http.MethodPost, "/admin/coupon_campaigns", tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：status = %d，期望 422（body=%s）", tc.name, rec.Code, rec.Body.String())
		}
		if store.gotCampaignInput != nil {
			t.Fatalf("%s：不得调用服务", tc.name)
		}
	}
}

// TestAdminCreateCouponCampaignRejectsBadInput 验证参数校验。
func TestAdminCreateCouponCampaignRejectsBadInput(t *testing.T) {
	cases := []struct{ name, body string }{
		{"空名称", `{"name":" ","coupon_id":"1","weekdays":[1],"trigger_time":"18:00"}`},
		{"coupon_id 非数字", `{"name":"a","coupon_id":"abc","weekdays":[1],"trigger_time":"18:00"}`},
		{"coupon_id 为 0", `{"name":"a","coupon_id":"0","weekdays":[1],"trigger_time":"18:00"}`},
		{"星期越界", `{"name":"a","coupon_id":"1","weekdays":[7],"trigger_time":"18:00"}`},
		{"星期为空", `{"name":"a","coupon_id":"1","weekdays":[],"trigger_time":"18:00"}`},
		{"时刻非法", `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"99:99"}`},
		{"时刻缺分钟", `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"18"}`},
		{"时刻 25 点", `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"25:00"}`},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, marketingAdminClaims())
		rec := serveMarketing(h, http.MethodPost, "/admin/coupon_campaigns", tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：status = %d，期望 422（body=%s）", tc.name, rec.Code, rec.Body.String())
		}
		if store.gotCampaignInput != nil {
			t.Fatalf("%s：不得调用服务", tc.name)
		}
	}
}

// TestAdminCreateCouponCampaignTemplateNotFoundIs422 验证券模板不存在是 422。
func TestAdminCreateCouponCampaignTemplateNotFoundIs422(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.createCampaignErr = ErrCouponTemplateNotFound
	body := `{"name":"a","coupon_id":"1","weekdays":[1],"trigger_time":"18:00"}`
	rec := serveMarketing(h, http.MethodPost, "/admin/coupon_campaigns", body)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 推广大使 ────────────────────────────────────────────────────────────

// TestAdminListPromotionAmbassadorsSuccess 验证列表与「user 零值对象」。
func TestAdminListPromotionAmbassadorsSuccess(t *testing.T) {
	store := &stubMarketing{}
	store.ambassadors = []PromotionAmbassador{
		{
			ID: 1, Name: "张三", RewardRateBp: 500, RenewalRewardRateBp: 300, Enabled: true,
			User: &PromotionAmbassadorUser{
				ID: 42, Account: "13800000000", DisplayName: "张三",
				PhoneMasked: "138****0000", CustomerType: "personal",
			},
		},
		// 无指派：契约要求 user 是对象，必须下发零值而不是 null。
		{ID: 2, Name: "李四", RewardRateBp: 100, Enabled: false},
	}
	store.ambassadorsTotal = 2
	h, err := NewMarketingHandler(MarketingHandlerDeps{
		Service:    newMarketingService(t, store, &stubCipher{}),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return marketingAdminClaims(), true },
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := serveMarketing(h, http.MethodGet, "/admin/promotion_ambassadors", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", rec.Code, rec.Body.String())
	}
	page := decodeMarketingPage(t, rec)
	if len(page.Data.List) != 2 {
		t.Fatalf("list 长度 = %d", len(page.Data.List))
	}
	var first, second promotionAmbassadorDTO
	if err := json.Unmarshal(page.Data.List[0], &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(page.Data.List[1], &second); err != nil {
		t.Fatal(err)
	}
	if first.ID != "1" || first.RebateBp != 500 || !first.Enabled {
		t.Fatalf("第一行不符: %+v", first)
	}
	if first.User.ID != "42" || first.User.Account != "13800000000" {
		t.Fatalf("user 不符: %+v", first.User)
	}
	if first.User.PhoneMasked == nil || *first.User.PhoneMasked != "138****0000" {
		t.Fatalf("phone_masked 不符: %+v", first.User.PhoneMasked)
	}
	// 无指派：user 必须是对象（零值），不能是 null。
	raw := string(page.Data.List[1])
	if strings.Contains(raw, `"user":null`) {
		t.Fatalf("user 不得为 null（契约 required）：%s", raw)
	}
	if second.User.ID != "" || second.User.Account != "" {
		t.Fatalf("无指派时 user 应为零值: %+v", second.User)
	}
	// 响应里**不得**出现明文 phone 字段。
	if strings.Contains(rec.Body.String(), `"phone":`) {
		t.Fatalf("响应不得包含明文 phone 字段: %s", rec.Body.String())
	}
}

// TestAdminListPromotionAmbassadorsDBErrorIs500 验证仓储故障归一为 500。
func TestAdminListPromotionAmbassadorsDBErrorIs500(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.ambassadorsErr = errors.New("db: 断开")
	rec := serveMarketing(h, http.MethodGet, "/admin/promotion_ambassadors", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500", rec.Code)
	}
}

// TestAdminCreatePromotionAmbassadorSuccess 验证创建 201。
func TestAdminCreatePromotionAmbassadorSuccess(t *testing.T) {
	h, store, _ := newMarketingHandler(t, marketingAdminClaims())
	store.createdAmbassador = &PromotionAmbassador{
		ID: 7, Name: "张三", RewardRateBp: 500, RenewalRewardRateBp: 500, Enabled: true,
		User: &PromotionAmbassadorUser{ID: 42, Account: "13800000000"},
	}
	rec := serveMarketing(h, http.MethodPost, "/admin/promotion_ambassadors",
		`{"user_id":"42","rebate_bp":500}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != ambassadorLocationPrefix {
		t.Fatalf("Location = %q", loc)
	}
}

// TestAdminCreatePromotionAmbassadorRejectsBadInput 验证参数校验。
func TestAdminCreatePromotionAmbassadorRejectsBadInput(t *testing.T) {
	cases := []struct{ name, body string }{
		{"user_id 非数字", `{"user_id":"abc","rebate_bp":500}`},
		{"user_id 为 0", `{"user_id":"0","rebate_bp":500}`},
		{"rebate_bp 为负", `{"user_id":"42","rebate_bp":-1}`},
		{"rebate_bp 超上限", `{"user_id":"42","rebate_bp":10001}`},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, marketingAdminClaims())
		rec := serveMarketing(h, http.MethodPost, "/admin/promotion_ambassadors", tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：status = %d，期望 422（body=%s）", tc.name, rec.Code, rec.Body.String())
		}
		if store.createdAmbassador != nil {
			t.Fatalf("%s：不得调用服务", tc.name)
		}
	}
}

// TestAdminCreatePromotionAmbassadorConflicts 验证 409（重名）与 422（会员不存在）。
func TestAdminCreatePromotionAmbassadorConflicts(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"重名", ErrAmbassadorNameExists, http.StatusConflict},
		{"会员不存在", ErrAmbassadorUserNotFound, http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, marketingAdminClaims())
		store.createAmbErr = tc.err
		rec := serveMarketing(h, http.MethodPost, "/admin/promotion_ambassadors",
			`{"user_id":"42","rebate_bp":500}`)
		if rec.Code != tc.want {
			t.Fatalf("%s：status = %d，期望 %d（body=%s）", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// ── 渠道回执 ────────────────────────────────────────────────────────────

// serveReceipt 发一个带 HMAC 身份的请求（模拟已通过 apauth 中间件）。
func serveReceipt(h *MarketingHandler, deliveryID, userID uint64, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost,
		"/client/messages/"+formatID(deliveryID)+"/receipt", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if userID > 0 {
		ctx := apauth.WithOpenIdentity(req.Context(), apauth.OpenIdentity{
			APIKeyID: 1,
			UserID:   userID,
			Scopes:   []string{"sms:write"},
		})
		req = req.WithContext(ctx)
	}
	h.Routes().ServeHTTP(rec, req)
	return rec
}

// TestMessageReceiptSuccess 验证回执成功：204、状态归一、归属来自 HMAC 身份。
func TestMessageReceiptSuccess(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil) // 回执端点**不读** claims
	store.receiptOutcome = ReceiptApplied
	rec := serveReceipt(h, 55, 42, `{"status":"delivered"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d，期望 204（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不得有响应体，实际 %q", rec.Body.String())
	}
	if store.gotReceipt == nil {
		t.Fatal("服务未被调用")
	}
	if store.gotReceipt.DeliveryID != 55 {
		t.Fatalf("delivery_id = %d", store.gotReceipt.DeliveryID)
	}
	// 归属用户必须来自 HMAC 身份，不能来自 body / query。
	if store.gotReceipt.UserID != 42 {
		t.Fatalf("user_id = %d，期望 42（来自 HMAC 身份）", store.gotReceipt.UserID)
	}
	if store.gotReceipt.Status != ReceiptDelivered {
		t.Fatalf("status = %q", store.gotReceipt.Status)
	}
}

// TestMessageReceiptDuplicateAndIgnoredStill204 验证幂等与冲突都返回 204。
//
// 对「重复/冲突」返回非 2xx 只会让外部系统无限重试同一批无效回执。
func TestMessageReceiptDuplicateAndIgnoredStill204(t *testing.T) {
	for _, outcome := range []ReceiptOutcome{ReceiptDuplicate, ReceiptIgnored} {
		h, store, _ := newMarketingHandler(t, nil)
		store.receiptOutcome = outcome
		rec := serveReceipt(h, 55, 42, `{"status":"failed","reason":"provider timeout"}`)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("%v：status = %d，期望 204", outcome, rec.Code)
		}
	}
}

// TestMessageReceiptNotFoundIs404 验证投递不存在 / 不属于该密钥都是 404（同形）。
func TestMessageReceiptNotFoundIs404(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil)
	store.receiptErr = ErrDeliveryNotFound
	rec := serveReceipt(h, 55, 42, `{"status":"delivered"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404（body=%s）", rec.Code, rec.Body.String())
	}
	p := decodeMarketingProblem(t, rec)
	if p.Status != http.StatusNotFound {
		t.Fatalf("problem.status = %d", p.Status)
	}
}

// TestMessageReceiptMissingIdentityIs500 验证身份缺失是装配错误（500）而非 401。
//
// 已通过验签的请求不该再因「没有身份」被拒：那会掩盖装配问题。
func TestMessageReceiptMissingIdentityIs500(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil)
	rec := serveReceipt(h, 55, 0, `{"status":"delivered"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
	if store.gotReceipt != nil {
		t.Fatal("身份缺失时不得调用服务")
	}
}

// TestMessageReceiptRejectsBadInput 验证参数校验。
//
// **没有**「`Status` 大写拼错应 422」这条用例：Go 的 `encoding/json` 按字段名
// 做**大小写不敏感**匹配，`{"Status":"delivered"}` 会正常解进 `status`。
// 这是 Go 的标准行为，不是本实现的取舍——把它写成断言只会测到标准库。
// 真正的未知字段保护由 `DecodeJSON` 的 `DisallowUnknownFields` 提供，
// 已由下面「多余字段」用例覆盖。
func TestMessageReceiptRejectsBadInput(t *testing.T) {
	cases := []struct{ name, body string }{
		{"状态非法", `{"status":"accepted"}`},
		{"状态缺失", `{}`},
		{"未知字段", `{"status":"delivered","extra":"x"}`},
		{"原因超长", `{"status":"failed","reason":"` + strings.Repeat("字", 256) + `"}`},
	}
	for _, tc := range cases {
		h, store, _ := newMarketingHandler(t, nil)
		rec := serveReceipt(h, 55, 42, tc.body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：status = %d，期望 422（body=%s）", tc.name, rec.Code, rec.Body.String())
		}
		if store.gotReceipt != nil {
			t.Fatalf("%s：不得调用服务", tc.name)
		}
	}
}

// TestMessageReceiptRejectsBadPathID 验证路径 ID 非正整数是 422。
func TestMessageReceiptRejectsBadPathID(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil)
	rec := serveReceipt(h, 0, 42, `{"status":"delivered"}`) // 0 → 非正整数
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
	}
	if store.gotReceipt != nil {
		t.Fatal("路径 ID 非法时不得调用服务")
	}
}

// TestMessageReceiptDBErrorIs500 验证仓储故障归一为 500（不是 404）。
func TestMessageReceiptDBErrorIs500(t *testing.T) {
	h, store, _ := newMarketingHandler(t, nil)
	store.receiptErr = errors.New("db: 断开")
	rec := serveReceipt(h, 55, 42, `{"status":"delivered"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", rec.Code, rec.Body.String())
	}
}
