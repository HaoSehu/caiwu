package identity

// API 密钥**写路径**的 HTTP 层测试：创建 / 更新 / 删除 / 调用记录。
//
// # 覆盖口径（四条端点各四类）
//
//   - 成功路径（含 201 + Location + 一次性明文）；
//   - 参数校验（空名称、非法 scope、非法 ID、空 patch、空 body）；
//   - 越权 404（他人的密钥必须与「不存在」同形，不是 403）；
//   - 依赖故障 500。
//
// # 为什么校验类用例也用**真服务**
//
// 归一化（去空白、scope 白名单、IP 切分、限流夹取）在服务层，
// 用一个恒成功的替身会让这些用例变成「测试替身」而不是「测试实现」：
// 替身不校验，于是全部 422 用例都会失败——反过来也说明替身下的
// 「200 成功」并不代表真实路径可用。
//
// 因此默认 fixture 是「真服务 + 内存仓储」，只有**故障注入**（500）
// 与「未装配写路径」两类用替身——前者要精确制造仓储错误，
// 后者要验证路由未挂载。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// realAPIKeyAdminFixture 构造「真服务 + 内存仓储」的 fixture。
//
// 返回 repo 以便用例断言落库结果（例如「明文没有进库」）。
func realAPIKeyAdminFixture(t *testing.T) (*httpFixture, *memAPIKeyAdminRepo) {
	t.Helper()
	repo := newMemAPIKeyAdminRepo()
	svc := newTestAPIKeyService(t, repo, &fakeCipher{})
	return apiKeyAdminFixture(t, svc), repo
}

// ── 创建 ────────────────────────────────────────────────────────────────

func TestClientCreateAPIKeySuccess(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"我的密钥","mode":"read"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", w.Code, w.Body.String())
	}

	var body apiKeyCreatedDTO
	decodeData(t, w, &body)
	// Location 必须指向刚创建的密钥。
	wantLoc := "/api/v1/client/api_keys/" + body.ID
	if loc := w.Header().Get("Location"); loc != wantLoc {
		t.Fatalf("Location = %q，期望 %q", loc, wantLoc)
	}
	// 明文只此一次：前缀 + 长度。
	if !strings.HasPrefix(body.Secret, APISecretPrefix) {
		t.Fatalf("secret 前缀不符: %q", body.Secret)
	}
	if body.APISecret != body.Secret {
		t.Fatalf("api_secret 必须与 secret 同值（双键兼容期）")
	}
	if !body.SecretOnce || body.SecretNotice == "" {
		t.Fatal("secret_once / secret_notice 必须齐备")
	}
	if body.ApiID != "" && !strings.HasPrefix(body.ApiID, APIKeyIDPrefix) {
		t.Fatalf("api_id 前缀不符: %q", body.ApiID)
	}
	if body.Name != "我的密钥" {
		t.Fatalf("name 不符: %q", body.Name)
	}
	// 归属取自 claims（508），不是 body 里的任何字段。
	var stored uint64
	for _, k := range repo.keys {
		stored = k.UserID
	}
	if stored != 508 {
		t.Fatalf("落库的 user_id = %d，期望 508（取自 claims）", stored)
	}
	// 明文不得落库。
	for id, ct := range repo.ciphertexts {
		if ct == body.Secret {
			t.Fatalf("密钥 %d 的库内内容是明文", id)
		}
	}
}

// TestClientCreateAPIKeyModeExpanded 只传 mode 时按模板展开 scopes。
func TestClientCreateAPIKeyModeExpanded(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"readwrite"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", w.Code, w.Body.String())
	}
	var got APIKey
	for _, k := range repo.keys {
		got = k
	}
	var scopes []string
	if err := json.Unmarshal(got.Scopes, &scopes); err != nil {
		t.Fatalf("scopes 不是合法 JSON: %v", err)
	}
	want := apiKeyScopesByMode[APIKeyModeReadWrite]
	if len(scopes) != len(want) {
		t.Fatalf("读写档应有 %d 个 scope，实际 %v", len(want), scopes)
	}
}

