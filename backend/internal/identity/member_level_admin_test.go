package identity

// member_level_admin_test.go —— 管理端会员等级（/admin/member_levels）的四类测试。
//
//	成功   列表（含会员数与折扣）、新建 201 + Location + 折扣落库
//	401    匿名 / 缺失 claims
//	403    client 令牌
//	404    ——（本组没有「按 ID 取单个」的端点，404 不可达；见文件末说明）
//	500    仓储故障（列表 / 查重 / 新建 / 写折扣 / 解析营销组）
//	409    名称冲突
//	422    名称空/超长、discount_bp 越界、thresholds 超键数
//
// 全部用内存替身驱动，不触数据库、不签发真实 JWT。
//
// # 为什么没有 404 用例
//
// 契约的 `adminListMemberLevels` / `adminCreateMemberLevel` 都没有路径参数，
// 也不存在「按 ID 取等级」的端点。硬凑一个 404 只会测到 handler 的
// 「找不到路由」分支（chi 的默认 404），而不是本域的行为——那是假测试。
// 域内的 `ErrMemberLevelNotFound` 由定价路径（`LevelService.PriceFor`）使用，
// 已在 levels_test.go 覆盖。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memMemberLevelAdmin 是 MemberLevelAdminRepo 的内存替身。
//
// 刻意实现**名称唯一性**与「默认组解析」的真实语义：若替身允许重名或
// 总是返回一个组，那么「409 冲突」与「多个营销组 → 422」两条用例会
// 恒通过而实际没测到东西。
type memMemberLevelAdmin struct {
	levels []MemberLevelWithCount
	// groups 是营销组 ID 列表；0 个 → 无默认组，1 个 → 用它，多个 → 冲突。
	groups []uint64
	nextID uint64

	listErr     error
	countErr    error
	createErr   error
	discountErr error
	groupErr    error

	// 调用记录，用于断言「写折扣时用的是哪个组、什么比例」。
	discountCalls []discountCall
	createdInputs []MemberLevelCreateInput
}

type discountCall struct {
	LevelID uint64
	GroupID uint64
	RatioBP int32
}

func newMemMemberLevelAdmin(levels ...MemberLevelWithCount) *memMemberLevelAdmin {
	maxID := uint64(0)
	for i := range levels {
		if levels[i].ID > maxID {
			maxID = levels[i].ID
		}
	}
	return &memMemberLevelAdmin{
		levels: levels,
		groups: []uint64{1},
		nextID: maxID + 1,
	}
}

func (m *memMemberLevelAdmin) ListLevelsWithCounts(_ context.Context) ([]MemberLevelWithCount, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := make([]MemberLevelWithCount, len(m.levels))
	copy(out, m.levels)
	return out, nil
}

func (m *memMemberLevelAdmin) CountByName(_ context.Context, name string, excludeID uint64) (int64, error) {
	if m.countErr != nil {
		return 0, m.countErr
	}
	var n int64
	for i := range m.levels {
		if m.levels[i].ID == excludeID {
			continue
		}
		if strings.TrimSpace(m.levels[i].Name) == name {
			n++
		}
	}
	return n, nil
}

func (m *memMemberLevelAdmin) CreateLevel(_ context.Context,
	in MemberLevelCreateInput) (*MemberLevel, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	m.createdInputs = append(m.createdInputs, in)
	level := MemberLevel{
		ID:        m.nextID,
		Name:      in.Name,
		Status:    in.Status,
		Remark:    in.Remark,
		CreatedAt: nowTime(),
		UpdatedAt: nowTime(),
	}
	m.nextID++
	m.levels = append(m.levels, MemberLevelWithCount{MemberLevel: level, DiscountBP: in.DiscountBP})
	return &level, nil
}

func (m *memMemberLevelAdmin) UpsertDefaultDiscount(_ context.Context,
	levelID, groupID uint64, ratioBP int32) error {
	if m.discountErr != nil {
		return m.discountErr
	}
	m.discountCalls = append(m.discountCalls, discountCall{levelID, groupID, ratioBP})
	return nil
}

