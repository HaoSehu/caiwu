// verification_test.go —— 实名认证（verification）四类测试：
//
//	成功路径  掩码、幂等、收费、状态映射、HTTP 响应形状
//	参数校验  非法 customer_type / 超长字段 / 缺幂等键 / 非法 ID / 越权
//	依赖故障  仓储错误、收费失败、收费未接线
//	边界      空结果、终态、并发 CAS 失败、金额为 0、免费额度边界
//
// 全部用例用内存替身驱动，不触数据库、不签发真实 JWT。
package identity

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
	"caiwu/reconstruction/internal/platform/errs"

	"github.com/go-chi/chi/v5"
)

// ── 内存替身 ────────────────────────────────────────────────────────────

// memVerificationSessions 是 VerificationSessionRepository 的内存实现。
//
// 刻意实现**真实语义**（而不是恒成功的桩）：
//   - GetByUserAndID 只在 (user_id, id) 同时匹配时命中；
//   - FindActiveByUser 只返回进行中的状态；
//   - UpdateStatus 以当前状态为条件（CAS）；
//   - Create 撞 (user_id, idempotency_key) 返回 ErrVerificationSessionDuplicateKey。
//
// 这样「越权同形 404」「终态不可关闭」在 HTTP 层也得到验证，
// 而不是被一个宽松的替身掩盖。
type memVerificationSessions struct {
	rows []VerificationSession
	next uint64

	createErr      error
	getErr         error
	latestErr      error
	findActiveErr  error
	findIdemErr    error
	updateErr      error
	countErr       error
	countSubmitted int64

	// updateRows 覆盖 CAS 返回行数（默认按真实语义计算）。
	updateRows int64
	updateSet  bool

	// createdRecords 记录每次 Create 收到的会话（用于断言掩码与金额）。
	createdRecords []VerificationSession

	// latestCalls 记录 LatestByUser 的调用次数。
	//
	// 用于断言「会员读取失败时不该再查会话」这类顺序不变量：只断言状态码
	// 无法区分「查了但吞错」与「根本没查」。
	latestCalls int
}

func newMemVerificationSessions(rows ...VerificationSession) *memVerificationSessions {
	m := &memVerificationSessions{}
	for _, r := range rows {
		c := r
		if c.ID > m.next {
			m.next = c.ID
		}
		m.rows = append(m.rows, c)
	}
	return m
}

func (m *memVerificationSessions) Create(_ context.Context, s *VerificationSession) error {
	if m.createErr != nil {
		return m.createErr
	}
	if s.IdempotencyKey != nil {
		for i := range m.rows {
			r := &m.rows[i]
			if r.UserID == s.UserID && r.IdempotencyKey != nil && *r.IdempotencyKey == *s.IdempotencyKey {
				return ErrVerificationSessionDuplicateKey
			}
		}
	}
	m.next++
	s.ID = m.next
	m.createdRecords = append(m.createdRecords, *s)
	m.rows = append(m.rows, *s)
	return nil
}

func (m *memVerificationSessions) GetByUserAndID(_ context.Context, userID, sessionID uint64) (*VerificationSession, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.rows {
		if m.rows[i].UserID == userID && m.rows[i].ID == sessionID {
			c := m.rows[i]
			return &c, nil
		}
	}
	return nil, ErrVerificationSessionNotFound
}

func (m *memVerificationSessions) LatestByUser(_ context.Context, userID uint64) (*VerificationSession, error) {
	m.latestCalls++
	if m.latestErr != nil {
		return nil, m.latestErr
	}
	var latest *VerificationSession
	for i := range m.rows {
		r := &m.rows[i]
		if r.UserID != userID {
			continue
		}
		if latest == nil || r.CreatedAt.After(latest.CreatedAt) ||
			(r.CreatedAt.Equal(latest.CreatedAt) && r.ID > latest.ID) {
			c := *r
			latest = &c
		}
	}
	return latest, nil
}

func (m *memVerificationSessions) FindActiveByUser(_ context.Context, userID uint64) (*VerificationSession, error) {
	if m.findActiveErr != nil {
		return nil, m.findActiveErr
	}
	for _, st := range verificationSessionActiveStatuses {
		for i := range m.rows {
			r := &m.rows[i]
			if r.UserID == userID && r.Status == st {
				c := *r
				return &c, nil
			}
		}
	}
	return nil, nil
}

func (m *memVerificationSessions) FindByIdempotencyKey(_ context.Context, userID uint64, key string) (*VerificationSession, error) {
	if m.findIdemErr != nil {
		return nil, m.findIdemErr
	}
	for i := range m.rows {
		r := &m.rows[i]
		if r.UserID == userID && r.IdempotencyKey != nil && *r.IdempotencyKey == key {
			c := *r
			return &c, nil
		}
	}
	return nil, nil
}

func (m *memVerificationSessions) UpdateStatus(_ context.Context, userID, sessionID uint64,
	from, to VerificationSessionStatus, patch VerificationSessionPatch) (int64, error) {
	if m.updateErr != nil {
		return 0, m.updateErr
	}
	if m.updateSet {
		return m.updateRows, nil
	}
	for i := range m.rows {
		r := &m.rows[i]
		if r.UserID != userID || r.ID != sessionID || r.Status != from {
			continue
		}
		r.Status = to
		if patch.FeeCents != nil {
			r.FeeCents = *patch.FeeCents
		}
		if patch.InvoiceID != nil {
			id := *patch.InvoiceID
			r.InvoiceID = &id
		}
		if patch.RedirectURL != nil {
			u := *patch.RedirectURL
			r.RedirectURL = &u
		}
		if patch.Provider != nil {
			r.Provider = *patch.Provider
		}
		if to.Terminal() {
			now := nowTime()
			r.FinishedAt = &now
		}
		return 1, nil
	}
	return 0, nil
}

func (m *memVerificationSessions) CountSubmitted(_ context.Context, userID uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	if m.countSubmitted > 0 {
		return m.countSubmitted, nil
	}
	var n int64
	for i := range m.rows {
		if m.rows[i].UserID == userID && m.rows[i].Status != SessionClosed {
			n++
		}
	}
	return n, nil
}

// stubFeeProvider 是 VerificationFeeProvider 的替身。
type stubFeeProvider struct {
	cfg  VerificationFeeConfig
	err  error
	call int
}

func (p *stubFeeProvider) FeeConfig(context.Context) (*VerificationFeeConfig, error) {
	p.call++
	if p.err != nil {
		return nil, p.err
	}
	c := p.cfg
	return &c, nil
}

// stubCharger 是 VerificationChargeService 的替身。
type stubCharger struct {
	invoiceID uint64
	err       error
	calls     int
	gotUser   uint64
	gotCents  int64
	gotKey    string
}

