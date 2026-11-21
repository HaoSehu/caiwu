package settings

// 领域层与 HTTP 层测试：成功 / 401 / 403 / 404 / 422 / 500。
//
// # 用什么驱动
//
// 全部用**内存替身**（fakeRepo / fakeCipher / fakeAudit），不碰数据库：
// 本包判断的核心是「键过滤顺序、脱敏、分组存在性、校验规则」，
// 这类逻辑的失效模式是**分支漏了或顺序错了**，与 SQL 无关
// （SQL 由 `cmd/adapter/settings_test.go` 的 sqlmock 用例单独钉死）。
//
// # 必须钉死的几件事
//
//  1. **敏感项明文永不出现在响应里**：列表的 `value` 为 null、预览只有 `******`；
//  2. **批量接口拒绝非空敏感值**（422），空敏感值表示保留旧值（被丢弃）；
//  3. **secrets 端点只接受敏感键**（非敏感键 404），值必须加密后才落库；
//  4. **未知分组且无行 → 404**；已知分组无行 → 200 + 默认值；
//  5. **插件托管的组不可写**（409）且其键不出现在列表里；
//  6. **automation / log_archive 的附加校验**能挡住会让任务永不触发的非法值；
//  7. **身份只来自 claims**：缺 claims 401、client 令牌 403、sub 非数字 403；
//  8. **内部错误原文不外泄**：500 响应的 body 里不得出现仓储错误原文。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

var testNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

const testAdminID = "42"

// errRepoDown 是所有「依赖故障」用例共用的仓储错误。
//
// 断言点不只是「返回 500」，还包括「响应体不得出现它的原文」：
// 内部错误只进日志，不回给客户端。
var errRepoDown = errors.New("db down: SELECT ... 连接被重置")

// fakeRepo 是 Repository 的内存替身。
type fakeRepo struct {
	// groups 是「分组 → 键 → 值」。map 顺序无关：域层不依赖行顺序，
	// 视图顺序由 BuildGroupView 决定（默认值先、其余按列表顺序）。
	groups map[string]map[string]string
	// order 记录每个分组的键顺序（模拟 SQL 的 ORDER BY item_key）。
	order map[string][]string

	// 故障注入
	listErr   error
	upsertErr error
	oneErr    error

	// 记录调用
	upsertGroupCalls []map[string]string
	upsertGroupNames []string
	upsertOneCalls   []struct{ Group, Key, Value string }
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{groups: map[string]map[string]string{}, order: map[string][]string{}}
}

// seed 写入一组初始行（保持插入顺序作为「SQL 排序结果」）。
func (f *fakeRepo) seed(group string, kv ...[2]string) *fakeRepo {
	if _, ok := f.groups[group]; !ok {
		f.groups[group] = map[string]string{}
	}
	for _, pair := range kv {
		if _, exists := f.groups[group][pair[0]]; !exists {
			f.order[group] = append(f.order[group], pair[0])
		}
		f.groups[group][pair[0]] = pair[1]
	}
	return f
}

func (f *fakeRepo) ListByGroup(_ context.Context, group string) ([]Row, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	values, ok := f.groups[group]
	if !ok {
		return []Row{}, nil
	}
	rows := make([]Row, 0, len(values))
	for _, key := range f.order[group] {
		rows = append(rows, Row{Key: key, Value: values[key], Exists: true})
	}
	return rows, nil
}

func (f *fakeRepo) UpsertGroup(_ context.Context, group string, values map[string]string) error {
	if f.upsertErr != nil {
		return f.upsertErr
	}
	f.upsertGroupCalls = append(f.upsertGroupCalls, values)
	f.upsertGroupNames = append(f.upsertGroupNames, group)
	f.seed(group, flattenValues(values)...)
	return nil
}

func (f *fakeRepo) UpsertOne(_ context.Context, group, key, value string) error {
	if f.oneErr != nil {
		return f.oneErr
	}
	f.upsertOneCalls = append(f.upsertOneCalls, struct{ Group, Key, Value string }{group, key, value})
	f.seed(group, [2]string{key, value})
	return nil
}