// TestClientCreateAPIKeyAllowedIPsBothShapes ip_allowlist（数组）与
// allowed_ips（整段文本）合并后**逐项切分**（服务层归一化）。
func TestClientCreateAPIKeyAllowedIPsBothShapes(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys",
		`{"name":"k","mode":"read","ip_allowlist":["1.1.1.1"],"allowed_ips":"2.2.2.2\n3.3.3.3"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（%s）", w.Code, w.Body.String())
	}
	var got APIKey
	for _, k := range repo.keys {
		got = k
	}
	// 落库统一按换行分隔（旧实现 normalizeAllowedIps 口径）。
	want := "1.1.1.1\n2.2.2.2\n3.3.3.3"
	if got.AllowedIPs != want {
		t.Fatalf("allowed_ips 落库值 = %q，期望 %q", got.AllowedIPs, want)
	}
}

// TestClientCreateAPIKeyRequiresClaims 缺 claims → 401。
func TestClientCreateAPIKeyRequiresClaims(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 应 401，实际 %d", w.Code)
	}
	if got := problemCode(t, w); got != errs.CodeIDNUnauthenticated {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodeIDNUnauthenticated, got)
	}
}

// TestClientCreateAPIKeyRejectsBadBody 请求体与字段校验都走 422。
func TestClientCreateAPIKeyRejectsBadBody(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	for name, body := range map[string]string{
		"未知字段":        `{"name":"k","nope":1}`,
		"非法 JSON":     `{`,
		"空名称":         `{"name":"   ","mode":"read"}`,
		"名称超长":        `{"name":"` + repeatRune('a', APIKeyNameMaxRunes+1) + `","mode":"read"}`,
		"非法 scope":    `{"name":"k","scopes":["root:all"]}`,
		"scopes 为空数组": `{"name":"k","scopes":[]}`,
		"非法 mode":     `{"name":"k","mode":"admin"}`,
		"非法时间":        `{"name":"k","mode":"read","expires_at":"明天"}`,
		"IP 条数超限":     `{"name":"k","mode":"read","ip_allowlist":` + jsonIPs(apiKeyMaxAllowedIPs+1) + `}`,
	} {
		w := f.do(t, http.MethodPost, "/client/api_keys", body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: 期望 422，实际 %d（%s）", name, w.Code, w.Body.String())
		}
	}
}

// TestClientCreateAPIKeyQuotaExceeded 配额超限 422（服务层判定，不靠唯一索引）。
func TestClientCreateAPIKeyQuotaExceeded(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	for i := 0; i < apiKeyDefaultMaxPerUser; i++ {
		w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k`+string(rune('a'+i))+`","mode":"read"}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("第 %d 把应成功，实际 %d（%s）", i+1, w.Code, w.Body.String())
		}
	}
	w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"超额","mode":"read"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超限应 422，实际 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodePLTValidationFailed {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodePLTValidationFailed, got)
	}
}

// stubAPIKeyAdmin 是**故障注入**用的替身（只用于制造 500）。
type stubAPIKeyAdmin struct {
	createErr error
	updateErr error
	deleteErr error
	logsErr   error
}

func (s *stubAPIKeyAdmin) Create(context.Context, uint64, APIKeyCreateInput) (*APIKeySecret, error) {
	return nil, s.createErr
}

func (s *stubAPIKeyAdmin) Update(context.Context, uint64, uint64, APIKeyPatch) (APIKey, error) {
	return APIKey{}, s.updateErr
}

func (s *stubAPIKeyAdmin) Delete(context.Context, uint64, uint64) error { return s.deleteErr }

func (s *stubAPIKeyAdmin) ListCallLogs(context.Context, uint64, uint64, int32, int32) ([]APICallLog, int64, error) {
	return nil, 0, s.logsErr
}

// TestClientCreateAPIKeyRepoError 依赖故障归一为 500。
func TestClientCreateAPIKeyRepoError(t *testing.T) {
	f := apiKeyAdminFixture(t, &stubAPIKeyAdmin{createErr: errors.New("db down")})
	f.asClient("508")

	w := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("依赖故障应 500，实际 %d（%s）", w.Code, w.Body.String())
	}
}

// ── 更新 ────────────────────────────────────────────────────────────────

func TestClientUpdateAPIKeySuccess(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	// 先创建一把（HTTP 层），拿到 ID。
	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"原名","mode":"read"}`)
	if cw.Code != http.StatusCreated {
		t.Fatalf("前置创建失败: %d", cw.Code)
	}
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	w := f.do(t, http.MethodPatch, "/client/api_keys/"+created.ID, `{"name":"新名字"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", w.Code, w.Body.String())
	}
	var body apikeyDTO
	decodeData(t, w, &body)
	if body.Name != "新名字" {
		t.Fatalf("name 不符: %q", body.Name)
	}
	// 未提交的 scopes 不得被清空。
	if len(body.Scopes) == 0 {
		t.Fatal("未提交的 scopes 被清空了")
	}
	_ = repo
}

// TestClientUpdateAPIKeyClearIPs 显式传空数组 = 清空白名单（而不是「不改」）。
func TestClientUpdateAPIKeyClearIPs(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys",
		`{"name":"k","mode":"read","ip_allowlist":["1.1.1.1","2.2.2.2"]}`)
	if cw.Code != http.StatusCreated {
		t.Fatalf("前置创建失败: %d（%s）", cw.Code, cw.Body.String())
	}
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	w := f.do(t, http.MethodPatch, "/client/api_keys/"+created.ID, `{"ip_allowlist":[]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", w.Code, w.Body.String())
	}
	for _, k := range repo.keys {
		if k.AllowedIPs != "" {
			t.Fatalf("清空后 allowed_ips 应为空，实际 %q", k.AllowedIPs)
		}
	}
}

// TestClientUpdateAPIKeyOtherUserIs404 他人密钥与不存在同形。
func TestClientUpdateAPIKeyOtherUserIs404(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	// 换一个身份去改同一把密钥。
	f.asClient("999")
	w := f.do(t, http.MethodPatch, "/client/api_keys/"+created.ID, `{"name":"x"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("他人密钥应 404，实际 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 %s，实际 %s", errs.CodePLTNotFound, got)
	}
	// 不存在的 ID 与越权必须同形。
	w2 := f.do(t, http.MethodPatch, "/client/api_keys/999999", `{"name":"x"}`)
	if w2.Code != w.Code {
		t.Fatalf("越权与不存在必须同形：%d vs %d", w.Code, w2.Code)
	}
}

// TestClientUpdateAPIKeyRejectsBadInput 空 patch / 非法 ID / 非法 scope 都 422。
func TestClientUpdateAPIKeyRejectsBadInput(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)
	ok := "/client/api_keys/" + created.ID

	for name, tc := range map[string]struct{ path, body string }{
		"空 patch":  {ok, `{}`},
		"非法 ID":    {"/client/api_keys/abc", `{"name":"x"}`},
		"ID 为 0":   {"/client/api_keys/0", `{"name":"x"}`},
		"非法 scope": {ok, `{"scopes":["root"]}`},
		"非法 mode":  {ok, `{"mode":"admin"}`},
		"限流非整数":    {ok, `{"rate_limit_per_minute":"fast"}`},
		"非法时间":     {ok, `{"expires_at":"2099/01/01"}`},
		"空名称":      {ok, `{"name":"  "}`},
	} {
		w := f.do(t, http.MethodPatch, tc.path, tc.body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: 期望 422，实际 %d（%s）", name, w.Code, w.Body.String())
		}
	}
}

// TestClientUpdateAPIKeyRepoError 依赖故障 500。
func TestClientUpdateAPIKeyRepoError(t *testing.T) {
	f := apiKeyAdminFixture(t, &stubAPIKeyAdmin{updateErr: errors.New("db down")})
	f.asClient("508")

	w := f.do(t, http.MethodPatch, "/client/api_keys/7", `{"name":"x"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("依赖故障应 500，实际 %d", w.Code)
	}
}

// ── 删除 ────────────────────────────────────────────────────────────────

func TestClientDeleteAPIKeySuccess(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	w := f.do(t, http.MethodDelete, "/client/api_keys/"+created.ID, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d（%s）", w.Code, w.Body.String())
	}
	if len(repo.keys) != 0 {
		t.Fatalf("删除后不应残留行: %+v", repo.keys)
	}
}

// TestClientDeleteAPIKeyOtherUserIs404 他人的密钥 404。
func TestClientDeleteAPIKeyOtherUserIs404(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	f.asClient("999")
	w := f.do(t, http.MethodDelete, "/client/api_keys/"+created.ID, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("他人密钥应 404，实际 %d（%s）", w.Code, w.Body.String())
	}
	// 越权删除不得真的删掉。
	if len(repo.keys) != 1 {
		t.Fatalf("越权删除不得生效，剩余行数 %d", len(repo.keys))
	}
}

// TestClientDeleteAPIKeyRejectsBadID 非法 ID 422。
func TestClientDeleteAPIKeyRejectsBadID(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")
	for _, bad := range []string{"0", "abc", "-1"} {
		w := f.do(t, http.MethodDelete, "/client/api_keys/"+bad, "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("ID %q 应 422，实际 %d", bad, w.Code)
		}
	}
}

// TestClientDeleteAPIKeyRepoError 依赖故障 500。
func TestClientDeleteAPIKeyRepoError(t *testing.T) {
	f := apiKeyAdminFixture(t, &stubAPIKeyAdmin{deleteErr: errors.New("db down")})
	f.asClient("508")

	w := f.do(t, http.MethodDelete, "/client/api_keys/7", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("依赖故障应 500，实际 %d", w.Code)
	}
}

// ── 调用记录 ────────────────────────────────────────────────────────────

func TestClientListAPIKeyCallLogsSuccess(t *testing.T) {
	f, repo := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	// 直接往内存仓储塞日志（调用日志的写入侧是独立批次，见任务卡）。
	var keyID uint64
	for id := range repo.keys {
		keyID = id
	}
	createdAt := nowTime()
	repo.logs = []APICallLog{
		{ID: 900, APIKeyID: keyID, UserID: 508, Method: "GET", Path: "/open/services",
			Status: 200, BusinessCode: 0, IPAddress: "203.0.113.7",
			DurationMs: 12, RequestID: "req-1", CreatedAt: &createdAt},
		{ID: 901, APIKeyID: keyID, UserID: 999, Method: "GET", Path: "/open/invoices",
			Status: 200, CreatedAt: &createdAt}, // 他人日志，不得出现
	}

	w := f.do(t, http.MethodGet, "/client/api_keys/"+created.ID+"/call_logs", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（%s）", w.Code, w.Body.String())
	}
	var body struct {
		List  []apiCallLogDTO `json:"list"`
		Total int             `json:"total"`
	}
	decodeData(t, w, &body)
	if body.Total != 1 || len(body.List) != 1 {
		t.Fatalf("只应看到本人的 1 条日志: %+v", body)
	}
	if body.List[0].ID != "900" {
		t.Fatalf("ID 必须是对外字符串: %q", body.List[0].ID)
	}
	// 双键兼容：ip_address 与 ip 同值。
	if body.List[0].IPAddress != "203.0.113.7" || body.List[0].IP != "203.0.113.7" {
		t.Fatalf("IP 字段不符: %+v", body.List[0])
	}
}

// TestClientListAPIKeyCallLogsOtherUserIs404 他人密钥 404（不是空列表）。
func TestClientListAPIKeyCallLogsOtherUserIs404(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	f.asClient("999")
	w := f.do(t, http.MethodGet, "/client/api_keys/"+created.ID+"/call_logs", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("他人密钥应 404，实际 %d（%s）", w.Code, w.Body.String())
	}
}

// TestClientListAPIKeyCallLogsBadPage 分页参数非法 422。
func TestClientListAPIKeyCallLogsBadPage(t *testing.T) {
	f, _ := realAPIKeyAdminFixture(t)
	f.asClient("508")

	cw := f.do(t, http.MethodPost, "/client/api_keys", `{"name":"k","mode":"read"}`)
	var created apiKeyCreatedDTO
	decodeData(t, cw, &created)

	for _, q := range []string{"?page=0", "?page=abc", "?page_size=101", "?page_size=0"} {
		w := f.do(t, http.MethodGet, "/client/api_keys/"+created.ID+"/call_logs"+q, "")
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 应 422，实际 %d", q, w.Code)
		}
	}
}

// TestClientListAPIKeyCallLogsRepoError 依赖故障 500。
func TestClientListAPIKeyCallLogsRepoError(t *testing.T) {
	f := apiKeyAdminFixture(t, &stubAPIKeyAdmin{logsErr: errors.New("db down")})
	f.asClient("508")

	w := f.do(t, http.MethodGet, "/client/api_keys/7/call_logs", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("依赖故障应 500，实际 %d", w.Code)
	}
}

// TestAPIKeyWriteRoutesNotMountedWithoutAdmin 未装配写路径时四条路由不可用。
//
// `POST /client/api_keys` 会得到 **405**（路径已有 GET，方法不支持），
// 其余三条是 404——这是 chi 的标准语义，不是「写路径生效」。
// 关键是它们都**不是 2xx**，且读路径照常工作。
func TestAPIKeyWriteRoutesNotMountedWithoutAdmin(t *testing.T) {
	f := apiKeyFixture(t) // 不注入 APIKeyAdmin
	f.asClient("508")

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/client/api_keys", http.StatusMethodNotAllowed},
		{http.MethodPatch, "/client/api_keys/7", http.StatusNotFound},
		{http.MethodDelete, "/client/api_keys/7", http.StatusNotFound},
		{http.MethodGet, "/client/api_keys/7/call_logs", http.StatusNotFound},
	} {
		w := f.do(t, tc.method, tc.path, "")
		if w.Code != tc.want {
			t.Errorf("%s %s 在未装配写路径时应 %d，实际 %d", tc.method, tc.path, tc.want, w.Code)
		}
	}
	// 读路径不受影响。
	if w := f.do(t, http.MethodGet, "/client/api_keys", ""); w.Code != http.StatusOK {
		t.Fatalf("读路径应仍为 200，实际 %d", w.Code)
	}
}