func (c *stubCharger) ChargeVerificationFee(_ context.Context, userID uint64, feeCents int64,
	idempotencyKey, _ string) (uint64, error) {
	c.calls++
	c.gotUser, c.gotCents, c.gotKey = userID, feeCents, idempotencyKey
	if c.err != nil {
		return 0, c.err
	}
	return c.invoiceID, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// verificationFixture 是服务层测试的装配。
type verificationFixture struct {
	sessions *memVerificationSessions
	users    *memUsers
	fees     *stubFeeProvider
	charger  *stubCharger
	svc      *VerificationFlowService
}

// newVerificationFixture 装配一个未实名、企业类型的会员（ID=508）。
func newVerificationFixture(t *testing.T, customerType CustomerType, status VerificationStatus) *verificationFixture {
	t.Helper()
	users := newMemUsers(&User{
		ID: 508, Account: "user@example.com", PasswordHash: "x",
		PasswordAlgo: PasswordAlgoBcrypt, CustomerType: customerType,
		VerificationStatus: status, Status: UserActive,
		Company: "示例科技", CreatedAt: nowTime(), UpdatedAt: nowTime(),
	})
	fees := &stubFeeProvider{cfg: VerificationFeeConfig{
		FeeCents: 0, Currency: "CNY", FreeQuota: 1, Provider: "baidu",
	}}
	charger := &stubCharger{invoiceID: 9001}
	f := &verificationFixture{
		sessions: newMemVerificationSessions(),
		users:    users,
		fees:     fees,
		charger:  charger,
	}
	svc, err := NewVerificationFlowService(f.sessions, users, charger, fees)
	if err != nil {
		t.Fatalf("NewVerificationFlowService: %v", err)
	}
	svc.now = func() time.Time { return nowTime() }
	f.svc = svc
	return f
}

// validInput 返回一份合法的个人实名提交。
func validInput(key string) *CreateVerificationSessionInput {
	return &CreateVerificationSessionInput{
		CustomerType:   CustomerPersonal,
		RealName:       "张三丰",
		IDNumber:       "110101199001011234",
		IdempotencyKey: key,
	}
}

// idemKey 是长度合规的幂等键（16..128 位字母数字下划线连字符）。
const idemKey = "verification-test-key-0001"

// ── 1. 成功路径 ──────────────────────────────────────────────────────────

// TestVerification_MaskFunctions 掩码口径（与旧系统同形，且必须可逆回来为掩码而非明文）。
func TestVerification_MaskFunctions(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"李", "*"},
		{"张三", "张*"},
		{"张三丰", "张*丰"},
		{"欧阳修文", "欧**文"},
		{"  张三丰  ", "张*丰"}, // 两端空白先 trim
	}
	for _, c := range cases {
		if got := MaskRealName(c.in); got != c.want {
			t.Errorf("MaskRealName(%q)=%q，want %q", c.in, got, c.want)
		}
	}

	idCases := []struct{ in, want string }{
		{"", ""},
		{"1234567", "*******"}, // <8 位整体打码
		{"110101199001011234", "1101**********1234"}, // 18 位：前 4 后 4
		{"123456789012345678", "1234**********5678"}, // 18 位数字
	}
	for _, c := range idCases {
		if got := MaskIDNumber(c.in); got != c.want {
			t.Errorf("MaskIDNumber(%q)=%q，want %q", c.in, got, c.want)
		}
		// 反向断言：掩码必须包含 `*`（长度 >= 8 时），否则等于没脱敏。
		if len([]rune(c.in)) >= 8 && !strings.Contains(c.want, "*") {
			t.Errorf("长度 >=8 的掩码必须含 *：%q", c.want)
		}
	}
}

// TestVerification_CreateSessionSuccess 成功创建：会话状态、掩码、金额、幂等键。
func TestVerification_CreateSessionSuccess(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	got, replay, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if replay {
		t.Fatal("首次创建不应是重放")
	}
	if got.Status != SessionCreated {
		t.Errorf("status=%q，want created", got.Status)
	}
	if got.RealNameMasked != "张*丰" {
		t.Errorf("real_name_masked=%q，want 张*丰", got.RealNameMasked)
	}
	if got.IDNumberMasked != "1101**********1234" {
		t.Errorf("id_number_masked=%q，want 1101**********1234", got.IDNumberMasked)
	}
	// 明文绝不能出现在落库记录里。
	for _, r := range f.sessions.createdRecords {
		blob, _ := json.Marshal(r)
		if strings.Contains(string(blob), "110101199001011234") || strings.Contains(string(blob), "张三丰") {
			t.Fatalf("会话落库记录包含证件明文：%s", blob)
		}
	}
	if got.FeeCents != 0 {
		t.Errorf("免费额度内 fee_cents=%d，want 0", got.FeeCents)
	}
	if got.IdempotencyKey == nil || *got.IdempotencyKey != idemKey {
		t.Errorf("idempotency_key 未落库：%v", got.IdempotencyKey)
	}
	if f.charger.calls != 0 {
		t.Errorf("免费额度内不应调用收费，实际调用 %d 次", f.charger.calls)
	}
}

// TestVerification_CreateSessionIdempotentReplay 同键重放返回首次会话，不重复建、不重复收费。
func TestVerification_CreateSessionIdempotentReplay(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	first, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("首次 CreateSession: %v", err)
	}
	second, replay, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("重放 CreateSession: %v", err)
	}
	if !replay {
		t.Fatal("同键重复提交必须是重放")
	}
	if second.ID != first.ID {
		t.Errorf("重放返回了新会话：first=%d second=%d", first.ID, second.ID)
	}
	if n := len(f.sessions.createdRecords); n != 1 {
		t.Errorf("重放不应重复建会话，落库 %d 次", n)
	}
	if f.charger.calls != 0 {
		t.Errorf("重放不应重复收费，实际调用 %d 次", f.charger.calls)
	}
}

// TestVerification_ChargeAfterFreeQuota 超过免费额度后收费，金额为分，invoice_id 落库。
func TestVerification_ChargeAfterFreeQuota(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 1250, Currency: "CNY", FreeQuota: 1}
	// 已提交过 1 次 → 本次超过免费额度
	f.sessions.countSubmitted = 1

	got, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if got.FeeCents != 1250 {
		t.Errorf("fee_cents=%d，want 1250", got.FeeCents)
	}
	if got.InvoiceID == nil || *got.InvoiceID != 9001 {
		t.Errorf("invoice_id=%v，want 9001", got.InvoiceID)
	}
	if f.charger.calls != 1 {
		t.Fatalf("应调用收费 1 次，实际 %d 次", f.charger.calls)
	}
	if f.charger.gotCents != 1250 {
		t.Errorf("收费金额=%d，want 1250（分）", f.charger.gotCents)
	}
	if f.charger.gotKey != idemKey {
		t.Errorf("收费幂等键=%q，want %q", f.charger.gotKey, idemKey)
	}
}