func (m *memMemberLevelAdmin) DefaultMarketingGroupID(_ context.Context) (uint64, error) {
	if m.groupErr != nil {
		return 0, m.groupErr
	}
	switch len(m.groups) {
	case 0:
		return 0, nil
	case 1:
		return m.groups[0], nil
	default:
		return 0, ErrMemberLevelDefaultGroupUnresolved
	}
}

// ── 装配 ────────────────────────────────────────────────────────────────

type memberLevelAdminFixture struct {
	repo    *memMemberLevelAdmin
	svc     *MemberLevelAdminService
	handler *MemberLevelAdminHandler
	claims  *authz.Claims
}

func newMemberLevelAdminFixture(t *testing.T, levels ...MemberLevelWithCount) *memberLevelAdminFixture {
	t.Helper()
	repo := newMemMemberLevelAdmin(levels...)
	svc, err := NewMemberLevelAdminService(repo)
	if err != nil {
		t.Fatalf("NewMemberLevelAdminService: %v", err)
	}
	f := &memberLevelAdminFixture{repo: repo, svc: svc}
	h, herr := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		Service: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if herr != nil {
		t.Fatalf("NewMemberLevelAdminHandler: %v", herr)
	}
	f.handler = h
	return f
}

func (f *memberLevelAdminFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

func (f *memberLevelAdminFixture) asClient() {
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

func (f *memberLevelAdminFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	f.handler.MountAdminMemberLevels(r)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, path, http.NoBody)
	} else {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// decodeLevelList 解出列表信封里的 data 数组。
func decodeLevelList(t *testing.T, w *httptest.ResponseRecorder) []memberLevelDTO {
	t.Helper()
	var env struct {
		Code int              `json:"code"`
		Data []memberLevelDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析列表响应失败: %v（body=%s）", err, w.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应应带 code=0，实际 %d", env.Code)
	}
	return env.Data
}

// decodeLevel 解出单个等级响应（新建 201 用）。
func decodeLevel(t *testing.T, w *httptest.ResponseRecorder) memberLevelDTO {
	t.Helper()
	var env struct {
		Code int            `json:"code"`
		Data memberLevelDTO `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析等级响应失败: %v（body=%s）", err, w.Body.String())
	}
	return env.Data
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestAdminListMemberLevelsSuccess 列表：ID 字符串化、member_count 与 discount_bp 回显。
func TestAdminListMemberLevelsSuccess(t *testing.T) {
	f := newMemberLevelAdminFixture(t,
		MemberLevelWithCount{
			MemberLevel: MemberLevel{ID: 3, Name: "黄金", Status: MemberLevelEnabled},
			MemberCount: 42, DiscountBP: 9000,
		},
		MemberLevelWithCount{
			MemberLevel: MemberLevel{ID: 4, Name: "白银", Status: MemberLevelDisabled},
			MemberCount: 0, DiscountBP: 0,
		},
	)
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/member_levels", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	rows := decodeLevelList(t, w)
	if len(rows) != 2 {
		t.Fatalf("期望 2 行，实际 %d", len(rows))
	}
	if rows[0].ID != "3" || rows[0].Name != "黄金" {
		t.Errorf("首行不符：%+v", rows[0])
	}
	if rows[0].MemberCount != 42 {
		t.Errorf("member_count 期望 42，实际 %d", rows[0].MemberCount)
	}
	if rows[0].DiscountBP != 9000 {
		t.Errorf("discount_bp 期望 9000，实际 %d", rows[0].DiscountBP)
	}
	// 无会员 / 未配置折扣必须是 0，而不是被伪造成 10000（不打折）：
	// 伪装会让运营以为配置已生效。
	if rows[1].MemberCount != 0 || rows[1].DiscountBP != 0 {
		t.Errorf("未配置行应为 0/0，实际 %+v", rows[1])
	}
}

// TestAdminListMemberLevelsEmptyIsArray 空列表输出 `[]` 而不是 null。
func TestAdminListMemberLevelsEmptyIsArray(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/member_levels", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"data":[]`) {
		t.Errorf("空列表应序列化为 []，实际 %s", w.Body.String())
	}
}

// TestAdminCreateMemberLevelSuccess 新建：201 + Location + 折扣落到默认组。
func TestAdminCreateMemberLevelSuccess(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels",
		`{"name":"  黄金会员  ","discount_bp":9000,"thresholds":{"orders":5}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	loc := w.Header().Get("Location")
	if !strings.HasPrefix(loc, "/api/v1/admin/member_levels/") {
		t.Errorf("Location 应以列表前缀 + ID 开头，实际 %q", loc)
	}
	dto := decodeLevel(t, w)
	if dto.Name != "黄金会员" {
		t.Errorf("名称应去空白，实际 %q", dto.Name)
	}
	if dto.DiscountBP != 9000 {
		t.Errorf("discount_bp 应回显 9000，实际 %d", dto.DiscountBP)
	}
	if dto.MemberCount != 0 {
		t.Errorf("新建等级 member_count 应为 0，实际 %d", dto.MemberCount)
	}
	// thresholds 回显提交的形状（库里不存，见 member_level_admin.go 文件头）。
	if dto.Thresholds == nil || dto.Thresholds["orders"] != float64(5) {
		t.Errorf("thresholds 应原样回显，实际 %+v", dto.Thresholds)
	}
	// 折扣必须真的写进了库：只建等级不写折扣会让「看起来成功、实际没生效」。
	if len(f.repo.discountCalls) != 1 {
		t.Fatalf("期望写 1 次折扣，实际 %d", len(f.repo.discountCalls))
	}
	call := f.repo.discountCalls[0]
	if call.GroupID != 1 || call.RatioBP != 9000 || call.LevelID == 0 {
		t.Errorf("折扣写入参数不符：%+v", call)
	}
}

// TestAdminCreateMemberLevelDefaultsToEnabled 契约没有 status 字段，新建一律启用。
func TestAdminCreateMemberLevelDefaultsToEnabled(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"新等级","discount_bp":8000}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d", w.Code)
	}
	if len(f.repo.createdInputs) != 1 {
		t.Fatalf("期望 1 次创建，实际 %d", len(f.repo.createdInputs))
	}
	if f.repo.createdInputs[0].Status != MemberLevelEnabled {
		t.Errorf("新建等级应为启用，实际 %d", f.repo.createdInputs[0].Status)
	}
}

// TestAdminCreateMemberLevelBoundaryDiscount discount_bp 的边界值 1 与 10000 必须可用。
func TestAdminCreateMemberLevelBoundaryDiscount(t *testing.T) {
	for _, bp := range []string{"1", "10000"} {
		t.Run("bp="+bp, func(t *testing.T) {
			f := newMemberLevelAdminFixture(t)
			f.asAdmin()
			w := f.do(t, http.MethodPost, "/admin/member_levels",
				`{"name":"边界等级","discount_bp":`+bp+`}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("边界值 %s 应被接受，实际 %d（body=%s）", bp, w.Code, w.Body.String())
			}
		})
	}
}