// flattenValues 把 map 转成稳定顺序的键值对（避免 map 遍历顺序影响断言）。
func flattenValues(m map[string]string) [][2]string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]string{k, m[k]})
	}
	return out
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// fakeCipher 是 SecretCipher 的替身（前缀 + 原文，便于断言「确实加密过」）。
type fakeCipher struct {
	err error
}

func (f *fakeCipher) Encrypt(plaintext string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return "enc:sealed(" + plaintext + ")", nil
}

// fakeAudit 是 AuditWriter 的替身。
type fakeAudit struct {
	err     error
	records []*ChangeAudit
}

func (f *fakeAudit) RecordSettingsChange(_ context.Context, ev *ChangeAudit) error {
	if f.err != nil {
		return f.err
	}
	f.records = append(f.records, ev)
	return nil
}

// newTestService 构造用例服务（默认 fake 加密器）。
func newTestService(t *testing.T, repo Repository, cipher SecretCipher, auditor AuditWriter) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{Repo: repo, Cipher: cipher, Audit: auditor, Clock: func() time.Time { return testNow }})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// adminClaims 返回固定管理端身份访问器。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: testAdminID, Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端令牌访问器。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// newSettingsRouter 构造只含本域路由的 router。
func newSettingsRouter(t *testing.T, repo Repository, cipher SecretCipher, auditor AuditWriter,
	claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{Service: newTestService(t, repo, cipher, auditor), ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	return r
}

// doSettings 执行一次请求（body 可为空串）。
func doSettings(t *testing.T, r chi.Router, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeEnvelope 解析成功信封。
func decodeEnvelope(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// mustMap 做 map 断言（失败即测试失败）。
func mustMap(t *testing.T, v any, what string) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s 不是对象（实际 %T）", what, v)
	}
	return m
}

// mustSlice 做数组断言。
func mustSlice(t *testing.T, v any, what string) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("%s 不是数组（实际 %T）", what, v)
	}
	return s
}

// dataOf 取信封的 data 对象。
func dataOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	return mustMap(t, decodeEnvelope(t, rec.Body.Bytes())["data"], "data")
}

// findItem 按 key 找条目。
func findItem(t *testing.T, view map[string]any, key string) map[string]any {
	t.Helper()
	for _, raw := range mustSlice(t, view["items"], "items") {
		item := mustMap(t, raw, "item")
		if item["key"] == key {
			return item
		}
	}
	t.Fatalf("条目 %q 不存在", key)
	return nil
}

// ─────────────────────────────────────────────────────────────
// 身份：401 / 403
// ─────────────────────────────────────────────────────────────

// TestSettingsRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestSettingsRequiresAdminClaims(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})

	// 缺 claims
	h, err := NewHandler(Deps{
		Service: newTestService(t, repo, &fakeCipher{}, nil),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return nil, false
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdmin(r)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin/settings?group=account_policy", ""},
		{http.MethodPut, "/admin/settings", `{"group":"account_policy","values":{"require_phone":"0"}}`},
		{http.MethodPut, "/admin/settings/account_policy/secrets/sms_secret_key", `{"value":"s"}`},
	} {
		if rec := doSettings(t, r, c.method, c.path, c.body); rec.Code != http.StatusUnauthorized {
			t.Errorf("缺 claims 的 %s %s 应 401，实际 %d", c.method, c.path, rec.Code)
		}
	}

	// client 令牌
	r2 := newSettingsRouter(t, repo, &fakeCipher{}, nil, clientClaims())
	cases := []struct{ method, path, body string }{
		{http.MethodGet, "/admin/settings?group=account_policy", ""},
		{http.MethodPut, "/admin/settings", `{"group":"account_policy","values":{"require_phone":"0"}}`},
		{http.MethodPut, "/admin/settings/account_policy/secrets/sms_secret_key", `{"value":"s"}`},
	}
	for _, c := range cases {
		if rec := doSettings(t, r2, c.method, c.path, c.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s 用 client 令牌应 403，实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// TestSettingsRejectsNonNumericSubject 令牌主体不是正整数 → 403（写端点）。
//
// 读端点不需要主体 ID，因此不受影响；写端点必须能记到审计里「谁改的」。
func TestSettingsRejectsNonNumericSubject(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})
	badClaims := func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "admin-root", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, badClaims)

	if rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=account_policy", ""); rec.Code != http.StatusOK {
		t.Errorf("读端点不需要主体 ID，应 200，实际 %d", rec.Code)
	}
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{"require_phone":"0"}}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("主体不可解析的写请求应 403，实际 %d", rec.Code)
	}
	// 零主体同样是 403（0 代表 system，不能拿来做管理员操作）
	zeroClaims := func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "0", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
	r2 := newSettingsRouter(t, repo, &fakeCipher{}, nil, zeroClaims)
	rec = doSettings(t, r2, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{"require_phone":"0"}}`)
	if rec.Code != http.StatusForbidden {
		t.Errorf("主体为 0 的写请求应 403，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 读：成功 / 404 / 422 / 500
// ─────────────────────────────────────────────────────────────

// TestListMaskesSensitiveValues 敏感项的明文永不出现在响应里。
func TestListMaskesSensitiveValues(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem,
		[2]string{"site_name", "创欧云"},
		[2]string{"sms_secret_key", "enc:top-secret"},
		[2]string{"sms_access_key", ""},
	)
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=system", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 整个响应体不得出现明文（含密文原文）
	if strings.Contains(rec.Body.String(), "top-secret") {
		t.Errorf("响应体包含敏感值明文/密文：%s", rec.Body.String())
	}
	view := dataOf(t, rec)
	if view["group"] != "system" {
		t.Errorf("group 错误: %v", view["group"])
	}

	secret := findItem(t, view, "sms_secret_key")
	if secret["secret"] != true {
		t.Errorf("敏感项 secret 应为 true: %+v", secret)
	}
	if secret["value"] != nil {
		t.Errorf("敏感项 value 必须为 null，实际 %v", secret["value"])
	}
	if secret["configured"] != true {
		t.Errorf("有值的敏感项 configured 应为 true: %+v", secret)
	}
	if secret["value_preview"] != "******" {
		t.Errorf("敏感项预览应为 ******，实际 %v", secret["value_preview"])
	}

	empty := findItem(t, view, "sms_access_key")
	if empty["configured"] != false {
		t.Errorf("空值敏感项 configured 应为 false: %+v", empty)
	}
	if empty["value_preview"] != "" {
		t.Errorf("空值敏感项预览应为空串，实际 %v", empty["value_preview"])
	}

	plain := findItem(t, view, "site_name")
	if plain["value"] != "创欧云" || plain["secret"] != false {
		t.Errorf("非敏感项应回明文: %+v", plain)
	}
}

// TestListKnownGroupWithoutRowsReturnsDefaults 已知分组无行 → 200 + 默认值。
func TestListKnownGroupWithoutRowsReturnsDefaults(t *testing.T) {
	r := newSettingsRouter(t, newFakeRepo(), &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=log_archive", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	view := dataOf(t, rec)
	item := findItem(t, view, "retention_days")
	if item["value"] != "30" {
		t.Errorf("默认值应为 30，实际 %v", item["value"])
	}
	if item["configured"] != false {
		t.Errorf("默认值不应标记为已配置: %+v", item)
	}
}

// TestListUnknownGroupWithoutRowsIs404 未知分组且无行 → 404。
func TestListUnknownGroupWithoutRowsIs404(t *testing.T) {
	r := newSettingsRouter(t, newFakeRepo(), &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=no_such_group", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "PLT_NOT_FOUND") {
		t.Errorf("错误码应为 PLT_NOT_FOUND: %s", rec.Body.String())
	}
}

// TestListUnknownGroupWithRowsIsOK 未知分组但库里有行 → 200（历史分组）。
func TestListUnknownGroupWithRowsIsOK(t *testing.T) {
	repo := newFakeRepo().seed("legacy_group", [2]string{"legacy_key", "v"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=legacy_group", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	item := findItem(t, dataOf(t, rec), "legacy_key")
	if item["value"] != "v" {
		t.Errorf("历史分组的值应回显: %+v", item)
	}
}

// TestListMissingGroupIs422 group 缺失 → 422（不是空列表）。
func TestListMissingGroupIs422(t *testing.T) {
	r := newSettingsRouter(t, newFakeRepo(), &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodGet, "/admin/settings", "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "PLT_VALIDATION_FAILED") {
		t.Errorf("错误码应为 PLT_VALIDATION_FAILED: %s", rec.Body.String())
	}
}

// TestListRejectsInvalidGroupName 分组名非法 → 422。
func TestListRejectsInvalidGroupName(t *testing.T) {
	r := newSettingsRouter(t, newFakeRepo(), &fakeCipher{}, nil, adminClaims())
	for _, group := range []string{"System", "1abc", "bad-group", "a%20b"} {
		rec := doSettings(t, r, http.MethodGet, "/admin/settings?group="+group, "")
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("group=%q 应 422，实际 %d", group, rec.Code)
		}
	}
}

// TestListRepoFailureIs500 仓储故障 → 500，且原文不外泄。
func TestListRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"a", "b"})
	repo.listErr = errRepoDown
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodGet, "/admin/settings?group=system", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "连接被重置") || strings.Contains(rec.Body.String(), "SELECT") {
		t.Errorf("内部错误原文不得外泄: %s", rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 批量更新：成功 / 404 / 409 / 422 / 500
// ─────────────────────────────────────────────────────────────

// TestUpdateWritesValuesAndAudits 成功保存 → 回读视图 + 审计只含键名。
func TestUpdateWritesValuesAndAudits(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})
	auditor := &fakeAudit{}
	r := newSettingsRouter(t, repo, &fakeCipher{}, auditor, adminClaims())

	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{"require_phone":"0","require_email":true}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	view := dataOf(t, rec)
	if findItem(t, view, "require_phone")["value"] != "0" {
		t.Errorf("保存后应回新值: %+v", view)
	}
	if findItem(t, view, "require_email")["value"] != "1" {
		t.Errorf("布尔 true 应归一成 \"1\": %+v", view)
	}

	if len(auditor.records) != 1 {
		t.Fatalf("应写 1 条审计，实际 %d", len(auditor.records))
	}
	ev := auditor.records[0]
	if ev.ActorID != 42 || ev.Group != GroupAccountPolicy || ev.Action != ActionUpdate {
		t.Errorf("审计字段错误: %+v", ev)
	}
	if strings.Join(ev.ChangedKeys, ",") != "require_email,require_phone" {
		t.Errorf("审计键名应排序且完整，实际 %v", ev.ChangedKeys)
	}
	if !ev.At.Equal(testNow) {
		t.Errorf("审计时刻应取服务端时钟，实际 %v", ev.At)
	}
}

// TestUpdateEmptyValuesKeepsRows 空 values → 200，但不写库、不写审计。
func TestUpdateEmptyValuesKeepsRows(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})
	auditor := &fakeAudit{}
	r := newSettingsRouter(t, repo, &fakeCipher{}, auditor, adminClaims())

	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertGroupCalls) != 0 {
		t.Errorf("空 values 不应触达仓储: %v", repo.upsertGroupCalls)
	}
	if len(auditor.records) != 0 {
		t.Errorf("空 values 不应写审计: %+v", auditor.records)
	}
}

// TestUpdateUnknownGroupIs404 未知分组且无行 → 404（写入面收口）。
func TestUpdateUnknownGroupIs404(t *testing.T) {
	repo := newFakeRepo()
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"no_such_group","values":{"a":"b"}}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertGroupCalls) != 0 {
		t.Error("404 时不得写库")
	}
}

// TestUpdatePluginOwnedGroupIs409 插件托管的组不可写。
func TestUpdatePluginOwnedGroupIs409(t *testing.T) {
	repo := newFakeRepo().seed(GroupMessageLimit, [2]string{"daily_limit", "100"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"message_limit","values":{"daily_limit":"200"}}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "IDN_CONFLICT") {
		t.Errorf("错误码应为 IDN_CONFLICT: %s", rec.Body.String())
	}
	if len(repo.upsertGroupCalls) != 0 {
		t.Error("409 时不得写库")
	}
}

// TestUpdateRejectsPlaintextSecret 批量接口收到非空敏感值 → 422。
func TestUpdateRejectsPlaintextSecret(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"system","values":{"sms_secret_key":"plaintext"}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertGroupCalls) != 0 {
		t.Error("422 时不得写库（否则明文落库）")
	}
}

// TestUpdateEmptySecretIsDropped 空串敏感值 → 丢弃（保留旧值），其余键照写。
func TestUpdateEmptySecretIsDropped(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem,
		[2]string{"sms_secret_key", "enc:keep-me"},
		[2]string{"site_name", "旧名"},
	)
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"system","values":{"sms_secret_key":"","site_name":"新名"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertGroupCalls) != 1 {
		t.Fatalf("应只有 1 次写库，实际 %d", len(repo.upsertGroupCalls))
	}
	written := repo.upsertGroupCalls[0]
	if _, present := written["sms_secret_key"]; present {
		t.Error("空敏感值必须被丢弃，不能覆盖旧密文")
	}
	if written["site_name"] != "新名" {
		t.Errorf("非敏感键应照写，实际 %v", written)
	}
	// 旧密文仍在
	if repo.groups[GroupSystem]["sms_secret_key"] != "enc:keep-me" {
		t.Errorf("旧密文被覆盖: %v", repo.groups[GroupSystem]["sms_secret_key"])
	}
}

// TestUpdateDropsPluginKeys 插件接管的键被静默跳过（不报错）。
func TestUpdateDropsPluginKeys(t *testing.T) {
	repo := newFakeRepo().seed(GroupNotification, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"notification","values":{"email_host":"smtp.evil","sms_sign_name":"签名","site_name":"y"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	written := repo.upsertGroupCalls[0]
	if _, present := written["email_host"]; present {
		t.Error("插件接管的键必须被跳过")
	}
	if written["site_name"] != "y" {
		t.Errorf("普通键应照写，实际 %v", written)
	}
}

// TestUpdateRejectsNonScalarValue 数组/对象/null → 422。
func TestUpdateRejectsNonScalarValue(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	for _, body := range []string{
		`{"group":"system","values":{"site_name":null}}`,
		`{"group":"system","values":{"site_name":["a"]}}`,
		`{"group":"system","values":{"site_name":{"a":1}}}`,
	} {
		rec := doSettings(t, r, http.MethodPut, "/admin/settings", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s 应 422，实际 %d", body, rec.Code)
		}
	}
}

// TestUpdateRejectsBadKeyName 非法键名 → 422。
func TestUpdateRejectsBadKeyName(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"system","values":{"Bad-Key":"v"}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateMissingValuesIs422 values 缺失 → 422。
func TestUpdateMissingValuesIs422(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings", `{"group":"system"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateRejectsAutomationBadSchedule 非法调度组合 → 422（否则任务永不触发）。
func TestUpdateRejectsAutomationBadSchedule(t *testing.T) {
	repo := newFakeRepo() // automation 无行：走默认值
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	bad := []string{
		// 周期不在闭集
		`{"group":"automation","values":{"service_lifecycle_schedule_mode":"every_minute"}}`,
		// hourly 但分钟不在 00/15/30/45
		`{"group":"automation","values":{"service_lifecycle_schedule_mode":"hourly","service_lifecycle_schedule_time":"00:05:00"}}`,
		// daily 但秒不是 00
		`{"group":"automation","values":{"ticket_auto_close_schedule_mode":"daily","ticket_auto_close_schedule_time":"08:15:30"}}`,
		// 整数字段越界
		`{"group":"automation","values":{"ticket_auto_close_after_hours":"0"}}`,
		// 逾期提醒列表含非整数
		`{"group":"automation","values":{"invoice_overdue_reminder_days":"1,x,5"}}`,
	}
	for _, body := range bad {
		rec := doSettings(t, r, http.MethodPut, "/admin/settings", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s 应 422，实际 %d：%s", body, rec.Code, rec.Body.String())
		}
	}
}

// TestUpdateAcceptsAutomationValidSchedule 合法的周期与时间组合应通过。
func TestUpdateAcceptsAutomationValidSchedule(t *testing.T) {
	repo := newFakeRepo()
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"automation","values":{"billing_maintenance_schedule_mode":"daily","billing_maintenance_schedule_time":"03:45:00","expire_terminate_after_days":14}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateOnlyModeKeepsCurrentTime 只改周期时，用当前时间验证新周期。
//
// 典型场景：库里时间是 `00:05:00`（历史脏值），把周期从 every_hour 之外的
// 值改成 hourly 时必须报错——否则会存下「永不触发」的组合。
func TestUpdateOnlyModeKeepsCurrentTime(t *testing.T) {
	repo := newFakeRepo().seed(GroupAutomation,
		[2]string{"order_cleanup_schedule_time", "00:05:00"},
		[2]string{"order_cleanup_schedule_mode", "every_fifteen_minutes"},
	)
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"automation","values":{"order_cleanup_schedule_mode":"hourly"}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422（当前时间不合法），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateLogArchiveRejectsUnknownKey 多余键 → 422（闭集）。
func TestUpdateLogArchiveRejectsUnknownKey(t *testing.T) {
	repo := newFakeRepo()
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"log_archive","values":{"unknown_key":"1"}}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateLogArchiveRejectsRelativePath 相对路径 / 含 .. → 422。
func TestUpdateLogArchiveRejectsRelativePath(t *testing.T) {
	repo := newFakeRepo()
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	for _, path := range []string{"usr/bin/pt-archiver", "/usr/../bin/x", "C:tools\\x", ""} {
		body := `{"group":"log_archive","values":{"pt_archiver_binary":` + jsonQuote(path) + `}}`
		rec := doSettings(t, r, http.MethodPut, "/admin/settings", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("path=%q 应 422，实际 %d", path, rec.Code)
		}
	}
}

// TestUpdateLogArchiveAcceptsWindowsPath Windows 盘符路径应被接受。
func TestUpdateLogArchiveAcceptsWindowsPath(t *testing.T) {
	repo := newFakeRepo()
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"log_archive","values":{"pt_archiver_binary":"C:\\tools\\pt-archiver.exe"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateRepoFailureIs500 仓储故障 → 500，原文不外泄。
func TestUpdateRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})
	repo.upsertErr = errRepoDown
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{"require_phone":"0"}}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "连接被重置") {
		t.Errorf("内部错误原文不得外泄: %s", rec.Body.String())
	}
}

