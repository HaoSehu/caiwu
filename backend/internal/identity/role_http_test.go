package identity

// role_http_test.go —— 角色 CRUD 的传输层用例。
//
// 用自建的最小 fixture（不复用 httpFixture）：角色端点只需要两个依赖——
// ClaimsFrom 与 RoleService——而 httpFixture 会牵来整套登录/审核依赖。
// 用一套依赖去测另一套行为，会让「测试为什么红了」变得难查。
//
// 覆盖的传输层契约（域层不变量在 role_test.go）：
//   - 未认证 401、跨端令牌 403；
//   - 列表走标准分页信封（data.list / total / page / page_size）；
//   - 创建 201 + Location；更新 200；删除 204；复制 201 + Location；
//   - ID 是十进制字符串、created_at 是 RFC 3339、description 空值输出 null；
//   - 冲突 / 内置角色锁定 → 409 IDN_CONFLICT，越权 → 403，不存在 → 404；
//   - permission_codes 缺失 → 422（required 语义）。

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

// roleFixture 是角色端点专用的最小 fixture。
type roleFixture struct {
	repo    *memRoles
	svc     *RoleService
	handler *Handler
	claims  *authz.Claims
}

// newRoleFixture 构造一个只带角色服务的 Handler。
func newRoleFixture(t *testing.T, roles ...*Role) *roleFixture {
	t.Helper()
	f := &roleFixture{repo: newMemRoles(roles...)}
	f.svc = newRoleSvc(t, f.repo)
	f.handler = &Handler{
		roles: f.svc,
		claimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	}
	return f
}

// asAdmin 让后续请求以管理员身份通过鉴权；scopes 决定它是不是超管。
func (f *roleFixture) asAdmin(scopes ...string) {
	f.claims = &authz.Claims{
		Subject: "7", Type: authz.TypAdmin, ID: "jti-role", Issuer: "caiwu",
		Scopes: scopes,
	}
}

// do 发送请求并返回响应（只挂角色的四条路由）。
func (f *roleFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	f.handler.mountRoleRoutes(r)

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

// TestRoleRoutesNotMountedWithoutService 未接线时不挂载（404 而非 500）。
func TestRoleRoutesNotMountedWithoutService(t *testing.T) {
	h := &Handler{claimsFrom: func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "7", Type: authz.TypAdmin}, true
	}}
	r := chi.NewRouter()
	h.mountRoleRoutes(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/roles", http.NoBody))
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，未接线时应 404", w.Code)
	}
}

// TestRoleListRequiresAdmin 匿名 401、会员端令牌 403。
func TestRoleListRequiresAdmin(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})

	if w := f.do(t, http.MethodGet, "/admin/roles", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 status = %d，期望 401", w.Code)
	}
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypClient, ID: "jti-c"}
	if w := f.do(t, http.MethodGet, "/admin/roles", ""); w.Code != http.StatusForbidden {
		t.Fatalf("会员令牌 status = %d，期望 403", w.Code)
	}
}

// TestRoleListPageEnvelope 列表必须是标准分页信封。
func TestRoleListPageEnvelope(t *testing.T) {
	f := newRoleFixture(t,
		&Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}, StaffCount: 3},
		&Role{ID: 2, Name: "admin", Permissions: []string{"*"}},
	)
	f.asAdmin("*")
	w := f.do(t, http.MethodGet, "/admin/roles?page=1&page_size=10", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200（body=%s）", w.Code, w.Body.String())
	}

	var env struct {
		Data struct {
			List     []adminRoleDTO `json:"list"`
			Total    int            `json:"total"`
			Page     int            `json:"page"`
			PageSize int            `json:"page_size"`
		} `json:"data"`
	}
	decodeBody(t, w, &env)
	if env.Data.Total != 2 || len(env.Data.List) != 2 {
		t.Fatalf("total=%d len=%d", env.Data.Total, len(env.Data.List))
	}
	if env.Data.Page != 1 || env.Data.PageSize != 10 {
		t.Fatalf("分页元数据不符：page=%d page_size=%d", env.Data.Page, env.Data.PageSize)
	}
	// is_system 由名字推导；id 是十进制字符串。
	if !env.Data.List[1].IsSystem || env.Data.List[0].IsSystem {
		t.Fatalf("is_system 推导错误：%+v", env.Data.List)
	}
	if env.Data.List[0].ID != "1" {
		t.Fatalf("id 必须是十进制字符串，实际 %q", env.Data.List[0].ID)
	}
	if env.Data.List[0].StaffCount != 3 {
		t.Fatalf("staff_count=%d", env.Data.List[0].StaffCount)
	}
	if env.Data.List[0].Description != nil {
		t.Fatalf("空 description 必须输出 null，实际 %v", *env.Data.List[0].Description)
	}
	if env.Data.List[0].CreatedAt == "" {
		t.Fatal("created_at 不能为空")
	}
}