// ── 401 / 403 ───────────────────────────────────────────────────────────

// TestMemberLevelAdminAnonymous 匿名访问必须 401。
func TestMemberLevelAdminAnonymous(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/member_levels", ""},
		{http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`},
	}
	for _, tc := range cases {
		w := f.do(t, tc.method, tc.path, tc.body)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 期望 401，实际 %d", tc.method, tc.path, w.Code)
		}
	}
}

// TestMemberLevelAdminClientTokenRejected client 令牌必须 403（不是 401）。
func TestMemberLevelAdminClientTokenRejected(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.asClient()
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/member_levels", ""},
		{http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`},
	}
	for _, tc := range cases {
		w := f.do(t, tc.method, tc.path, tc.body)
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s 期望 403，实际 %d（body=%s）", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
}

// ── 409 / 422 ───────────────────────────────────────────────────────────

// TestAdminCreateMemberLevelNameConflict 重名必须 409（不是 500 也不是 422）。
func TestAdminCreateMemberLevelNameConflict(t *testing.T) {
	f := newMemberLevelAdminFixture(t, MemberLevelWithCount{
		MemberLevel: MemberLevel{ID: 1, Name: "黄金", Status: MemberLevelEnabled},
	})
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"黄金","discount_bp":9000}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	// 冲突时不得写折扣：那会在没有等级的情况下留下孤儿折扣行。
	if len(f.repo.discountCalls) != 0 {
		t.Errorf("重名冲突不应写折扣，实际 %d 次", len(f.repo.discountCalls))
	}
}