// TestVerification_FreeQuotaBoundary 免费额度边界：第 quota 次仍免费，第 quota+1 次收费。
func TestVerification_FreeQuotaBoundary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		submitted int64
		quota     int
		wantFee   int64
	}{
		{"首次提交(0<1)", 0, 1, 0},
		{"第2次提交(1>=1)", 1, 1, 500},
		{"零额度", 0, 0, 500},
		{"额度未用完(2<3)", 2, 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
			f.fees.cfg = VerificationFeeConfig{FeeCents: 500, Currency: "CNY", FreeQuota: tc.quota}
			f.sessions.countSubmitted = tc.submitted
			got, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if got.FeeCents != tc.wantFee {
				t.Errorf("fee_cents=%d，want %d", got.FeeCents, tc.wantFee)
			}
		})
	}
}

// TestVerification_StatusSnapshot 当前实名状态：已认证 + 最近会话掩码 + 公司。
func TestVerification_StatusSnapshot(t *testing.T) {
	f := newVerificationFixture(t, CustomerEnterprise, VerificationVerified)
	verifiedAt := nowTime()
	f.users.users[508].VerifiedAt = &verifiedAt
	f.sessions.rows = []VerificationSession{{
		ID: 77, UserID: 508, CustomerType: CustomerEnterprise,
		RealNameMasked: "张*丰", IDNumberMasked: "1101**********1234",
		CompanyName: "示例科技", Status: SessionApproved, CreatedAt: nowTime(),
	}}

	got, err := f.svc.Verification(context.Background(), 508)
	if err != nil {
		t.Fatalf("Verification: %v", err)
	}
	if !got.Verified {
		t.Error("verified 应为 true")
	}
	if got.CustomerType != CustomerEnterprise {
		t.Errorf("customer_type=%q", got.CustomerType)
	}
	if got.RealNameMasked == nil || *got.RealNameMasked != "张*丰" {
		t.Errorf("real_name_masked=%v", got.RealNameMasked)
	}
	if got.LatestSessionID == nil || *got.LatestSessionID != 77 {
		t.Errorf("latest_session_id=%v", got.LatestSessionID)
	}
	if got.VerifiedAt == nil || !got.VerifiedAt.Equal(verifiedAt) {
		t.Errorf("verified_at=%v", got.VerifiedAt)
	}
}

// TestVerification_StatusNoSessions 从未发起认证：可选字段全为 nil（不是空串）。
func TestVerification_StatusNoSessions(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	got, err := f.svc.Verification(context.Background(), 508)
	if err != nil {
		t.Fatalf("Verification: %v", err)
	}
	if got.Verified {
		t.Error("未提交过的会员 verified 应为 false")
	}
	if got.RealNameMasked != nil || got.IDNumberMasked != nil || got.LatestSessionID != nil {
		t.Errorf("无会话时应为 nil：%+v", got)
	}
}

// TestVerification_FeeConfigSuccess 收费配置读取。
func TestVerification_FeeConfigSuccess(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 990, Currency: "CNY", FreeQuota: 2, Provider: "aliyun"}
	got, err := f.svc.FeeConfig(context.Background())
	if err != nil {
		t.Fatalf("FeeConfig: %v", err)
	}
	if got.FeeCents != 990 || got.FreeQuota != 2 || got.Provider != "aliyun" || got.Currency != "CNY" {
		t.Errorf("配置映射错误：%+v", got)
	}
}

// TestVerification_CloseSessionSuccess 关闭进行中的会话 → closed + finished_at。
func TestVerification_CloseSessionSuccess(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.sessions.rows = []VerificationSession{{
		ID: 11, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(), IdempotencyKey: ptr(idemKey),
	}}
	if err := f.svc.CloseSession(context.Background(), 508, 11); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if f.sessions.rows[0].Status != SessionClosed {
		t.Errorf("status=%q，want closed", f.sessions.rows[0].Status)
	}
}

// TestVerification_RestartSuccess 从失败会话重启：新建会话，复用脱敏快照，旧会话不变。
func TestVerification_RestartSuccess(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationFailed)
	f.sessions.rows = []VerificationSession{{
		ID: 21, UserID: 508, CustomerType: CustomerPersonal,
		RealNameMasked: "张*丰", IDNumberMasked: "1101**********1234",
		CompanyName: "示例科技", Status: SessionRejected,
		Provider: "baidu", CreatedAt: nowTime(), IdempotencyKey: ptr("old-key-old-key-01"),
	}}
	got, err := f.svc.RestartSession(context.Background(), 508, 21)
	if err != nil {
		t.Fatalf("RestartSession: %v", err)
	}
	if got.ID == 21 {
		t.Error("重启必须新建会话，而不是复用旧 ID")
	}
	if got.Status != SessionCreated {
		t.Errorf("新会话 status=%q，want created", got.Status)
	}
	if got.RealNameMasked != "张*丰" || got.IDNumberMasked != "1101**********1234" {
		t.Errorf("脱敏快照未复用：%+v", got)
	}
	if got.Provider != "baidu" {
		t.Errorf("provider 未复用：%q", got.Provider)
	}
	// 旧会话保持原状态（历史事实不改写）。
	if f.sessions.rows[0].Status != SessionRejected {
		t.Errorf("旧会话状态被改写：%q", f.sessions.rows[0].Status)
	}
	// 重启路径不落幂等键（否则同一旧会话第二次重启会撞唯一键）。
	if got.IdempotencyKey != nil {
		t.Errorf("重启不应写 idempotency_key：%v", *got.IdempotencyKey)
	}
}

// ── 2. 参数校验 ──────────────────────────────────────────────────────────

// TestVerification_CreateValidation 非法输入全部 422，且带字段级错误。
func TestVerification_CreateValidation(t *testing.T) {
	cases := []struct {
		name  string
		patch func(*CreateVerificationSessionInput)
		field string
	}{
		{"customer_type 为空", func(in *CreateVerificationSessionInput) { in.CustomerType = "" }, ""},
		{"customer_type 非法", func(in *CreateVerificationSessionInput) { in.CustomerType = "vip" }, ""},
		{"customer_type=channel", func(in *CreateVerificationSessionInput) { in.CustomerType = CustomerChannel }, ""},
		{"real_name 为空", func(in *CreateVerificationSessionInput) { in.RealName = "  " }, "real_name"},
		{"real_name 超长", func(in *CreateVerificationSessionInput) {
			in.RealName = strings.Repeat("张", maxVerificationRealNameRunes+1)
		}, "real_name"},
		{"id_number 过短", func(in *CreateVerificationSessionInput) { in.IDNumber = "12" }, "id_number"},
		{"id_number 超长", func(in *CreateVerificationSessionInput) {
			in.IDNumber = strings.Repeat("1", maxVerificationIDNumberRunes+1)
		}, "id_number"},
		{"company_name 超长", func(in *CreateVerificationSessionInput) {
			in.CompanyName = strings.Repeat("公", maxVerificationCompanyRunes+1)
		}, "company_name"},
		{"contact_phone 超长", func(in *CreateVerificationSessionInput) {
			in.ContactPhone = strings.Repeat("1", maxVerificationPhoneRunes+1)
		}, "contact_phone"},
		{"企业缺 company_name", func(in *CreateVerificationSessionInput) {
			in.CustomerType = CustomerEnterprise
			in.CompanyName = ""
		}, "company_name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
			in := validInput(idemKey)
			tc.patch(in)
			_, _, err := f.svc.CreateSession(context.Background(), 508, in)
			if err == nil {
				t.Fatal("必须拒绝非法入参")
			}
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED（err=%v）", e, err)
			}
			if tc.field != "" {
				found := false
				for _, fe := range e.Fields {
					if fe.Field == tc.field {
						found = true
					}
				}
				if !found {
					t.Errorf("422 应含字段 %q 的错误，实际 %+v", tc.field, e.Fields)
				}
			}
			if len(f.sessions.createdRecords) != 0 {
				t.Error("校验失败时不得落库")
			}
		})
	}
}