// TestUpdateAuditFailureDoesNotBreakSave 审计失败不影响保存（旁路语义）。
func TestUpdateAuditFailureDoesNotBreakSave(t *testing.T) {
	repo := newFakeRepo().seed(GroupAccountPolicy, [2]string{"require_phone", "1"})
	auditor := &fakeAudit{err: errors.New("audit down")}
	r := newSettingsRouter(t, repo, &fakeCipher{}, auditor, adminClaims())
	rec := doSettings(t, r, http.MethodPut, "/admin/settings",
		`{"group":"account_policy","values":{"require_phone":"0"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("审计失败不应影响保存，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if repo.groups[GroupAccountPolicy]["require_phone"] != "0" {
		t.Error("保存应已生效")
	}
}

// ─────────────────────────────────────────────────────────────
// 敏感项：成功 / 404 / 422 / 500
// ─────────────────────────────────────────────────────────────

// TestUpdateSecretEncryptsAndHidesValue 成功写入 → 204，库里是密文，审计有记录。
func TestUpdateSecretEncryptsAndHidesValue(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	auditor := &fakeAudit{}
	r := newSettingsRouter(t, repo, &fakeCipher{}, auditor, adminClaims())

	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/system/secrets/sms_secret_key", `{"value":"my-real-secret"}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 不得有响应体: %s", rec.Body.String())
	}
	stored := repo.groups[GroupSystem]["sms_secret_key"]
	if stored == "my-real-secret" {
		t.Fatal("明文不得落库")
	}
	if !strings.HasPrefix(stored, "enc:") {
		t.Errorf("落库值应为密文，实际 %q", stored)
	}
	if len(auditor.records) != 1 || auditor.records[0].Action != ActionSecretUpdate {
		t.Errorf("应写 1 条 secret 审计: %+v", auditor.records)
	}
	if strings.Join(auditor.records[0].ChangedKeys, ",") != "sms_secret_key" {
		t.Errorf("审计键名错误: %v", auditor.records[0].ChangedKeys)
	}
}