// TestRoleCreateLocationAndBody 201 + Location + 响应体。
func TestRoleCreateLocationAndBody(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles",
		`{"name":"ops","description":"运维","permission_codes":["user.list","ticket.reply"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（body=%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/api/v1/admin/roles/1" {
		t.Fatalf("Location = %q", loc)
	}
	var dto adminRoleDTO
	decodeData(t, w, &dto)
	if dto.Name != "ops" || dto.IsSystem {
		t.Fatalf("响应体不符：%+v", dto)
	}
	if dto.Description == nil || *dto.Description != "运维" {
		t.Fatalf("description 未回显：%+v", dto.Description)
	}
	if len(dto.PermissionCodes) != 2 || dto.PermissionCodes[0] != "user.list" {
		t.Fatalf("permission_codes 未原序返回：%v", dto.PermissionCodes)
	}
}

// TestRoleCreatePermissionCodesRequired 缺失 permission_codes 必须 422。
func TestRoleCreatePermissionCodesRequired(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"ops"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("code = %q", code)
	}
}

// TestRoleCreateNameRequired 缺失 name 必须 422。
func TestRoleCreateNameRequired(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles", `{"permission_codes":[]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
}

// TestRoleCreateUnknownFieldRejected 未知字段必须 422（DecodeJSON 的约定）。
func TestRoleCreateUnknownFieldRejected(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles",
		`{"name":"ops","permission_codes":[],"label":"旧字段"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
}

// TestRoleCreateConflictIs409 标识冲突映射为 409（契约声明）。
func TestRoleCreateConflictIs409(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"ops","permission_codes":[]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodeIDNConflict {
		t.Fatalf("code = %q，期望 IDN_CONFLICT", code)
	}
	if !strings.Contains(w.Body.String(), "已被占用") {
		t.Fatalf("detail 必须点明冲突：%s", w.Body.String())
	}
}

// TestRoleCreateNotSuperIs403 非超管授予 * 必须 403。
func TestRoleCreateNotSuperIs403(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("role.manage", "user.manage")
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"evil","permission_codes":["*"]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d，期望 403（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNForbidden {
		t.Fatalf("code = %q", code)
	}
}

// TestRoleCreateWrongTypeIs403 会员端令牌不得进入写路径。
func TestRoleCreateWrongTypeIs403(t *testing.T) {
	f := newRoleFixture(t)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypClient, ID: "jti-c"}
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"ops","permission_codes":[]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d，期望 403", w.Code)
	}
}

// TestRoleUpdateOK 更新返回 200 与更新后的角色。
func TestRoleUpdateOK(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	f.asAdmin("*")
	w := f.do(t, http.MethodPatch, "/admin/roles/1",
		`{"name":"ops2","permission_codes":["ticket.reply"]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，期望 200（body=%s）", w.Code, w.Body.String())
	}
	var dto adminRoleDTO
	decodeData(t, w, &dto)
	if dto.Name != "ops2" || len(dto.PermissionCodes) != 1 || dto.PermissionCodes[0] != "ticket.reply" {
		t.Fatalf("响应体不符：%+v", dto)
	}
}

// TestRoleUpdateLockedIs409 内置角色不可编辑。
func TestRoleUpdateLockedIs409(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "super_admin", Permissions: []string{"*"}})
	f.asAdmin("*")
	w := f.do(t, http.MethodPatch, "/admin/roles/1", `{"name":"super_admin","permission_codes":["*"]}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 422（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "系统默认角色") {
		t.Fatalf("detail 必须点明是内置角色：%s", w.Body.String())
	}
}

// TestRoleUpdateNotFoundIs404 不存在的角色 404。
func TestRoleUpdateNotFoundIs404(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPatch, "/admin/roles/99", `{"name":"x","permission_codes":[]}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleUpdateBadIDIs422 非法路径 ID 422。
func TestRoleUpdateBadIDIs422(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPatch, "/admin/roles/abc", `{"name":"x","permission_codes":[]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
}

// TestRoleDeleteOK 删除返回 204 且无 body。
func TestRoleDeleteOK(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	w := f.do(t, http.MethodDelete, "/admin/roles/1", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d，期望 204（body=%s）", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Fatalf("204 不得带 body：%s", w.Body.String())
	}
}

// TestRoleDeleteInUseIs409 仍在使用 → 409（契约声明）。
func TestRoleDeleteInUseIs409(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops", StaffCount: 1})
	f.asAdmin("*")
	w := f.do(t, http.MethodDelete, "/admin/roles/1", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "仍有员工使用") {
		t.Fatalf("detail 必须点明原因：%s", w.Body.String())
	}
}

// TestRoleDeleteLockedIs409 内置角色不可删。
func TestRoleDeleteLockedIs409(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "visitor"})
	f.asAdmin("*")
	w := f.do(t, http.MethodDelete, "/admin/roles/1", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleDeleteNotFoundIs404 不存在的角色 404。
func TestRoleDeleteNotFoundIs404(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodDelete, "/admin/roles/99", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404", w.Code)
	}
}

// TestRoleCopyOK 复制返回 201 + Location。
func TestRoleCopyOK(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles/1/copies", `{"name":"ops_copy"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（body=%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); !strings.HasPrefix(loc, "/api/v1/admin/roles/") {
		t.Fatalf("Location = %q", loc)
	}
	var dto adminRoleDTO
	decodeData(t, w, &dto)
	if dto.Name != "ops_copy" || dto.ID == "1" {
		t.Fatalf("响应体不符：%+v", dto)
	}
}

// TestRoleCopyNameRequired 复制必须带 name（契约 required）。
func TestRoleCopyNameRequired(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles/1/copies", `{}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleCopyConflictIs409 副本名冲突 → 409（不自动加后缀）。
func TestRoleCopyConflictIs409(t *testing.T) {
	f := newRoleFixture(t,
		&Role{ID: 1, Name: "ops"},
		&Role{ID: 2, Name: "ops_copy"},
	)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles/1/copies", `{"name":"ops_copy"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleDeleteBadIDIs422 非法路径 ID 必须 422（不得落到仓储层）。
func TestRoleDeleteBadIDIs422(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	for _, id := range []string{"abc", "0", "-1"} {
		w := f.do(t, http.MethodDelete, "/admin/roles/"+id, "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("id=%q status = %d，期望 422（body=%s）", id, w.Code, w.Body.String())
		}
	}
	if len(f.repo.roles) != 1 {
		t.Fatal("非法 ID 不得删除任何角色")
	}
}

// TestRoleCopyUnknownFieldRejected 复制请求体拒绝未知字段（与创建同口径）。
//
// 复制只收 name；若静默忽略多余字段，客户端会以为「我传的 permissions 生效了」。
func TestRoleCopyUnknownFieldRejected(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles/1/copies",
		`{"name":"ops_copy","permission_codes":["*"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（body=%s）", w.Code, w.Body.String())
	}
	if len(f.repo.roles) != 1 {
		t.Fatal("拒绝时不得创建副本")
	}
}

// TestRoleCopySourceNotFoundIs404 源角色不存在 404（与 copy 其它分支并列的边界）。
func TestRoleCopySourceNotFoundIs404(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	w := f.do(t, http.MethodPost, "/admin/roles/9/copies", `{"name":"x"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleInvalidSubjectIs403 令牌主体非法时一律拒绝（fail-closed）。
//
// 即使 POST 用不到 AdminID，也不得让「sub 不是数字」的令牌进入写路径——
// 那会把「令牌主体不合法」变成「可以创建角色」。subjectID 的错误口径是
// 403 IDN_FORBIDDEN（已认证但身份不可用），不是 401。
func TestRoleInvalidSubjectIs403(t *testing.T) {
	f := newRoleFixture(t)
	f.claims = &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti"}
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"x","permission_codes":["user.list"]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d，期望 403（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodeIDNForbidden {
		t.Fatalf("code = %q，期望 IDN_FORBIDDEN", code)
	}
	if len(f.repo.roles) != 0 {
		t.Fatal("主体非法时不得落库")
	}
}

// TestRoleDTOShape 覆盖 DTO 的边界形状（description null、permission_codes 空数组）。
func TestRoleDTOShape(t *testing.T) {
	dto := newAdminRoleDTO(&Role{ID: 9007199254740993, Name: "ops"})
	if dto.ID != "9007199254740993" {
		t.Fatalf("大整数 ID 必须原样输出字符串：%q", dto.ID)
	}
	if dto.Description != nil {
		t.Fatal("空 description 必须是 null")
	}
	if dto.PermissionCodes == nil {
		t.Fatal("permission_codes 必须是 []，不是 null")
	}
	if dto.IsSystem {
		t.Fatal("自定义角色不是内置角色")
	}

	// 序列化后的实际 JSON 形状（前端按它解析）。
	b, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if string(raw["permission_codes"]) != "[]" {
		t.Fatalf("permission_codes = %s", raw["permission_codes"])
	}
	if string(raw["description"]) != "null" {
		t.Fatalf("description = %s", raw["description"])
	}
}

// TestRoleListOffset 第二页的 offset 必须是 `(page-1)*page_size`。
//
// 角色总量很小，这条换算错了在人工点两页时看不出来（第二页恰好也是空），
// 只会在角色变多后表现成「翻页看到重复行」。
func TestRoleListOffset(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	w := f.do(t, http.MethodGet, "/admin/roles?page=3&page_size=15", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（body=%s）", w.Code, w.Body.String())
	}
	if f.repo.lastQuery.Limit != 15 || f.repo.lastQuery.Offset != 30 {
		t.Fatalf("分页条件下传错误：limit=%d offset=%d，期望 15/30",
			f.repo.lastQuery.Limit, f.repo.lastQuery.Offset)
	}
}

// TestRoleServiceErrorPaths 覆盖 handler 在服务层故障时的 500 归一。
func TestRoleServiceErrorPaths(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	f.repo.delErr = errors.New("db down")
	w := f.do(t, http.MethodDelete, "/admin/roles/1", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500", w.Code)
	}
}

// TestRoleListBadPageIs422 分页参数非法必须 422（不得静默退回第一页）。
//
// 静默退回会让调用方以为「第 0 页」是合法输入，翻页逻辑的分页器从此
// 永远停在第一页，且没有任何错误可查。
func TestRoleListBadPageIs422(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	for _, q := range []string{"?page=0", "?page=abc", "?page_size=101", "?page_size=0"} {
		w := f.do(t, http.MethodGet, "/admin/roles"+q, "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status = %d，期望 422（body=%s）", q, w.Code, w.Body.String())
		}
		if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
			t.Fatalf("%s code = %q，期望 PLT_VALIDATION_FAILED", q, code)
		}
	}
}

// TestRoleListRepoFailureIs500 列表仓储故障必须 500，不得返回空页。
//
// 返回空页会让前端把「数据库故障」渲染成「系统里一个角色都没有」，
// 运营据此误判为数据丢失。故障必须是故障。
func TestRoleListRepoFailureIs500(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	f.repo.listErr = errors.New("db down")
	w := f.do(t, http.MethodGet, "/admin/roles", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTInternal {
		t.Fatalf("code = %q，期望 PLT_INTERNAL", code)
	}
}

// TestRoleCreateRepoFailureIs500 写库故障必须 500（不得冒成 409/422）。
func TestRoleCreateRepoFailureIs500(t *testing.T) {
	f := newRoleFixture(t)
	f.asAdmin("*")
	f.repo.saveErr = errors.New("db down")
	w := f.do(t, http.MethodPost, "/admin/roles", `{"name":"ops","permission_codes":[]}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", w.Code, w.Body.String())
	}
	if code := problemCode(t, w); code != errs.CodePLTInternal {
		t.Fatalf("code = %q，期望 PLT_INTERNAL", code)
	}
}

// TestRoleUpdateRepoFailureIs500 更新写库故障必须 500。
func TestRoleUpdateRepoFailureIs500(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	f.asAdmin("*")
	f.repo.saveErr = errors.New("db down")
	w := f.do(t, http.MethodPatch, "/admin/roles/1", `{"name":"ops","permission_codes":["user.list"]}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleCopyRepoFailureIs500 复制写库故障必须 500。
func TestRoleCopyRepoFailureIs500(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops", Permissions: []string{"user.list"}})
	f.asAdmin("*")
	f.repo.saveErr = errors.New("db down")
	w := f.do(t, http.MethodPost, "/admin/roles/1/copies", `{"name":"ops_copy"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", w.Code, w.Body.String())
	}
}

// TestRoleUpdateUnreadableRowIs500 存量行权限 JSON 损坏时读取必须失败。
//
// 读取侧 fail-closed：把损坏的权限列当成空数组放行，会让「编辑一次这个角色」
// 顺手把它的全部权限清空——损坏数据被静默改写，而不是被发现。
func TestRoleUpdateUnreadableRowIs500(t *testing.T) {
	f := newRoleFixture(t, &Role{ID: 1, Name: "ops"})
	f.asAdmin("*")
	f.repo.getErr = errors.New("adapter: 角色 1 的权限码不是 JSON 字符串数组")
	w := f.do(t, http.MethodPatch, "/admin/roles/1", `{"name":"ops","permission_codes":[]}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（body=%s）", w.Code, w.Body.String())
	}
}