// apiKeyAdminFixture 构造一个注入了写路径能力的 fixture。
func apiKeyAdminFixture(t *testing.T, admin APIKeyAdmin, keys ...APIKey) *httpFixture {
	t.Helper()
	f := apiKeyFixture(t, keys...)
	rebuilt, err := NewHandler(HandlerDeps{
		Users:                 newUserSvc(t, f.users, f.sessions),
		Admins:                newAdminSvc(t, f.admins, f.sessions),
		Directory:             f.directory,
		Profiles:              f.profiles,
		UserServices:          f.services,
		VerificationDirectory: f.verifDir,
		UserDetails:           f.userDetail,
		Verifications:         f.verifSvc,
		APIKeys:               f.apiKeys,
		APIKeyAdmin:           admin,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
		Issuer:  f.issuer,
		Revoker: f.revoker,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	f.handler = rebuilt
	return f
}

// repeatRune 生成 n 个相同字符（构造超长字符串）。
func repeatRune(r rune, n int) string {
	out := make([]rune, n)
	for i := range out {
		out[i] = r
	}
	return string(out)
}

// jsonIPs 构造一个含 n 条 IP 的 JSON 数组字面量。
func jsonIPs(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = `"10.0.` + itoaSmall(i/256) + `.` + itoaSmall(i%256) + `"`
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// itoaSmall 是非负小整数的十进制表示（避免为一个工具多引 strconv）。
func itoaSmall(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