// TestUpdateSecretRejectsNonSensitiveKey 非敏感键 → 404（不是后门）。
func TestUpdateSecretRejectsNonSensitiveKey(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())

	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/system/secrets/site_name", `{"value":"hijack"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertOneCalls) != 0 {
		t.Error("404 时不得写库")
	}
}

// TestUpdateSecretRejectsEmptyValue 空值 → 422（没有「保留旧值」语义）。
func TestUpdateSecretRejectsEmptyValue(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	for _, body := range []string{`{"value":""}`, `{"value":"   "}`, `{}`} {
		rec := doSettings(t, r, http.MethodPut, "/admin/settings/system/secrets/sms_secret_key", body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("body=%s 应 422，实际 %d", body, rec.Code)
		}
	}
}

// TestUpdateSecretRejectsTooLongValue 超长值 → 422（契约 maxLength 4096）。
func TestUpdateSecretRejectsTooLongValue(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	long := strings.Repeat("x", MaxSecretLen+1)
	rec := doSettings(t, r, http.MethodPut, "/admin/settings/system/secrets/sms_secret_key",
		`{"value":`+jsonQuote(long)+`}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
}

// TestUpdateSecretEncryptFailureIs500 加密失败 → 500，且不落明文。
func TestUpdateSecretEncryptFailureIs500(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	cipher := &fakeCipher{err: errors.New("aes: key broken")}
	r := newSettingsRouter(t, repo, cipher, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/system/secrets/sms_secret_key", `{"value":"plaintext"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "key broken") {
		t.Errorf("加密器错误原文不得外泄: %s", rec.Body.String())
	}
	if _, present := repo.groups[GroupSystem]["sms_secret_key"]; present {
		t.Error("加密失败时不得写库")
	}
}

// TestUpdateSecretRepoFailureIs500 落库故障 → 500，原文不外泄。
func TestUpdateSecretRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	repo.oneErr = errRepoDown
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/system/secrets/sms_secret_key", `{"value":"secret"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "连接被重置") {
		t.Errorf("内部错误原文不得外泄: %s", rec.Body.String())
	}
}