// TestAdminCreateMemberLevelValidation 字段级 422。
func TestAdminCreateMemberLevelValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		code string
	}{
		{"空名称", `{"name":"   ","discount_bp":9000}`, "PLT_VALIDATION_FAILED"},
		{"名称超长", `{"name":"` + strings.Repeat("等", 51) + `","discount_bp":9000}`, "PLT_VALIDATION_FAILED"},
		{"折扣为 0", `{"name":"x","discount_bp":0}`, "PLT_VALIDATION_FAILED"},
		{"折扣越界", `{"name":"x","discount_bp":10001}`, "PLT_VALIDATION_FAILED"},
		{"折扣为负", `{"name":"x","discount_bp":-1}`, "PLT_VALIDATION_FAILED"},
		{"折扣超出 int32", `{"name":"x","discount_bp":4294967296}`, "PLT_VALIDATION_FAILED"},
		{"缺折扣字段", `{"name":"x"}`, "PLT_VALIDATION_FAILED"},
		{"未知字段", `{"name":"x","discount_bp":9000,"status":1}`, "PLT_VALIDATION_FAILED"},
		{"空体", ``, "PLT_VALIDATION_FAILED"},
		{"thresholds 超键数", `{"name":"x","discount_bp":9000,"thresholds":{` +
			thresholdKeysJSON(33) + `}}`, "PLT_VALIDATION_FAILED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberLevelAdminFixture(t)
			f.asAdmin()
			w := f.do(t, http.MethodPost, "/admin/member_levels", tc.body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("期望 422，实际 %d（body=%s）", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.code) {
				t.Errorf("响应应含错误码 %s，实际 %s", tc.code, w.Body.String())
			}
			if len(f.repo.createdInputs) != 0 {
				t.Errorf("校验失败不得落库，实际创建了 %d 条", len(f.repo.createdInputs))
			}
		})
	}
}

// thresholdKeysJSON 生成 n 个唯一键的 thresholds 对象字面量。
//
// 复用 role_test.go 的同包 `itoa`：两处各写一份会让「测试工具」本身
// 也出现两个实现，而它们没有值得区分的语义。
func thresholdKeysJSON(n int) string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, `"key_`+itoa(i)+`":1`)
	}
	return strings.Join(out, ",")
}

// TestAdminCreateMemberLevelNoMarketingGroup 库中没有营销组 → 422（不是 500）。
func TestAdminCreateMemberLevelNoMarketingGroup(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.repo.groups = nil
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "营销组") {
		t.Errorf("错误说明应提到营销组，实际 %s", w.Body.String())
	}
	// 不得先建等级再失败：那会留下一条没有折扣的等级，重试还会撞名称冲突。
	if len(f.repo.createdInputs) != 0 {
		t.Errorf("无营销组时不得建等级，实际建了 %d 条", len(f.repo.createdInputs))
	}
}

// TestAdminCreateMemberLevelAmbiguousMarketingGroup 多个营销组 → 422 并说明原因。
func TestAdminCreateMemberLevelAmbiguousMarketingGroup(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.repo.groups = []uint64{1, 2, 3}
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "多个营销组") {
		t.Errorf("错误说明应指明「多个营销组」，实际 %s", w.Body.String())
	}
	if len(f.repo.createdInputs) != 0 {
		t.Errorf("目标组不唯一时不得建等级")
	}
}

// ── 500 ─────────────────────────────────────────────────────────────────

// TestAdminListMemberLevelsError 列表仓储故障 → 500。
func TestAdminListMemberLevelsError(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.repo.listErr = errors.New("boom")
	f.asAdmin()
	w := f.do(t, http.MethodGet, "/admin/member_levels", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateMemberLevelRepoErrors 新建路径每一步的故障都必须 500。
func TestAdminCreateMemberLevelRepoErrors(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(*memMemberLevelAdmin)
	}{
		{"查重失败", func(m *memMemberLevelAdmin) { m.countErr = errors.New("boom") }},
		{"解析组失败", func(m *memMemberLevelAdmin) { m.groupErr = errors.New("boom") }},
		{"建等级失败", func(m *memMemberLevelAdmin) { m.createErr = errors.New("boom") }},
		{"写折扣失败", func(m *memMemberLevelAdmin) { m.discountErr = errors.New("boom") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMemberLevelAdminFixture(t)
			tc.break_(f.repo)
			f.asAdmin()
			w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("期望 500，实际 %d（body=%s）", w.Code, w.Body.String())
			}
		})
	}
}

