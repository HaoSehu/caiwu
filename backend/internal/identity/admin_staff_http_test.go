package identity

// admin_staff_http_test.go —— 员工端点的传输层断言。
//
// 只测 HTTP 层的行为：路由存在、鉴权缺失、DTO 形状、枚举映射、错误码。
// 六条业务不变量由 admin_staff_test.go 覆盖，这里不重复。
//
// 响应 DTO 直接解码成 handler 的 staffMemberDTO 类型：字段改名会立刻让用例失败，
// 这正是「契约形状」要被钉住的地方。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 夹具 ────────────────────────────────────────────────────────────────

// staffHTTPFixture 是员工端点的最小装配（进程内 memAdminStaff + memRevoker）。
type staffHTTPFixture struct {
	repo    *memAdminStaff
	rev     *memRevoker
	svc     *AdminStaffService
	handler *AdminStaffHandler
	claims  *authz.Claims
}

// newStaffHTTPFixture 装配一个员工端点处理器。
func newStaffHTTPFixture(t *testing.T) *staffHTTPFixture {
	t.Helper()
	f := &staffHTTPFixture{
		repo: newMemAdminStaff(
			staffAccount(1, "root", AdminEnabled, *superRole(1)),
			staffAccount(2, "ops", AdminEnabled, *staffRole(3, "ops", "staff.manage")),
		),
		rev: &memRevoker{},
	}
	f.repo.roles[1] = superRole(1)
	f.repo.roles[3] = staffRole(3, "ops", "staff.manage")
	f.repo.otherSuperAdmins = 1
	f.svc = newStaffSvc(t, f.repo, f.rev)

	handler, err := NewAdminStaffHandler(AdminStaffHandlerDeps{
		Staff: f.svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewAdminStaffHandler: %v", err)
	}
	f.handler = handler
	return f
}

// asAdmin 让后续请求以管理员 1 的身份通过鉴权。
func (f *staffHTTPFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// do 发送一个请求（只注册员工路由，避免与 Handler.Routes 的路径冲突）。
func (f *staffHTTPFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	router := chi.NewRouter()
	f.handler.MountAdmin(router)
	router.ServeHTTP(w, r)
	return w
}

// TestNewAdminStaffHandlerFailClosed 两个依赖缺任一都必须拒绝构造。
func TestNewAdminStaffHandlerFailClosed(t *testing.T) {
	svc := newStaffSvc(t, newMemAdminStaff(), &memRevoker{})
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	if _, err := NewAdminStaffHandler(AdminStaffHandlerDeps{ClaimsFrom: claims}); err == nil {
		t.Fatal("nil Staff 必须拒绝构造")
	}
	if _, err := NewAdminStaffHandler(AdminStaffHandlerDeps{Staff: svc}); err == nil {
		t.Fatal("nil ClaimsFrom 必须拒绝构造")
	}
}

// TestAdminStaffRoutesRequireClaims 缺 claims 时六个端点都必须 401。
func TestAdminStaffRoutesRequireClaims(t *testing.T) {
	f := newStaffHTTPFixture(t) // 不调用 asAdmin
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/staff", ""},
		{http.MethodPost, "/admin/staff", `{"username":"a","password":"123456789012","role_ids":["1"]}`},
		{http.MethodPatch, "/admin/staff/2", `{"display_name":"x"}`},
		{http.MethodDelete, "/admin/staff/2", ""},
		{http.MethodPut, "/admin/staff/2/status", `{"status":"disabled"}`},
		{http.MethodPost, "/admin/staff/2/password_resets", `{"new_password":"123456789012"}`},
	}
	for _, c := range cases {
		w := f.do(t, c.method, c.path, c.body)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s：期望 401，得到 %d（body=%s）", c.method, c.path, w.Code, w.Body.String())
		}
		if code := problemCode(t, w); code != errs.CodeIDNUnauthenticated {
			t.Fatalf("%s %s：期望 IDN_UNAUTHENTICATED，得到 %s", c.method, c.path, code)
		}
	}
}