// TestUpdateSecretPluginOwnedGroupIs409 插件托管的组不可写敏感项。
func TestUpdateSecretPluginOwnedGroupIs409(t *testing.T) {
	repo := newFakeRepo().seed(GroupMessageLimit, [2]string{"daily_limit", "100"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	// message_limit 不是敏感键所在的组，但路径上仍应先命中 409：
	// 用一个敏感键走它，验证「分组可写性」优先于「键是否敏感」。
	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/message_limit/secrets/sms_secret_key", `{"value":"v"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if len(repo.upsertOneCalls) != 0 {
		t.Error("409 时不得写库")
	}
}

// TestUpdateSecretBadKeyNameIs422 非法键名 → 422（先于 404 判定）。
func TestUpdateSecretBadKeyNameIs422(t *testing.T) {
	repo := newFakeRepo().seed(GroupSystem, [2]string{"site_name", "x"})
	r := newSettingsRouter(t, repo, &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/system/secrets/Bad-Key", `{"value":"v"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateSecretUnknownGroupIs404 未知分组 → 404。
func TestUpdateSecretUnknownGroupIs404(t *testing.T) {
	r := newSettingsRouter(t, newFakeRepo(), &fakeCipher{}, nil, adminClaims())
	rec := doSettings(t, r, http.MethodPut,
		"/admin/settings/no_such_group/secrets/sms_secret_key", `{"value":"v"}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 构造器 fail-closed
// ─────────────────────────────────────────────────────────────

// TestConstructorsFailClosed 依赖为 nil 时构造必须失败。
func TestConstructorsFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{Cipher: &fakeCipher{}}); err == nil {
		t.Error("缺 Repository 应构造失败")
	}
	if _, err := NewService(ServiceDeps{Repo: newFakeRepo()}); err == nil {
		t.Error("缺 SecretCipher 应构造失败")
	}
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Error("缺 Service 应构造失败")
	}
	if _, err := NewHandler(Deps{Service: newTestService(t, newFakeRepo(), &fakeCipher{}, nil)}); err == nil {
		t.Error("缺 ClaimsFrom 应构造失败")
	}
}

// ─────────────────────────────────────────────────────────────
// 纯函数
// ─────────────────────────────────────────────────────────────

// TestNormalizeValue 值归一化：布尔/整数/浮点/拒绝非标量。
func TestNormalizeValue(t *testing.T) {
	ok := []struct {
		in   any
		want string
	}{
		{"abc", "abc"},
		{true, "1"},
		{false, "0"},
		{float64(42), "42"},
		{float64(1.5), "1.5"},
		{int(7), "7"},
		{int64(9), "9"},
	}
	for _, c := range ok {
		got, err := NormalizeValue(c.in)
		if err != nil || got != c.want {
			t.Errorf("NormalizeValue(%v) = %q, %v；期望 %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []any{nil, []any{"a"}, map[string]any{"a": 1}} {
		if _, err := NormalizeValue(bad); err == nil {
			t.Errorf("NormalizeValue(%v) 应报错", bad)
		}
	}
}

// TestBuildGroupViewHidesPluginAndTemplateKeys 插件键与模板正文键不展示。
func TestBuildGroupViewHidesPluginAndTemplateKeys(t *testing.T) {
	rows := []Row{
		{Key: "email_host", Value: "smtp", Exists: true},                   // 插件键
		{Key: "email_template_content_welcome", Value: "hi", Exists: true}, // 模板正文键
		{Key: "email_from_name", Value: "平台", Exists: true},                // 插件键
		{Key: "site_name", Value: "创欧云", Exists: true},                     // 普通键
	}
	view := BuildGroupView(GroupNotification, rows)
	for _, hidden := range []string{"email_host", "email_template_content_welcome", "email_from_name"} {
		for _, item := range view.Items {
			if item.Key == hidden {
				t.Errorf("%q 不应出现在设置列表里", hidden)
			}
		}
	}
	found := false
	for _, item := range view.Items {
		if item.Key == "site_name" {
			found = true
		}
	}
	if !found {
		t.Error("普通键应出现")
	}
}

// TestIsPluginSettingKey 与旧系统的插件键词表一致。
func TestIsPluginSettingKey(t *testing.T) {
	cases := []struct {
		group, key string
		want       bool
	}{
		{GroupSystem, "captcha_enabled", true},
		{"payment", "alipay_private_key", true},
		{GroupNotification, "sms_secret_key", true},
		{"verification", "retry_fee", true},
		{GroupSystem, "site_name", false},
		{GroupBasic, "captcha_enabled", false},
	}
	for _, c := range cases {
		if got := IsPluginSettingKey(c.group, c.key); got != c.want {
			t.Errorf("IsPluginSettingKey(%q,%q) = %v，期望 %v", c.group, c.key, got, c.want)
		}
	}
}

// TestIsSensitiveKey 敏感词表与旧系统一致。
func TestIsSensitiveKey(t *testing.T) {
	for _, key := range []string{
		"verification_key", "email_password", "sms_access_key", "sms_secret_key",
		"geetest_captcha_key", "alipay_private_key", "alipay_public_key",
	} {
		if !IsSensitiveKey(key) {
			t.Errorf("%q 应被判定为敏感键", key)
		}
	}
	for _, key := range []string{"site_name", "sms_sign_name", "reward_rate"} {
		if IsSensitiveKey(key) {
			t.Errorf("%q 不应是敏感键", key)
		}
	}
}

// TestParseBoolValue 布尔解析口径。
func TestParseBoolValue(t *testing.T) {
	for _, v := range []string{"1", "true", "TRUE", "on", "yes", " 1 "} {
		if !ParseBoolValue(v) {
			t.Errorf("%q 应解析为 true", v)
		}
	}
	for _, v := range []string{"0", "false", "", "no", "abc"} {
		if ParseBoolValue(v) {
			t.Errorf("%q 应解析为 false", v)
		}
	}
}

// jsonQuote 把字符串转成 JSON 字面量（测试里拼请求体用）。
func jsonQuote(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// 编译期断言：内存替身确实实现了契约。
var (
	_ Repository   = (*fakeRepo)(nil)
	_ SecretCipher = (*fakeCipher)(nil)
	_ AuditWriter  = (*fakeAudit)(nil)
)

// 确保 errs 包在本文件被引用（帮助错误码断言时的可读性）。
var _ = errs.CodePLTValidationFailed