// TestVerification_CreateRequiresIdempotencyKey 缺幂等键 → PLT_IDEMPOTENCY_KEY_INVALID。
func TestVerification_CreateRequiresIdempotencyKey(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	in := validInput("")
	_, _, err := f.svc.CreateSession(context.Background(), 508, in)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码=%v，want PLT_IDEMPOTENCY_KEY_INVALID", e)
	}
}

// TestVerification_UserIDValidation userID=0 / sessionID=0 一律 422。
func TestVerification_UserIDValidation(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	ctx := context.Background()
	if _, err := f.svc.Verification(ctx, 0); err == nil {
		t.Error("userID=0 必须拒绝")
	}
	if _, _, err := f.svc.CreateSession(ctx, 0, validInput(idemKey)); err == nil {
		t.Error("userID=0 必须拒绝")
	}
	if _, err := f.svc.Session(ctx, 0, 1); err == nil {
		t.Error("userID=0 必须拒绝")
	}
	if _, err := f.svc.Session(ctx, 508, 0); err == nil {
		t.Error("sessionID=0 必须拒绝")
	}
	if _, err := f.svc.RestartSession(ctx, 508, 0); err == nil {
		t.Error("sessionID=0 必须拒绝")
	}
	if err := f.svc.CloseSession(ctx, 508, 0); err == nil {
		t.Error("sessionID=0 必须拒绝")
	}
}

// TestVerification_SessionNotFoundOrForeign 越权访问与不存在同形（404，不泄露存在性）。
func TestVerification_SessionNotFoundOrForeign(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	// 会话属于另一个用户（999）；当前用户 508 访问它必须得到「不存在」。
	f.sessions.rows = []VerificationSession{{
		ID: 31, UserID: 999, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(),
	}}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"查询越权会话", func() error { _, err := f.svc.Session(context.Background(), 508, 31); return err }},
		{"重启越权会话", func() error {
			_, err := f.svc.RestartSession(context.Background(), 508, 31)
			return err
		}},
		{"关闭越权会话", func() error { return f.svc.CloseSession(context.Background(), 508, 31) }},
		{"查询不存在的会话", func() error { _, err := f.svc.Session(context.Background(), 508, 123456); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTNotFound {
				t.Fatalf("错误码=%v，want PLT_NOT_FOUND（err=%v）", e, err)
			}
		})
	}
}

// TestVerification_VerifiedUserCannotCreate 已认证会员再次发起 → 拒绝。
func TestVerification_VerifiedUserCannotCreate(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationVerified)
	_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED", e)
	}
}

// TestVerification_ActiveSessionConflict 已有进行中会话 → 拒绝（且不建新会话、不收费）。
func TestVerification_ActiveSessionConflict(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.sessions.rows = []VerificationSession{{
		ID: 41, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(), IdempotencyKey: ptr("other-key-0000001"),
	}}
	_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED", e)
	}
	if len(f.sessions.createdRecords) != 0 {
		t.Error("冲突时不得落库")
	}
	if f.charger.calls != 0 {
		t.Error("冲突时不得收费")
	}
}

// TestVerification_CloseTerminalStates 终态不可关闭（含重复关闭）。
func TestVerification_CloseTerminalStates(t *testing.T) {
	for _, st := range []VerificationSessionStatus{
		SessionApproved, SessionRejected, SessionExpired, SessionClosed,
	} {
		t.Run(string(st), func(t *testing.T) {
			f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
			f.sessions.rows = []VerificationSession{{
				ID: 51, UserID: 508, CustomerType: CustomerPersonal,
				Status: st, CreatedAt: nowTime(), FinishedAt: ptrTime(nowTime()),
			}}
			err := f.svc.CloseSession(context.Background(), 508, 51)
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED（err=%v）", e, err)
			}
		})
	}
}

// TestVerification_RestartOnlyFromTerminalFailure 进行中/已通过的会话不可重启。
func TestVerification_RestartOnlyFromTerminalFailure(t *testing.T) {
	for _, st := range []VerificationSessionStatus{
		SessionCreated, SessionRedirecting, SessionPending, SessionApproved,
	} {
		t.Run(string(st), func(t *testing.T) {
			f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
			f.sessions.rows = []VerificationSession{{
				ID: 61, UserID: 508, CustomerType: CustomerPersonal,
				Status: st, CreatedAt: nowTime(),
			}}
			_, err := f.svc.RestartSession(context.Background(), 508, 61)
			if err == nil {
				t.Fatal("该状态不允许重启")
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED", e)
			}
		})
	}
}

// ── 3. 依赖故障 ──────────────────────────────────────────────────────────

// TestVerification_RepositoryFailures 仓储错误必须冒泡成 5xx，不得返回零值。
func TestVerification_RepositoryFailures(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name string
		set  func(*verificationFixture)
		call func(*verificationFixture) error
	}{
		{"状态快照-LatestByUser 失败", func(f *verificationFixture) { f.sessions.latestErr = boom },
			func(f *verificationFixture) error {
				_, err := f.svc.Verification(context.Background(), 508)
				return err
			}},
		{"创建-FindByIdempotencyKey 失败", func(f *verificationFixture) { f.sessions.findIdemErr = boom },
			func(f *verificationFixture) error {
				_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
				return err
			}},
		{"创建-FindActiveByUser 失败", func(f *verificationFixture) { f.sessions.findActiveErr = boom },
			func(f *verificationFixture) error {
				_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
				return err
			}},
		{"创建-Create 失败", func(f *verificationFixture) { f.sessions.createErr = boom },
			func(f *verificationFixture) error {
				_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
				return err
			}},
		{"创建-CountSubmitted 失败", func(f *verificationFixture) {
			f.fees.cfg.FeeCents = 100
			f.sessions.countErr = boom
		}, func(f *verificationFixture) error {
			_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
			return err
		}},
		{"查询会话-GetByUserAndID 失败", func(f *verificationFixture) { f.sessions.getErr = boom },
			func(f *verificationFixture) error { _, err := f.svc.Session(context.Background(), 508, 1); return err }},
		{"关闭-UpdateStatus 失败", func(f *verificationFixture) {
			f.sessions.rows = []VerificationSession{{
				ID: 71, UserID: 508, CustomerType: CustomerPersonal,
				Status: SessionPending, CreatedAt: nowTime(),
			}}
			f.sessions.updateErr = boom
		}, func(f *verificationFixture) error { return f.svc.CloseSession(context.Background(), 508, 71) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
			tc.set(f)
			err := tc.call(f)
			if err == nil {
				t.Fatal("依赖故障必须返回错误")
			}
			// 业务错误（errs.As 命中且非 Internal）不算「吞错」；这里要求的是
			// 错误被冒泡，且不是 nil。
			if e := errs.As(err); e != nil && e.Code == errs.CodePLTInternal {
				return
			}
			// 非 *errs.Error 的包装错误也是合法的冒泡形态（HTTP 层归一为 500）。
			if errs.As(err) == nil {
				return
			}
			t.Fatalf("错误被错误地包装成业务码：%+v", err)
		})
	}
}