// TestAdminStaffRoutesRejectClientToken 会员令牌访问管理端必须 403。
func TestAdminStaffRoutesRejectClientToken(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/staff", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d", w.Code)
	}
}

// ── 列表 ────────────────────────────────────────────────────────────────

// TestAdminListStaff 列表必须回分页信封 + StaffMember 形状。
func TestAdminListStaff(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/staff?page=1&page_size=10&status=active", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var page struct {
		List  []staffMemberDTO `json:"list"`
		Total int              `json:"total"`
	}
	decodeData(t, w, &page)
	if page.Total != 2 || len(page.List) != 2 {
		t.Fatalf("(total, len) = (%d, %d)，期望 (2, 2)", page.Total, len(page.List))
	}
	for _, row := range page.List {
		if row.ID == "" {
			t.Fatal("id 必须以字符串形态输出（避免前端大整数精度丢失）")
		}
		if row.Status != statusParamActive {
			t.Fatalf("status 必须是契约枚举，得到 %q", row.Status)
		}
		if row.Roles == nil {
			t.Fatal("roles 必须是数组（不得为 null）")
		}
	}
}

// TestAdminListStaffBadStatus 非白名单状态是 422（不得静默不过滤）。
func TestAdminListStaffBadStatus(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/staff?status=bogus", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
}

// ── 创建 ────────────────────────────────────────────────────────────────

// TestAdminCreateStaff 创建成功必须 201 + Location + StaffMember。
func TestAdminCreateStaff(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"newbie","password":"123456789012","display_name":"小新","role_ids":["3"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/api/v1/admin/staff/100" {
		t.Fatalf("Location = %q，期望 /api/v1/admin/staff/100", loc)
	}
	// ADR-014 / 项目硬规则：成功响应统一走 httpx.WriteJSON 的信封
	// （`{code,message,data}`）。openapi 里 adminCreateStaff 的 201 直接写
	// `$ref: StaffMember`（未声明信封），与 ADR-014 不一致——按硬规则取信封，
	// 并在交付说明里记录这处契约待修订项。
	var dto staffMemberDTO
	decodeData(t, w, &dto)
	if dto.Username != "newbie" || dto.DisplayName != "小新" {
		t.Fatalf("返回的 StaffMember 错误：%+v", dto)
	}
	if len(dto.Roles) != 1 || dto.Roles[0].ID != "3" {
		t.Fatalf("roles 错误：%+v", dto.Roles)
	}
}

// TestAdminCreateStaffPasswordPolicy 8 位口令必须 422（管理端下限 12）。
func TestAdminCreateStaffPasswordPolicy(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"short","password":"12345678","role_ids":["3"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateStaffDuplicateIs409 账号重复必须 409（不是 422 / 500）。
func TestAdminCreateStaffDuplicateIs409(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()
	f.repo.insertErr = ErrAdminUsernameTaken

	w := f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"dup","password":"123456789012","role_ids":["3"]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %s", code)
	}
}

// TestAdminCreateStaffUnknownField 未知字段必须 422（防拼写错误静默失效）。
func TestAdminCreateStaffUnknownField(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"x","password":"123456789012","role_ids":["3"],"nickname":"旧字段名"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422（未知字段 nickname），得到 %d", w.Code)
	}
}