// TestAdminCreateMemberLevelDiscountFailureNotSwallowed 写折扣失败必须冒泡。
//
// 这条单独立一个用例：如果实现「建等级成功 → 写折扣失败 → 仍返回 201」，
// 等级存在但折扣不存在，定价会按原价成交且无人发现。必须 500。
func TestAdminCreateMemberLevelDiscountFailureNotSwallowed(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	f.repo.discountErr = errors.New("折扣表写入失败")
	f.asAdmin()
	w := f.do(t, http.MethodPost, "/admin/member_levels", `{"name":"x","discount_bp":9000}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("折扣写入失败必须 500（不得返回 201），实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 构造器 fail-closed ──────────────────────────────────────────────────

// TestMemberLevelAdminHandlerFailClosed 缺依赖必须拒绝构造。
func TestMemberLevelAdminHandlerFailClosed(t *testing.T) {
	if _, err := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{}); err == nil {
		t.Error("缺 Service 与 ClaimsFrom 应拒绝构造")
	}
	svc, _ := NewMemberLevelAdminService(newMemMemberLevelAdmin())
	if _, err := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		Service: svc,
	}); err == nil {
		t.Error("缺 ClaimsFrom 应拒绝构造")
	}
	if _, err := NewMemberLevelAdminHandler(MemberLevelAdminHandlerDeps{
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
	}); err == nil {
		t.Error("缺 Service 应拒绝构造")
	}
}

// TestNewMemberLevelAdminServiceFailClosed 服务层同样 fail-closed。
func TestNewMemberLevelAdminServiceFailClosed(t *testing.T) {
	if _, err := NewMemberLevelAdminService(nil); err == nil {
		t.Error("nil repo 应拒绝构造")
	}
}

// TestMemberLevelAdminServiceZeroValue 零值服务必须报内部错误而不是 panic。
func TestMemberLevelAdminServiceZeroValue(t *testing.T) {
	var svc *MemberLevelAdminService
	if _, err := svc.List(context.Background()); err == nil {
		t.Error("零值服务 List 应报错")
	}
	if _, err := svc.Create(context.Background(), MemberLevelCreateInput{}); err == nil {
		t.Error("零值服务 Create 应报错")
	}
}

// TestMemberLevelAdminServiceRejectsBadRows 坏行必须冒泡而不是被静默跳过。
func TestMemberLevelAdminServiceRejectsBadRows(t *testing.T) {
	f := newMemberLevelAdminFixture(t, MemberLevelWithCount{
		// ID 为 0 违反 Validate。
		MemberLevel: MemberLevel{ID: 0, Name: "坏行", Status: MemberLevelEnabled},
	})
	if _, err := f.svc.List(context.Background()); err == nil {
		t.Error("ID=0 的等级行应被拒绝")
	}

	f2 := newMemberLevelAdminFixture(t, MemberLevelWithCount{
		MemberLevel: MemberLevel{ID: 1, Name: "负会员数", Status: MemberLevelEnabled},
		MemberCount: -1,
	})
	if _, err := f2.svc.List(context.Background()); err == nil {
		t.Error("负会员数应被拒绝")
	}
}

// TestMemberLevelServiceErrorIsErrs 服务层错误必须是 *errs.Error（否则会被归一成 500）。
func TestMemberLevelServiceErrorIsErrs(t *testing.T) {
	f := newMemberLevelAdminFixture(t)
	_, err := f.svc.Create(context.Background(), MemberLevelCreateInput{
		Name: "x", DiscountBP: 0, Status: MemberLevelEnabled,
	})
	if err == nil {
		t.Fatal("discount_bp=0 应被拒绝")
	}
	if errs.As(err) == nil {
		t.Errorf("校验错误应是 *errs.Error（否则 HTTP 层会归成 500），实际 %T", err)
	}
}