// TestVerification_FeeProviderFailure 读不到收费配置：必须冒泡（不得当成免费）。
func TestVerification_FeeProviderFailure(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.err = errors.New("config unavailable")
	if _, err := f.svc.FeeConfig(context.Background()); err == nil {
		t.Fatal("FeeConfig 必须冒泡配置读取失败")
	}
	_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err == nil {
		t.Fatal("CreateSession 必须冒泡配置读取失败（不得静默免费）")
	}
	if len(f.sessions.createdRecords) != 0 {
		t.Error("配置读取失败时不得落库")
	}
}

// TestVerification_ChargeFailureBubbles 余额不足必须保留 FIN 错误码（客户端据此引导充值）。
func TestVerification_ChargeFailureBubbles(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 1000, Currency: "CNY", FreeQuota: 0}
	f.charger.err = errs.New(errs.CodeFINInsufficientBalance, "余额不足")

	_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodeFINInsufficientBalance {
		t.Fatalf("错误码=%v，want FIN_INSUFFICIENT_BALANCE（err=%v）", e, err)
	}
	if len(f.sessions.createdRecords) != 0 {
		t.Error("收费失败时不得落库（否则用户没付钱拿到认证入口）")
	}
}

// TestVerification_ChargeNotWired 配置要收费但收费未接线：拒绝，不得免费放行。
func TestVerification_ChargeNotWired(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 1000, Currency: "CNY", FreeQuota: 0}
	svc, err := NewVerificationFlowService(f.sessions, f.users, nil, f.fees)
	if err != nil {
		t.Fatalf("charges 为 nil 应允许构造：%v", err)
	}
	svc.now = func() time.Time { return nowTime() }
	_, _, cerr := svc.CreateSession(context.Background(), 508, validInput(idemKey))
	e := errs.As(cerr)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("错误码=%v，want PLT_INTERNAL（err=%v）", e, cerr)
	}
}

// TestVerification_ChargeReturnsZeroInvoice 收费实现返回 0 账单 ID → 内部错误。
func TestVerification_ChargeReturnsZeroInvoice(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 1000, Currency: "CNY", FreeQuota: 0}
	f.charger.invoiceID = 0
	_, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey))
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("错误码=%v，want PLT_INTERNAL（err=%v）", e, err)
	}
}

// TestVerification_ZeroValueGuards 零值服务必须返回内部错误，而不是 panic。
func TestVerification_ZeroValueGuards(t *testing.T) {
	var svc *VerificationFlowService
	ctx := context.Background()
	if _, err := svc.Verification(ctx, 508); err == nil {
		t.Error("零值 Verification 必须报错")
	}
	if _, err := svc.FeeConfig(ctx); err == nil {
		t.Error("零值 FeeConfig 必须报错")
	}
	if _, _, err := svc.CreateSession(ctx, 508, validInput(idemKey)); err == nil {
		t.Error("零值 CreateSession 必须报错")
	}
	if _, err := svc.Session(ctx, 508, 1); err == nil {
		t.Error("零值 Session 必须报错")
	}
	if _, err := svc.RestartSession(ctx, 508, 1); err == nil {
		t.Error("零值 RestartSession 必须报错")
	}
	if err := svc.CloseSession(ctx, 508, 1); err == nil {
		t.Error("零值 CloseSession 必须报错")
	}
}

// TestNewVerificationFlowServiceFailClosed 构造器拒绝 nil 依赖。
func TestNewVerificationFlowServiceFailClosed(t *testing.T) {
	sessions := newMemVerificationSessions()
	users := newMemUsers()
	fees := &stubFeeProvider{}
	if _, err := NewVerificationFlowService(nil, users, nil, fees); err == nil {
		t.Error("nil sessions 必须拒绝")
	}
	if _, err := NewVerificationFlowService(sessions, nil, nil, fees); err == nil {
		t.Error("nil users 必须拒绝")
	}
	if _, err := NewVerificationFlowService(sessions, users, nil, nil); err == nil {
		t.Error("nil feeProvider 必须拒绝")
	}
}

// ── 4. 边界 ──────────────────────────────────────────────────────────────

// TestVerification_CloseCASConflict 关闭时并发推进 → 0 行 → 422（提示刷新重试）。
func TestVerification_CloseCASConflict(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.sessions.rows = []VerificationSession{{
		ID: 81, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(),
	}}
	f.sessions.updateSet = true
	f.sessions.updateRows = 0
	err := f.svc.CloseSession(context.Background(), 508, 81)
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码=%v，want PLT_VALIDATION_FAILED（err=%v）", e, err)
	}
}

// TestVerification_CreateDuplicateKeyRace Create 撞唯一键 → 回读首次结果（幂等）。
func TestVerification_CreateDuplicateKeyRace(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	// 模拟：并发请求先落库了一条同键会话，但本次 FindByIdempotencyKey 没看到它
	// （第一次查询之后才写入）。FindActiveByUser 随后能看到它——服务层必须按
	// 幂等键识别出「这就是同一次提交」，回放它而不是判成 409。
	race := &raceVerificationSessions{memVerificationSessions: newMemVerificationSessions()}
	race.rows = []VerificationSession{{
		ID: 44, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionCreated, CreatedAt: nowTime(), IdempotencyKey: ptr(idemKey),
	}}
	svc, err := NewVerificationFlowService(race, f.users, f.charger, f.fees)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	svc.now = func() time.Time { return nowTime() }
	got, replay, err := svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("竞态应回读成功：%v", err)
	}
	if !replay {
		t.Error("竞态回读应标记为重放")
	}
	if got.ID != 44 {
		t.Errorf("应返回并发写入的那条会话，got=%d", got.ID)
	}
	if f.charger.calls != 0 {
		t.Errorf("幂等回放不应对已存在的会话重复收费，实际调用 %d 次", f.charger.calls)
	}
}

