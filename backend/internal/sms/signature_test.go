package sms

// 签名端点（clientListSmsSignatures / clientGetSmsSignature /
// adminListSmsSignatures）与签名模型的单测。
//
// # 覆盖重点
//
//  1. **越权 404**：他人租户的签名与不存在的签名得到同一个 404，
//     响应里不出现「存在但不是你的」这类可枚举信息。
//  2. **平台预留签名不可见**：`is_platform=1` 行不出现在会员端列表与详情里
//     （替身按 SQL 语义复刻 `is_platform = 0` 过滤）。
//  3. **脱敏必须有专门断言**：管理端响应体**不含**完整手机号，
//     只有 `138****5678`。
//  4. **状态映射**：库值 `pending` ↔ 契约值 `pending_review`；
//     查询参数两者都接受，未登记值 422。
//  5. **列级错误路径**：仓储故障 500（不返回零值）、参数校验 422。
//  6. **Sendable 判据**：approved + 上游信息非空 + 上游状态未阻断。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
)

// ─────────────────────────────────────────────────────────────
// 替身
// ─────────────────────────────────────────────────────────────

// memSignatureRepo 是 SignatureRepository 的内存替身。
//
// 它**复刻 SQL 的过滤语义**而不是简化：
//   - 会员端（UserID 非 nil）：user_id 相等 且 is_platform = 0；
//   - 管理端（UserID 为 nil）：全站，含平台预留行；
//   - GetOwned 不命中时返回 ErrSignatureNotFound（与适配器契约一致）。
//
// 若替身把过滤做得比 SQL 更宽松（比如会员端不过滤 is_platform），
// 上面第 2 条就测不出来。
type memSignatureRepo struct {
	sigs []Signature

	listErr  error
	countErr error
	getErr   error

	gotQuery SignatureQuery
}

func (m *memSignatureRepo) matches(sig Signature, q SignatureQuery) bool {
	if q.UserID != nil {
		if sig.UserID != *q.UserID || sig.IsPlatform {
			return false
		}
	}
	if q.Status != nil && sig.Status != *q.Status {
		return false
	}
	return true
}

func (m *memSignatureRepo) List(_ context.Context, q SignatureQuery) ([]Signature, error) {
	m.gotQuery = q
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := make([]Signature, 0)
	for _, sig := range m.sigs {
		if m.matches(sig, q) {
			out = append(out, sig)
		}
	}
	start := int(q.Offset)
	if start >= len(out) {
		return []Signature{}, nil
	}
	end := start + int(q.Limit)
	if end > len(out) {
		end = len(out)
	}
	return out[start:end], nil
}

func (m *memSignatureRepo) Count(_ context.Context, q SignatureQuery) (int64, error) {
	m.gotQuery = q
	if m.countErr != nil {
		return 0, m.countErr
	}
	var n int64
	for _, sig := range m.sigs {
		if m.matches(sig, q) {
			n++
		}
	}
	return n, nil
}

func (m *memSignatureRepo) GetOwned(_ context.Context, userID, signatureID uint64) (*Signature, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.sigs {
		sig := m.sigs[i]
		if sig.ID == signatureID && sig.UserID == userID && !sig.IsPlatform {
			c := sig
			return &c, nil
		}
	}
	return nil, ErrSignatureNotFound
}

// memUserBriefs 是 UserBriefReader 的替身。
type memUserBriefs struct {
	briefs map[uint64]UserBrief
	err    error
	calls  int
	gotIDs [][]uint64
}

func (m *memUserBriefs) GetBriefs(_ context.Context, ids []uint64) (map[uint64]UserBrief, error) {
	m.calls++
	m.gotIDs = append(m.gotIDs, append([]uint64(nil), ids...))
	if m.err != nil {
		return nil, m.err
	}
	out := make(map[uint64]UserBrief, len(ids))
	for _, id := range ids {
		if b, ok := m.briefs[id]; ok {
			out[id] = b
		}
	}
	return out, nil
}