// TestAdminCreateStaffBadRoleID role_ids 里的非整数字符串必须 422。
func TestAdminCreateStaffBadRoleID(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"x","password":"123456789012","role_ids":["abc"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
	w = f.do(t, http.MethodPost, "/admin/staff",
		`{"username":"x","password":"123456789012","role_ids":[]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空 role_ids 期望 422，得到 %d", w.Code)
	}
}

// ── 更新 ────────────────────────────────────────────────────────────────

// TestAdminUpdateStaff 更新成功返回 200 + 更新后的 StaffMember。
func TestAdminUpdateStaff(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPatch, "/admin/staff/2", `{"display_name":"新名字"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var dto staffMemberDTO
	decodeData(t, w, &dto)
	if dto.DisplayName != "新名字" {
		t.Fatalf("display_name 未更新：%+v", dto)
	}
}

// TestAdminUpdateStaffNotFound 未知 ID 是 404。
func TestAdminUpdateStaffNotFound(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPatch, "/admin/staff/999", `{"display_name":"x"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
}

// TestAdminUpdateStaffUnknownRole 不存在的角色是 422（不是 500）。
func TestAdminUpdateStaffUnknownRole(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPatch, "/admin/staff/2", `{"role_ids":["77"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
}

// ── 删除 ────────────────────────────────────────────────────────────────

// TestAdminDeleteStaff 删除成功是 204（无响应体）。
func TestAdminDeleteStaff(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()
	f.repo.staff[2].Status = AdminDisabled

	w := f.do(t, http.MethodDelete, "/admin/staff/2", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("204 不得带响应体，得到 %q", w.Body.String())
	}
}

// TestAdminDeleteStaffEnabledIs409 删除启用中的员工是 409（契约要求的 Conflict）。
func TestAdminDeleteStaffEnabledIs409(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodDelete, "/admin/staff/2", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNConflict {
		t.Fatalf("期望 IDN_CONFLICT，得到 %s", code)
	}
}

// ── 启停 ────────────────────────────────────────────────────────────────

// TestAdminUpdateStaffStatus 启停成功是 204。
func TestAdminUpdateStaffStatus(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPut, "/admin/staff/2/status", `{"status":"disabled"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.repo.statusSet) != 1 || f.repo.statusSet[0] != AdminDisabled {
		t.Fatalf("状态未落库：%v", f.repo.statusSet)
	}
	if len(f.rev.calls) != 1 || f.rev.calls[0] != "admin/2" {
		t.Fatalf("必须吊销会话：%v", f.rev.calls)
	}
}

// TestAdminUpdateStaffStatusBadEnum 非枚举状态是 422。
func TestAdminUpdateStaffStatusBadEnum(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPut, "/admin/staff/2/status", `{"status":"on"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
	if len(f.repo.statusSet) != 0 {
		t.Fatal("被拒绝的请求不得写库")
	}
}

// TestAdminUpdateStaffStatusDisableSelf 停用自己是 409。
func TestAdminUpdateStaffStatusDisableSelf(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPut, "/admin/staff/1/status", `{"status":"disabled"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("期望 409，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 重置口令 ────────────────────────────────────────────────────────────

// TestAdminResetStaffPassword 重置成功是 204，并吊销目标会话。
func TestAdminResetStaffPassword(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff/2/password_resets",
		`{"new_password":"abcdefghijkl"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.rev.calls) != 1 || f.rev.calls[0] != "admin/2" {
		t.Fatalf("必须吊销目标会话：%v", f.rev.calls)
	}
}

// TestAdminResetStaffPasswordPolicy 短口令是 422。
func TestAdminResetStaffPasswordPolicy(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodPost, "/admin/staff/2/password_resets",
		`{"new_password":"12345678"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if len(f.rev.calls) != 0 {
		t.Fatal("被拒绝的请求不得吊销会话")
	}
}

// TestAdminResetStaffPasswordRequiresSuperAdmin 非超管重置他人口令是 403。
func TestAdminResetStaffPasswordRequiresSuperAdmin(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.claims = &authz.Claims{Subject: "2", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}

	w := f.do(t, http.MethodPost, "/admin/staff/1/password_resets",
		`{"new_password":"abcdefghijkl"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestStaffMemberDTOOmitsPermissions 响应**不得**下发权限码数组。
//
// 权限目录本身是敏感信息：员工页不需要它，而它会泄露「系统里还有哪些权限」，
// 其中可能包含当前操作者无权知晓的能力。
func TestStaffMemberDTOOmitsPermissions(t *testing.T) {
	f := newStaffHTTPFixture(t)
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/staff", "")
	var page struct {
		List []map[string]any `json:"list"`
	}
	decodeData(t, w, &page)
	for _, row := range page.List {
		if _, has := row["permissions"]; has {
			t.Fatalf("响应不得包含 permissions 字段：%+v", row)
		}
		if _, has := row["password_hash"]; has {
			t.Fatalf("响应不得包含 password_hash 字段：%+v", row)
		}
	}
}