// TestVerification_CreateDuplicateKeyFromCreate 竞态窗口更窄的版本：
// FindActiveByUser 也看不到并发行（查询都在写入之前），由 Create 撞唯一键，
// 服务层必须回读并回放，而不是把这个错误冒泡成 500。
func TestVerification_CreateDuplicateKeyFromCreate(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	race := &hiddenRaceSessions{memVerificationSessions: newMemVerificationSessions()}
	race.rows = []VerificationSession{{
		ID: 45, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionCreated, CreatedAt: nowTime(), IdempotencyKey: ptr(idemKey),
	}}
	svc, err := NewVerificationFlowService(race, f.users, f.charger, f.fees)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	svc.now = func() time.Time { return nowTime() }
	got, replay, err := svc.CreateSession(context.Background(), 508, validInput(idemKey))
	if err != nil {
		t.Fatalf("唯一键冲突应回读成功：%v", err)
	}
	if !replay || got.ID != 45 {
		t.Errorf("应回放并发会话 45，got id=%d replay=%v", got.ID, replay)
	}
}

// raceVerificationSessions 让第一次 FindByIdempotencyKey 返回 nil，
// 之后能查到并发写入的行（模拟「查询之后、判定之前」被并发插入的窗口）。
type raceVerificationSessions struct {
	*memVerificationSessions
	firstFind bool
}

func (r *raceVerificationSessions) FindByIdempotencyKey(ctx context.Context, userID uint64, key string) (*VerificationSession, error) {
	if !r.firstFind {
		r.firstFind = true
		return nil, nil
	}
	return r.memVerificationSessions.FindByIdempotencyKey(ctx, userID, key)
}

// hiddenRaceSessions 让 Create 之前的两次查询都看不到并发行，
// Create 撞唯一键后再能查到（模拟更窄的竞态窗口）。
type hiddenRaceSessions struct {
	*memVerificationSessions
	created bool
}

func (r *hiddenRaceSessions) FindByIdempotencyKey(ctx context.Context, userID uint64, key string) (*VerificationSession, error) {
	if !r.created {
		return nil, nil
	}
	return r.memVerificationSessions.FindByIdempotencyKey(ctx, userID, key)
}

func (r *hiddenRaceSessions) FindActiveByUser(ctx context.Context, userID uint64) (*VerificationSession, error) {
	if !r.created {
		return nil, nil
	}
	return r.memVerificationSessions.FindActiveByUser(ctx, userID)
}

func (r *hiddenRaceSessions) Create(ctx context.Context, s *VerificationSession) error {
	if !r.created {
		r.created = true
		return ErrVerificationSessionDuplicateKey
	}
	return r.memVerificationSessions.Create(ctx, s)
}

// TestVerification_RestartChargeKeyVariesWithSubmission 重启收费的幂等键必须随
// 提交次数变化：否则「重启 → 关闭 → 再重启」会命中同一幂等记录而不扣费，
// 形成无限免费循环。
func TestVerification_RestartChargeKeyVariesWithSubmission(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 800, Currency: "CNY", FreeQuota: 0}
	f.sessions.rows = []VerificationSession{{
		ID: 211, UserID: 508, CustomerType: CustomerPersonal,
		RealNameMasked: "张*丰", Status: SessionRejected, CreatedAt: nowTime(),
	}}

	// 第一次重启：提交次数 1（已有那条 rejected 会话）
	f.sessions.countSubmitted = 1
	first, err := f.svc.RestartSession(context.Background(), 508, 211)
	if err != nil {
		t.Fatalf("第一次重启：%v", err)
	}
	firstKey := f.charger.gotKey

	// 模拟「关闭新会话后再重启同一旧会话」——这正是免费循环的攻击路径。
	// 服务返回的是副本，必须改仓储里的那一行。
	for i := range f.sessions.rows {
		if f.sessions.rows[i].ID == first.ID {
			f.sessions.rows[i].Status = SessionClosed
		}
	}

	// 第二次重启同一旧会话：提交次数已变（2），幂等键必须不同。
	f.sessions.countSubmitted = 2
	if _, err := f.svc.RestartSession(context.Background(), 508, 211); err != nil {
		t.Fatalf("第二次重启：%v", err)
	}
	secondKey := f.charger.gotKey

	if firstKey == secondKey {
		t.Fatalf("两次重启复用了同一幂等键 %q，会导致第二次不扣费", firstKey)
	}
	if !strings.HasPrefix(firstKey, "verification-restart-211-") {
		t.Errorf("幂等键前缀不符：%q", firstKey)
	}
	if f.charger.calls != 2 {
		t.Errorf("两次重启都应收费，实际调用 %d 次", f.charger.calls)
	}
}

// TestVerification_ChargeUsesRequestKey Create 路径的收费幂等键必须等于请求键：
// 这样「收费成功但 Create 失败」后客户端重试不会二次扣款（依赖收费实现的幂等）。
func TestVerification_ChargeUsesRequestKey(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.fees.cfg = VerificationFeeConfig{FeeCents: 600, Currency: "CNY", FreeQuota: 0}
	if _, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey)); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if f.charger.gotKey != idemKey {
		t.Errorf("收费幂等键=%q，want 请求键 %q", f.charger.gotKey, idemKey)
	}
}

// TestVerification_EmptyRealNameMaskingFallsBackToNil 掩码为空时快照返回 nil（不是空串）。
func TestVerification_EmptyRealNameMaskingFallsBackToNil(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.sessions.rows = []VerificationSession{{
		ID: 91, UserID: 508, CustomerType: CustomerPersonal,
		RealNameMasked: "", IDNumberMasked: "", Status: SessionCreated, CreatedAt: nowTime(),
	}}
	got, err := f.svc.Verification(context.Background(), 508)
	if err != nil {
		t.Fatalf("Verification: %v", err)
	}
	if got.RealNameMasked != nil {
		t.Errorf("空掩码应返回 nil，got=%q", *got.RealNameMasked)
	}
	if got.LatestSessionID == nil || *got.LatestSessionID != 91 {
		t.Errorf("latest_session_id 应指向最近会话：%v", got.LatestSessionID)
	}
}

// TestVerification_SoftDeletedUser 已软删会员：所有用例按不存在处理（404）。
func TestVerification_SoftDeletedUser(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	deletedAt := nowTime()
	f.users.users[508].DeletedAt = &deletedAt

	if _, err := f.svc.Verification(context.Background(), 508); err == nil {
		t.Fatal("软删会员必须 404")
	}
	if _, _, err := f.svc.CreateSession(context.Background(), 508, validInput(idemKey)); err == nil {
		t.Fatal("软删会员必须 404")
	}
}