// mustSignatureService 构造签名服务（仓储 nil 时用空替身）。
func mustSignatureService(t *testing.T, repo *memSignatureRepo) *SignatureService {
	t.Helper()
	if repo == nil {
		repo = &memSignatureRepo{}
	}
	svc, err := NewSignatureService(repo, nil)
	if err != nil {
		t.Fatalf("NewSignatureService: %v", err)
	}
	return svc
}

// sigFixture 是签名端点的测试夹具。
type sigFixture struct {
	repo    *memSignatureRepo
	briefs  *memUserBriefs
	handler *Handler
	claims  *authz.Claims
}

// newSigFixture 构造夹具（默认会员端登录为 smsTestUserID）。
func newSigFixture(t *testing.T, repo *memSignatureRepo, briefs *memUserBriefs) *sigFixture {
	t.Helper()
	if repo == nil {
		repo = &memSignatureRepo{}
	}
	svc, err := NewSignatureService(repo, briefs)
	if err != nil {
		t.Fatalf("NewSignatureService: %v", err)
	}
	accounts, err := NewAccountService(&memAccountRepo{
		account: &Account{ID: 1, UserID: smsTestUserID, Status: AccountStatusActive, BillingStatus: BillingStatusOK},
	}, &memBalanceReader{}, func() time.Time { return smsTestNow })
	if err != nil {
		t.Fatalf("NewAccountService: %v", err)
	}

	f := &sigFixture{repo: repo, briefs: briefs}
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient}

	h, err := NewHandler(Deps{
		Accounts:   accounts,
		Signatures: svc,
		AccessInfo: NewAccessInfoService(AccessInfoConfig{}),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	f.handler = h
	return f
}

func (f *sigFixture) do(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(rec, req)
	return rec
}

// decodePage 解出分页信封。
func decodePage(t *testing.T, rec *httptest.ResponseRecorder) (items []json.RawMessage, total int) {
	t.Helper()
	var env struct {
		Data struct {
			List  []json.RawMessage `json:"list"`
			Total int               `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析分页响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return env.Data.List, env.Data.Total
}

// sampleSignatures 构造两租户 + 一条平台预留签名的样本。
func sampleSignatures() []Signature {
	created := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	return []Signature{
		{ID: 101, UserID: smsTestUserID, Name: "某某科技", NormalizedName: "某某科技",
			Status: SignatureApproved, ProviderSignID: "PS-1", CreatedAt: &created},
		{ID: 102, UserID: smsTestUserID, Name: "草稿签名", NormalizedName: "草稿签名",
			Status: SignatureDraft, Remark: "营业执照已上传", CreatedAt: &created},
		{ID: 103, UserID: smsTestNowID, Name: "他人签名", NormalizedName: "他人签名",
			Status: SignaturePending, CreatedAt: &created},
		{ID: 104, UserID: 0, IsPlatform: true, Name: "平台签名", NormalizedName: "平台签名",
			Status: SignatureApproved, ProviderSignName: "平台签名", CreatedAt: &created},
	}
}

// ─────────────────────────────────────────────────────────────
// 会员端列表
// ─────────────────────────────────────────────────────────────

func TestClientListSignatures_RequiresClientToken(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	f.claims = nil
	if rec := f.do(t, "/client/sms/signatures"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}

	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	if rec := f.do(t, "/client/sms/signatures"); rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌应 403，实际 %d", rec.Code)
	}
}

func TestClientListSignatures_RejectsUserIDParam(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	rec := f.do(t, "/client/sms/signatures?user_id=509")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("出现 user_id 参数应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientListSignatures_IsolatesTenantAndHidesPlatform(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, nil)

	rec := f.do(t, "/client/sms/signatures")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	items, total := decodePage(t, rec)
	if total != 2 || len(items) != 2 {
		t.Fatalf("只应看到本租户 2 条（不含平台预留）：total=%d len=%d", total, len(items))
	}

	// 服务层必须把 UserID 强制为当前租户（双保险）。
	if f.repo.gotQuery.UserID == nil || *f.repo.gotQuery.UserID != smsTestUserID {
		t.Fatalf("查询必须强制限定当前租户，实际 %v", f.repo.gotQuery.UserID)
	}

	body := rec.Body.String()
	for _, forbidden := range []string{"他人签名", "平台签名"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("响应包含不应可见的签名 %q：%s", forbidden, body)
		}
	}
}

func TestClientListSignatures_StatusFilterAcceptsBothSpellings(t *testing.T) {
	repo := &memSignatureRepo{sigs: sampleSignatures()}
	f := newSigFixture(t, repo, nil)

	for _, raw := range []string{"pending_review", "pending"} {
		rec := f.do(t, "/client/sms/signatures?status="+raw)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%s 应 200，实际 %d（%s）", raw, rec.Code, rec.Body.String())
		}
		if repo.gotQuery.Status == nil || *repo.gotQuery.Status != SignaturePending {
			t.Fatalf("status=%s 应映射到领域 pending，实际 %v", raw, repo.gotQuery.Status)
		}
	}
}

func TestClientListSignatures_InvalidStatusIs422(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	rec := f.do(t, "/client/sms/signatures?status=banana")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 status 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientListSignatures_EmptyIsArray(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{}, nil)
	rec := f.do(t, "/client/sms/signatures")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表必须序列化为 []，实际 %s", rec.Body.String())
	}
}

func TestClientListSignatures_RepoFailureIs500(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{countErr: errors.New("db down")}, nil)
	if rec := f.do(t, "/client/sms/signatures"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}

	f = newSigFixture(t, &memSignatureRepo{listErr: errors.New("db down"), sigs: sampleSignatures()}, nil)
	if rec := f.do(t, "/client/sms/signatures"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("列表查询故障应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 会员端详情
// ─────────────────────────────────────────────────────────────

func TestClientGetSignature_Success(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, nil)
	rec := f.do(t, "/client/sms/signatures/101")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}

	var got signatureDTO
	decodeData(t, rec, &got)
	if got.ID != "101" || got.Name != "某某科技" {
		t.Fatalf("字段错误：%+v", got)
	}
	if got.Status != "approved" {
		t.Errorf("status = %q，期望 approved", got.Status)
	}
	if got.UpstreamSignatureID == nil || *got.UpstreamSignatureID != "PS-1" {
		t.Errorf("upstream_signature_id = %v", got.UpstreamSignatureID)
	}
	if got.CreatedAt == nil || *got.CreatedAt != "2026-11-01T08:00:00Z" {
		t.Errorf("created_at = %v", got.CreatedAt)
	}
}

// TestClientGetSignature_CrossTenantIs404 他人签名与不存在签名同 404。
func TestClientGetSignature_CrossTenantIs404(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, nil)

	cases := []struct {
		name string
		path string
	}{
		{"他人租户", "/client/sms/signatures/103"},
		{"不存在", "/client/sms/signatures/999"},
		{"平台预留", "/client/sms/signatures/104"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := f.do(t, tc.path)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("应 404，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			// 404 的 detail 不得泄露「存在但不是你的」。
			if strings.Contains(rec.Body.String(), "无权") || strings.Contains(rec.Body.String(), "forbidden") {
				t.Fatalf("404 不得暴露越权语义：%s", rec.Body.String())
			}
		})
	}
}

func TestClientGetSignature_BadIDIs422(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	for _, path := range []string{"/client/sms/signatures/0", "/client/sms/signatures/abc", "/client/sms/signatures/1.5"} {
		if rec := f.do(t, path); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 应 422，实际 %d（%s）", path, rec.Code, rec.Body.String())
		}
	}
}

func TestClientGetSignature_RepoFailureIs500(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{getErr: errors.New("db down")}, nil)
	if rec := f.do(t, "/client/sms/signatures/101"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 管理端列表
// ─────────────────────────────────────────────────────────────

func TestAdminListSignatures_RequiresAdminToken(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	// 默认是 client 令牌 → 403。
	if rec := f.do(t, "/admin/sms/signatures"); rec.Code != http.StatusForbidden {
		t.Fatalf("client 令牌访问管理端应 403，实际 %d", rec.Code)
	}

	f.claims = nil
	if rec := f.do(t, "/admin/sms/signatures"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d", rec.Code)
	}
}

func TestAdminListSignatures_IncludesAllTenantsAndMasksPhone(t *testing.T) {
	briefs := &memUserBriefs{briefs: map[uint64]UserBrief{
		smsTestUserID: {ID: smsTestUserID, Account: "buyer", DisplayName: "买家",
			PhoneMasked: "138****5678", CustomerType: "personal"},
		smsTestNowID: {ID: smsTestNowID, Account: "other", DisplayName: "另一位",
			PhoneMasked: "139****0000", CustomerType: "enterprise"},
	}}
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, briefs)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}

	rec := f.do(t, "/admin/sms/signatures")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	items, total := decodePage(t, rec)
	if total != 4 || len(items) != 4 {
		t.Fatalf("管理端应看到全部 4 条（含平台预留）：total=%d len=%d", total, len(items))
	}

	// 脱敏必须有专门断言：响应体不含任何完整手机号。
	body := rec.Body.String()
	for _, full := range []string{"13800005678", "13812345678", "13912340000"} {
		if strings.Contains(body, full) {
			t.Fatalf("响应体出现完整手机号 %q：%s", full, body)
		}
	}
	if !strings.Contains(body, "138****5678") {
		t.Fatalf("应出现脱敏手机号 138****5678：%s", body)
	}

	// 一次批量查询，禁止 N+1。
	if briefs.calls != 1 {
		t.Fatalf("会员摘要必须一次批量查询，实际 %d 次", briefs.calls)
	}
	// 平台预留行（userID=0）不得进入摘要查询。
	for _, ids := range briefs.gotIDs {
		for _, id := range ids {
			if id == 0 {
				t.Fatalf("摘要查询不得包含 userID=0：%v", ids)
			}
		}
	}
}

// TestAdminListSignatures_MasksDirtyPhoneColumn 库里脱敏列被写成完整号码时，
// DTO 层仍须脱敏（不信任上游已脱敏）。
func TestAdminListSignatures_MasksDirtyPhoneColumn(t *testing.T) {
	briefs := &memUserBriefs{briefs: map[uint64]UserBrief{
		smsTestUserID: {ID: smsTestUserID, Account: "buyer", PhoneMasked: "13800005678"},
	}}
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, briefs)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}

	rec := f.do(t, "/admin/sms/signatures")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "13800005678") {
		t.Fatalf("脏数据里的完整手机号未被脱敏：%s", body)
	}
	if !strings.Contains(body, "138****5678") {
		t.Fatalf("应输出脱敏值：%s", body)
	}
}

func TestAdminListSignatures_UserFilterAndStatus(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()}, &memUserBriefs{})
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}

	rec := f.do(t, "/admin/sms/signatures?user_id=509&status=pending_review")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.repo.gotQuery.UserID == nil || *f.repo.gotQuery.UserID != smsTestNowID {
		t.Fatalf("user_id 过滤未生效：%v", f.repo.gotQuery.UserID)
	}
	if f.repo.gotQuery.Status == nil || *f.repo.gotQuery.Status != SignaturePending {
		t.Fatalf("status 过滤未生效：%v", f.repo.gotQuery.Status)
	}
	_, total := decodePage(t, rec)
	if total != 1 {
		t.Fatalf("过滤后应只剩 1 条，实际 %d", total)
	}
}

func TestAdminListSignatures_BadUserIDIs422(t *testing.T) {
	f := newSigFixture(t, nil, nil)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	for _, raw := range []string{"0", "-1", "abc"} {
		if rec := f.do(t, "/admin/sms/signatures?user_id="+raw); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("user_id=%s 应 422，实际 %d（%s）", raw, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminListSignatures_BriefFailureIs500(t *testing.T) {
	f := newSigFixture(t, &memSignatureRepo{sigs: sampleSignatures()},
		&memUserBriefs{err: errors.New("identity down")})
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	if rec := f.do(t, "/admin/sms/signatures"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("会员摘要故障应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 模型
// ─────────────────────────────────────────────────────────────

func TestSignatureStatus_ContractValue(t *testing.T) {
	cases := map[SignatureStatus]string{
		SignatureDraft:    "draft",
		SignaturePending:  "pending_review",
		SignatureApproved: "approved",
		SignatureRejected: "rejected",
		SignatureOffline:  "offline",
	}
	for in, want := range cases {
		if got := in.ContractValue(); got != want {
			t.Errorf("ContractValue(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestParseSignatureStatus(t *testing.T) {
	for _, raw := range []string{"pending", "pending_review", " PENDING_REVIEW "} {
		st, err := ParseSignatureStatus(raw)
		if err != nil || st != SignaturePending {
			t.Errorf("ParseSignatureStatus(%q) = %v, %v", raw, st, err)
		}
	}
	if _, err := ParseSignatureStatus("banana"); !errors.Is(err, errInvalidSignatureStatus) {
		t.Errorf("非法值应返回 errInvalidSignatureStatus，实际 %v", err)
	}
}

func TestSignatureStatus_Valid(t *testing.T) {
	for _, st := range []SignatureStatus{SignatureDraft, SignaturePending, SignatureApproved, SignatureRejected, SignatureOffline} {
		if !st.Valid() {
			t.Errorf("%q 应为合法状态", st)
		}
	}
	if SignatureStatus("banana").Valid() {
		t.Error("未登记状态不应合法")
	}
}

func TestSignature_Sendable(t *testing.T) {
	cases := []struct {
		name string
		sig  Signature
		want bool
	}{
		{"approved+上游ID", Signature{Status: SignatureApproved, ProviderSignID: "PS-1"}, true},
		{"approved+上游名称", Signature{Status: SignatureApproved, ProviderSignName: "签名"}, true},
		{"approved 但无上游信息", Signature{Status: SignatureApproved}, false},
		{"draft", Signature{Status: SignatureDraft, ProviderSignID: "PS-1"}, false},
		{"上游审核中", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "pending"}, false},
		{"上游失败", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "failed"}, false},
		{"上游驳回", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "rejected"}, false},
		{"上游已删", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "deleted"}, false},
		{"上游通过", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "approved"}, true},
		{"上游无需审核", Signature{Status: SignatureApproved, ProviderSignID: "PS-1", ProviderStatus: "not_required"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sig.Sendable(); got != tc.want {
				t.Fatalf("Sendable = %v，期望 %v", got, tc.want)
			}
		})
	}
}

func TestSignatureSourceType(t *testing.T) {
	cases := []struct {
		sig  Signature
		want string
	}{
		{Signature{ChannelType: "enterprise", SignType: "app"}, "enterprise"},
		{Signature{SignType: "app"}, "app"},
		{Signature{SignType: "website"}, "website"},
		{Signature{SignType: "other"}, "brand"},
		{Signature{}, "brand"},
	}
	for _, tc := range cases {
		if got := signatureSourceType(&tc.sig); got != tc.want {
			t.Errorf("signatureSourceType(%+v) = %q，期望 %q", tc.sig, got, tc.want)
		}
	}
}


// GetForAdmin 是管理端跨租户详情读取的测试替身。
func (m *memSignatureRepo) GetForAdmin(_ context.Context, id uint64) (*SignatureWithUser, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.sigs {
		if m.sigs[i].ID == id {
			cp := m.sigs[i]
			return &SignatureWithUser{Signature: cp}, nil
		}
	}
	return nil, ErrSignatureNotFound
}