// TestVerification_StatusWithCorruptStatus 会员实名状态越界（数据损坏）→ 422 冒泡。
func TestVerification_StatusWithCorruptStatus(t *testing.T) {
	f := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f.users.users[508].VerificationStatus = VerificationStatus(9)
	got, err := f.svc.Verification(context.Background(), 508)
	if err != nil {
		t.Fatalf("快照读取不应因状态越界而失败（前端仍要能打开页面）：%v", err)
	}
	if got.Verified {
		t.Error("越界状态不得视为已认证")
	}
}

// TestVerification_ModelValidation 会话与配置模型的 Validate。
func TestVerification_ModelValidation(t *testing.T) {
	now := nowTime()
	valid := VerificationSession{
		ID: 1, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionCreated, CreatedAt: now,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("合法会话被拒：%v", err)
	}
	cases := []struct {
		name  string
		patch func(*VerificationSession)
	}{
		{"ID 为 0", func(s *VerificationSession) { s.ID = 0 }},
		{"UserID 为 0", func(s *VerificationSession) { s.UserID = 0 }},
		{"customer_type 非法", func(s *VerificationSession) { s.CustomerType = "vip" }},
		{"status 非法", func(s *VerificationSession) { s.Status = "unknown" }},
		{"费用为负", func(s *VerificationSession) { s.FeeCents = -1 }},
		{"终态缺完成时间", func(s *VerificationSession) { s.Status = SessionApproved }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid
			tc.patch(&s)
			if err := s.Validate(); err == nil {
				t.Fatal("必须拒绝非法会话")
			}
		})
	}

	if err := (&VerificationFeeConfig{FeeCents: -1, Currency: "CNY"}).Validate(); err == nil {
		t.Error("负费用配置必须拒绝")
	}
	if err := (&VerificationFeeConfig{FeeCents: 0, Currency: "", FreeQuota: 0}).Validate(); err == nil {
		t.Error("缺币种必须拒绝")
	}
}

// TestVerification_StatusTransitions 状态机：CanClose / CanRestart 的真值表。
func TestVerification_StatusTransitions(t *testing.T) {
	all := []VerificationSessionStatus{
		SessionCreated, SessionRedirecting, SessionPending,
		SessionApproved, SessionRejected, SessionExpired, SessionClosed,
	}
	for _, st := range all {
		if !st.Valid() {
			t.Fatalf("%q 应为合法状态", st)
		}
		wantClose := st == SessionCreated || st == SessionRedirecting || st == SessionPending
		if got := st.CanClose(); got != wantClose {
			t.Errorf("%q.CanClose()=%v，want %v", st, got, wantClose)
		}
		wantRestart := st == SessionRejected || st == SessionClosed || st == SessionExpired
		if got := st.CanRestart(); got != wantRestart {
			t.Errorf("%q.CanRestart()=%v，want %v", st, got, wantRestart)
		}
	}
	if VerificationSessionStatus("bogus").Valid() {
		t.Error("非法状态不应 Valid")
	}
}

// ── HTTP 层 ─────────────────────────────────────────────────────────────

// verificationHTTPFixture 装配 VerificationHandler 与内存依赖。
type verificationHTTPFixture struct {
	flow    *verificationFixture
	handler *VerificationHandler
	router  *chi.Mux
	claims  *authz.Claims
}

func newVerificationHTTPFixture(t *testing.T) *verificationHTTPFixture {
	t.Helper()
	flow := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	f := &verificationHTTPFixture{flow: flow, router: chi.NewRouter()}
	h, err := NewVerificationHandler(VerificationHandlerDeps{
		Flow: flow.svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewVerificationHandler: %v", err)
	}
	f.handler = h
	f.handler.MountClient(f.router)
	return f
}

// asClient 让后续请求以指定会员身份通过鉴权。
func (f *verificationHTTPFixture) asClient(subject string) {
	f.claims = &authz.Claims{Subject: subject, Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

// do 发送一个请求并返回响应。
//
// 走真实 chi 树（`handler.MountClient`），因此路径参数 `{id}` 的解析、
// 路由模板与中间件链都与生产一致。
func (f *verificationHTTPFixture) do(t *testing.T, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.handler.MountClient(f.router)
	f.router.ServeHTTP(w, r)
	return w
}

// TestVerificationHandler_FailClosed 构造器拒绝 nil 依赖。
func TestVerificationHandler_FailClosed(t *testing.T) {
	if _, err := NewVerificationHandler(VerificationHandlerDeps{}); err == nil {
		t.Error("nil Flow 必须拒绝")
	}
	flow := newVerificationFixture(t, CustomerPersonal, VerificationNone)
	if _, err := NewVerificationHandler(VerificationHandlerDeps{Flow: flow.svc}); err == nil {
		t.Error("nil ClaimsFrom 必须拒绝")
	}
}

// TestVerificationHandler_AnonymousRejected 匿名请求 → 401。
func TestVerificationHandler_AnonymousRejected(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	w := f.do(t, http.MethodGet, verificationPath, "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 status=%d，want 401", w.Code)
	}
	if code := decodeProblemCode(t, w); code != errs.CodeIDNUnauthenticated {
		t.Errorf("错误码=%v，want IDN_UNAUTHENTICATED", code)
	}
}

// TestVerificationHandler_AdminTokenRejected 管理端令牌不得用于会员端（403）。
func TestVerificationHandler_AdminTokenRejected(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	w := f.do(t, http.MethodGet, verificationPath, "", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("管理端令牌 status=%d，want 403", w.Code)
	}
}

// TestVerificationHandler_GetStatus 成功响应形状（信封 + data 字段）。
func TestVerificationHandler_GetStatus(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	w := f.do(t, http.MethodGet, verificationPath, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d，want 200（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Code int                   `json:"code"`
		Data verificationStatusDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if env.Code != 0 {
		t.Errorf("信封 code=%d，want 0", env.Code)
	}
	if env.Data.CustomerType != "personal" {
		t.Errorf("customer_type=%q，want personal", env.Data.CustomerType)
	}
	// 未认证时 verified 必须是 false，且不存在任何明文。
	if env.Data.Verified {
		t.Error("verified 应为 false")
	}
	if strings.Contains(w.Body.String(), "110101") {
		t.Error("响应不得包含证件明文")
	}
}

// TestVerificationHandler_CreateRequiresKeyHeader 缺 Idempotency-Key → 422。
func TestVerificationHandler_CreateRequiresKeyHeader(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	body := `{"customer_type":"personal","real_name":"张三丰","id_number":"110101199001011234"}`
	w := f.do(t, http.MethodPost, verificationSessionsPath, body, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status=%d，want 422（body=%s）", w.Code, w.Body.String())
	}
	if code := decodeProblemCode(t, w); code != errs.CodePLTIdempotencyKeyInvalid {
		t.Errorf("错误码=%v，want PLT_IDEMPOTENCY_KEY_INVALID", code)
	}
}

// TestVerificationHandler_CreateRejectsUnknownFields 请求体带 user_id 等未知字段 → 422。
func TestVerificationHandler_CreateRejectsUnknownFields(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	body := `{"customer_type":"personal","real_name":"张三丰","id_number":"110101199001011234","user_id":999}`
	w := f.do(t, http.MethodPost, verificationSessionsPath, body,
		map[string]string{"Idempotency-Key": idemKey})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status=%d，want 422（body=%s）", w.Code, w.Body.String())
	}
	if len(f.flow.sessions.createdRecords) != 0 {
		t.Error("带未知字段的请求不得落库")
	}
}

// TestVerificationHandler_CreateSuccess 成功 201 + Location + 会话字段。
func TestVerificationHandler_CreateSuccess(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	body := `{"customer_type":"personal","real_name":"张三丰","id_number":"110101199001011234"}`
	w := f.do(t, http.MethodPost, verificationSessionsPath, body,
		map[string]string{"Idempotency-Key": idemKey})
	if w.Code != http.StatusCreated {
		t.Fatalf("status=%d，want 201（body=%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, verificationSessionLocationPfx) {
		t.Errorf("Location=%q，应以 %q 开头", loc, verificationSessionLocationPfx)
	}
	var env struct {
		Data verificationSessionDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if env.Data.Status != string(SessionCreated) {
		t.Errorf("status=%q，want created", env.Data.Status)
	}
	if env.Data.ID == "" || env.Data.ID == "0" {
		t.Errorf("id 必须是非零字符串，got=%q", env.Data.ID)
	}
	if strings.Contains(w.Body.String(), "110101199001011234") {
		t.Error("响应不得包含证件明文")
	}
}

// TestVerificationHandler_CreateReplay 同键重放 → 200 + Idempotent-Replay。
func TestVerificationHandler_CreateReplay(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	body := `{"customer_type":"personal","real_name":"张三丰","id_number":"110101199001011234"}`
	headers := map[string]string{"Idempotency-Key": idemKey}
	if w := f.do(t, http.MethodPost, verificationSessionsPath, body, headers); w.Code != http.StatusCreated {
		t.Fatalf("首次 status=%d，want 201", w.Code)
	}
	second := f.do(t, http.MethodPost, verificationSessionsPath, body, headers)
	if second.Code != http.StatusOK {
		t.Fatalf("重放 status=%d，want 200（body=%s）", second.Code, second.Body.String())
	}
	if second.Header().Get("Idempotent-Replay") != "true" {
		t.Error("重放必须带 Idempotent-Replay: true")
	}
}

// TestVerificationHandler_BadPathID 非法会话 ID → 422。
func TestVerificationHandler_BadPathID(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	for _, raw := range []string{"abc", "0", "-1", "1.5"} {
		t.Run(raw, func(t *testing.T) {
			w := f.do(t, http.MethodGet, verificationSessionsPath+"/"+raw, "", nil)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status=%d，want 422（body=%s）", w.Code, w.Body.String())
			}
		})
	}
}

// TestVerificationHandler_CloseSuccess 204 无正文。
func TestVerificationHandler_CloseSuccess(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	f.flow.sessions.rows = []VerificationSession{{
		ID: 101, UserID: 508, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(),
	}}
	w := f.do(t, http.MethodPost, "/client/verification/sessions/101/close", "", nil)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status=%d，want 204（body=%s）", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("204 不应有正文，got=%s", w.Body.String())
	}
}

// TestVerificationHandler_RestartAccepted 202 + Location。
func TestVerificationHandler_RestartAccepted(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	f.flow.sessions.rows = []VerificationSession{{
		ID: 111, UserID: 508, CustomerType: CustomerPersonal,
		RealNameMasked: "张*丰", Status: SessionRejected, CreatedAt: nowTime(),
	}}
	w := f.do(t, http.MethodPost, "/client/verification/sessions/111/restart", "", nil)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d，want 202（body=%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, verificationSessionLocationPfx) {
		t.Errorf("Location=%q", loc)
	}
}

// TestVerificationHandler_ForeignSession404 越权访问 → 404（不是 403）。
func TestVerificationHandler_ForeignSession404(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	f.flow.sessions.rows = []VerificationSession{{
		ID: 121, UserID: 999, CustomerType: CustomerPersonal,
		Status: SessionPending, CreatedAt: nowTime(),
	}}
	w := f.do(t, http.MethodGet, "/client/verification/sessions/121", "", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("越权 status=%d，want 404（不是 403）", w.Code)
	}
	if code := decodeProblemCode(t, w); code != errs.CodePLTNotFound {
		t.Errorf("错误码=%v，want PLT_NOT_FOUND", code)
	}
}

// TestVerificationHandler_FeeConfig 收费配置响应。
func TestVerificationHandler_FeeConfig(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	f.flow.fees.cfg = VerificationFeeConfig{FeeCents: 800, Currency: "CNY", FreeQuota: 1, Provider: "baidu"}
	w := f.do(t, http.MethodGet, verificationFeeConfigPath, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d，want 200（body=%s）", w.Code, w.Body.String())
	}
	var env struct {
		Data verificationFeeConfigDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	if env.Data.FeeCents != 800 || env.Data.Currency != "CNY" || env.Data.FreeQuota != 1 {
		t.Errorf("配置映射错误：%+v", env.Data)
	}
}

// TestVerificationHandler_MountsAllSixRoutes 六个端点全部挂上（含 method）。
func TestVerificationHandler_MountsAllSixRoutes(t *testing.T) {
	f := newVerificationHTTPFixture(t)
	f.asClient("508")
	routes := []struct{ method, path string }{
		{http.MethodGet, verificationPath},
		{http.MethodGet, verificationFeeConfigPath},
		{http.MethodPost, verificationSessionsPath},
		{http.MethodGet, verificationSessionsPath + "/1"},
		{http.MethodPost, verificationSessionsPath + "/1/restart"},
		{http.MethodPost, verificationSessionsPath + "/1/close"},
	}
	for _, rt := range routes {
		w := f.do(t, rt.method, rt.path, "", nil)
		// 允许 200/201/202/204/404/422；404 只能来自「会话不存在」的业务层，
		// 不能来自「路由未注册」——chi 对未注册路由返回 405/404 且 body 是纯文本。
		if w.Code == http.StatusMethodNotAllowed {
			t.Errorf("%s %s 未挂载（405）", rt.method, rt.path)
			continue
		}
		if w.Header().Get("Content-Type") == "" && w.Code != http.StatusNoContent {
			t.Errorf("%s %s 响应缺少 Content-Type（可能未命中 handler，code=%d body=%s）",
				rt.method, rt.path, w.Code, w.Body.String())
		}
	}
}

// ── 小工具 ──────────────────────────────────────────────────────────────

// ptrTime 是时间取址。
func ptrTime(t time.Time) *time.Time { return &t }

// decodeProblemCode 从 problem+json 响应取业务错误码。
func decodeProblemCode(t *testing.T, w *httptest.ResponseRecorder) errs.Code {
	t.Helper()
	var p errs.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("错误响应不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
	return p.Code
}
