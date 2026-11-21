package plugin

// 领域层单测：模型不变量、状态映射、配置分区与失败路径。
//
// 不连数据库：仓储用内存替身，服务层用可控时钟。
// 这里要钉死的是「无需数据库也应该正确」的规则——它们一旦错，
// 仓储测试再全也发现不了（例如把 unknown 状态映射成 ok）。

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// fakeRepo 是内存仓储。
type fakeRepo struct {
	plugins  []Plugin
	configs  map[uint64]*Config
	logs     map[uint64][]RuntimeLog
	listErr  error
	getErr   error
	confErr  error
	logsErr  error
	countErr error
	// failConfigAfterFirst > 0 时，前 N 次 GetConfig 正常返回，之后返回 confErr。
	//
	// 用于「保存成功但回读失败」：回读是 UpdateConfig 的最后一步，
	// 必须能单独让它失败，否则测不出「不得手工拼装视图」这条约束。
	failConfigAfterFirst int
	configCalls          int
	// countOverride >= 0 时替代 CountRuntimeLogs 的真实计数（用于测极值）。
	countOverride int64
	hasOverride   bool
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{configs: map[uint64]*Config{}, logs: map[uint64][]RuntimeLog{}}
}

func (r *fakeRepo) List(_ context.Context, domain string) ([]Plugin, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	if domain == "" {
		return append([]Plugin(nil), r.plugins...), nil
	}
	out := make([]Plugin, 0, len(r.plugins))
	for i := range r.plugins {
		if r.plugins[i].Domain == domain {
			out = append(out, r.plugins[i])
		}
	}
	return out, nil
}

func (r *fakeRepo) GetByID(_ context.Context, id uint64) (*Plugin, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	for i := range r.plugins {
		if r.plugins[i].ID == id {
			cp := r.plugins[i]
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (r *fakeRepo) GetConfig(_ context.Context, pluginID uint64) (*Config, error) {
	r.configCalls++
	if r.confErr != nil && (r.failConfigAfterFirst == 0 || r.configCalls > r.failConfigAfterFirst) {
		return nil, r.confErr
	}
	if cfg, ok := r.configs[pluginID]; ok {
		return cfg, nil
	}
	return nil, nil
}

func (r *fakeRepo) ListRuntimeLogs(_ context.Context, q RuntimeLogQuery, limit, offset int32) ([]RuntimeLog, error) {
	if r.logsErr != nil {
		return nil, r.logsErr
	}
	all := r.logs[q.PluginID]
	start := int(offset)
	if start >= len(all) {
		return []RuntimeLog{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return append([]RuntimeLog(nil), all[start:end]...), nil
}

func (r *fakeRepo) CountRuntimeLogs(_ context.Context, q RuntimeLogQuery) (int64, error) {
	if r.countErr != nil {
		return 0, r.countErr
	}
	if r.hasOverride {
		return r.countOverride, nil
	}
	return int64(len(r.logs[q.PluginID])), nil
}

// fakeWriter 是内存写入层（记住调用，便于断言「有没有真的写」）。
type fakeWriter struct {
	repo *fakeRepo
	// txErr 让 InTx 直接失败，用于验证错误透传。
	txErr error
	// lockErr 让 LockPlugin 失败。
	lockErr error
	// lockOverride 非 nil 时 LockPlugin 返回它（模拟「读到后状态已变」）。
	lockOverride *Plugin
	// lockNil 为真时 LockPlugin 返回 (nil, nil)（模拟适配器违约）。
	lockNil bool
	// findErr 让 FindEnabledInDomain 失败（模拟互斥校验查询故障）。
	findErr error
	// saveErr 让 SaveNonSecretConfig 失败（模拟落库失败）。
	saveErr error
	// updateErr 让 UpdateStatus 失败（模拟 UPDATE 落库失败）。
	updateErr error
	// updated 记录 UpdateStatus 的调用（nil 表示没调用）。
	updated *statusUpdate
	// saved 记录 SaveNonSecretConfig 的调用（nil 表示没调用）。
	saved *configSave
	// inTx 记录进入事务的次数。
	inTx int
}

type statusUpdate struct {
	id                    uint64
	status                Status
	enabledAt, disabledAt *time.Time
	actorID               uint64
	now                   time.Time
}

type configSave struct {
	pluginID uint64
	values   map[string]any
	secrets  map[string]bool
	actorID  uint64
	now      time.Time
}

func (w *fakeWriter) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if w.txErr != nil {
		return w.txErr
	}
	w.inTx++
	return fn(ctx)
}

func (w *fakeWriter) LockPlugin(_ context.Context, id uint64) (*Plugin, error) {
	if w.lockErr != nil {
		return nil, w.lockErr
	}
	if w.lockNil {
		return nil, nil
	}
	if w.lockOverride != nil {
		return w.lockOverride, nil
	}
	for i := range w.repo.plugins {
		if w.repo.plugins[i].ID == id {
			cp := w.repo.plugins[i]
			return &cp, nil
		}
	}
	return nil, ErrNotFound
}

func (w *fakeWriter) FindEnabledInDomain(_ context.Context, domain string, excludeID uint64) (*Plugin, error) {
	if w.findErr != nil {
		return nil, w.findErr
	}
	for i := range w.repo.plugins {
		p := w.repo.plugins[i]
		if p.Domain == domain && p.Status == StatusEnabled && p.ID != excludeID {
			cp := p
			return &cp, nil
		}
	}
	return nil, nil
}

func (w *fakeWriter) UpdateStatus(_ context.Context, id uint64, status Status, enabledAt, disabledAt *time.Time, actorID uint64, now time.Time) error {
	w.updated = &statusUpdate{id: id, status: status, enabledAt: enabledAt, disabledAt: disabledAt, actorID: actorID, now: now}
	if w.updateErr != nil {
		return w.updateErr
	}
	return nil
}

func (w *fakeWriter) SaveNonSecretConfig(_ context.Context, pluginID uint64, values map[string]any, secrets map[string]bool, actorID uint64, now time.Time) error {
	w.saved = &configSave{pluginID: pluginID, values: values, secrets: secrets, actorID: actorID, now: now}
	if w.saveErr != nil {
		return w.saveErr
	}
	// 模拟 DB 落库：回读时能看到新值。
	w.repo.configs[pluginID] = &Config{PluginID: pluginID, Values: values, SecretConfigured: secrets, UpdatedAt: &now}
	return nil
}

// testClock 是固定时钟。
func testClock() func() time.Time {
	fixed := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	return func() time.Time { return fixed }
}

// newService 构造被测服务；clock 固定，便于断言 enabled_at。
func newService(t *testing.T, repo *fakeRepo, writer *fakeWriter) *Service {
	t.Helper()
	if repo == nil {
		repo = newFakeRepo()
	}
	var w Writer
	if writer != nil {
		writer.repo = repo
		w = writer
	}
	svc, err := NewService(repo, w)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.clock = testClock()
	return svc
}

// configSchemaJSON 构造一段 schema 原文。
func configSchemaJSON(t *testing.T, items ...map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	return raw
}

// ── 模型 ────────────────────────────────────────────────────────────────

// TestDomainsAndSingleEnabled 闭集与单启用域必须与旧系统一致。
func TestDomainsAndSingleEnabled(t *testing.T) {
	want := []string{"payment", "verification", "captcha", "mail", "sms", "upstream", "addons"}
	got := AllDomains()
	if len(got) != len(want) {
		t.Fatalf("域数量 = %d，期望 %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("域顺序[%d] = %q，期望 %q", i, got[i], want[i])
		}
		if !IsValidDomain(want[i]) {
			t.Fatalf("%q 应合法", want[i])
		}
	}
	if IsValidDomain("billing") || IsValidDomain("") {
		t.Fatal("未登记的值不应合法")
	}

	single := map[string]bool{}
	for _, d := range AllDomains() {
		if RequiresSingleEnabled(d) {
			single[d] = true
		}
	}
	for _, d := range []string{"captcha", "verification", "mail", "sms"} {
		if !single[d] {
			t.Fatalf("%q 应为单启用域", d)
		}
	}
	for _, d := range []string{"payment", "upstream", "addons"} {
		if single[d] {
			t.Fatalf("%q 不应是单启用域", d)
		}
	}
}

// TestMapStoredStatus 历史别名必须映射到契约枚举。
func TestMapStoredStatus(t *testing.T) {
	cases := []struct {
		in   string
		want RuntimeLogStatus
	}{
		{"success", LogStatusOK}, // 存量 ETL 行的真实取值
		{"OK", LogStatusOK},
		{" ok ", LogStatusOK},
		{"failed", LogStatusFailed},
		{"fail", LogStatusFailed},
		{"timeout", LogStatusTimeout},
		{"weird", LogStatusFailed}, // 未知值不得报成成功
		{"", LogStatusFailed},
	}
	for _, c := range cases {
		if got := MapStoredStatus(c.in); got != c.want {
			t.Errorf("MapStoredStatus(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestStoredStatusAliases 按 ok 筛选必须同时匹配 success。
func TestStoredStatusAliases(t *testing.T) {
	ok := StoredStatusAliases(LogStatusOK)
	if len(ok) != 2 || ok[0] != "ok" || ok[1] != "success" {
		t.Fatalf("ok 的别名 = %v，期望 [ok success]", ok)
	}
	if got := StoredStatusAliases(LogStatusFailed); len(got) != 1 || got[0] != "failed" {
		t.Fatalf("failed 的别名 = %v", got)
	}
	if got := StoredStatusAliases(LogStatusTimeout); len(got) != 1 || got[0] != "timeout" {
		t.Fatalf("timeout 的别名 = %v", got)
	}
	if got := StoredStatusAliases(RuntimeLogStatus("bogus")); got != nil {
		t.Fatalf("非法状态的别名应为 nil，实际 %v", got)
	}
}

// TestParseConfigSchema schema 解析：跳过展示型与无 key 的元素，label 回退到 title。
func TestParseConfigSchema(t *testing.T) {
	raw := configSchemaJSON(t,
		map[string]any{"key": "api_key", "title": "API Key", "secret": true, "required": true},
		map[string]any{"key": "api_url", "label": "接口地址"},
		map[string]any{"key": "api_url2", "title": "标题回退"},
		map[string]any{"key": "note", "type": "notice", "content": "说明文字"},
		map[string]any{"key": "  ", "title": "空 key"},
		map[string]any{"title": "没有 key"},
		map[string]any{"key": "readonly_field", "type": "readonly"},
	)
	items := parseConfigSchema(raw)
	if len(items) != 3 {
		t.Fatalf("解析出 %d 项，期望 3（notice/空 key/readonly 应跳过）: %+v", len(items), items)
	}
	if items[0].Label != "API Key" || !items[0].Secret || !items[0].Required {
		t.Fatalf("第一项映射错误: %+v", items[0])
	}
	if items[1].Label != "接口地址" {
		t.Fatalf("label 应优先于 title，实际 %q", items[1].Label)
	}
	if items[2].Label != "标题回退" {
		t.Fatalf("label 缺失时应回退 title，实际 %q", items[2].Label)
	}

	if got := parseConfigSchema(nil); got != nil {
		t.Fatalf("空原文应返回 nil，实际 %v", got)
	}
	if got := parseConfigSchema(json.RawMessage(`{bad`)); got != nil {
		t.Fatalf("非法 JSON 应返回 nil（不能让整页 500），实际 %v", got)
	}
}

// TestParseCapabilities 能力清单解析失败必须是 nil 而不是 panic。
func TestParseCapabilities(t *testing.T) {
	if got := ParseCapabilities(json.RawMessage(`["a","b"]`)); len(got) != 2 {
		t.Fatalf("能力解析错误: %v", got)
	}
	if got := ParseCapabilities(json.RawMessage(`{`)); got != nil {
		t.Fatalf("非法 JSON 应返回 nil，实际 %v", got)
	}
	if got := ParseCapabilities(nil); got != nil {
		t.Fatalf("空原文应返回 nil，实际 %v", got)
	}
}

// ── 服务：构造与就绪 ──────────────────────────────────────────────────────

// TestNewServiceRejectsNilRepo 漏注入必须在构造期失败。
func TestNewServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewService(nil, nil); err == nil {
		t.Fatal("nil Repository 应拒绝构造")
	}
}

// TestZeroServiceReturnsInternal 零值服务必须报错而不是 panic。
func TestZeroServiceReturnsInternal(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()
	if _, err := svc.List(ctx, ""); err == nil {
		t.Fatal("零值 List 应报错")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，实际 %v", err)
	}
	if _, err := svc.GetConfig(ctx, 1); err == nil {
		t.Fatal("零值 GetConfig 应报错")
	}
	if _, err := svc.UpdateStatus(ctx, 1, true, 42); err == nil {
		t.Fatal("零值 UpdateStatus 应报错")
	}
}

// TestWriterMissingOnReadOnlyAssembly 只读装配下写操作必须明确报错。
func TestWriterMissingOnReadOnlyAssembly(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}
	svc := newService(t, repo, nil)

	_, err := svc.UpdateStatus(context.Background(), 1, true, 42)
	if err == nil {
		t.Fatal("未装配 Writer 时 UpdateStatus 应报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，实际 %v", err)
	}
}

// ── 服务：列表 ──────────────────────────────────────────────────────────

// TestListDomainValidation 非法域返回 422（而不是空列表）。
func TestListDomainValidation(t *testing.T) {
	svc := newService(t, nil, nil)
	_, err := svc.List(context.Background(), "billing")
	if err == nil {
		t.Fatal("非法域应报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 422，实际 %v", err)
	}
	if !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("应可 errors.Is(ErrInvalidDomain)，实际 %v", err)
	}
}

// TestListAttachesConfigConfigured config_configured 的判定口径。
func TestListAttachesConfigConfigured(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{
		{ID: 1, Domain: DomainSMS, Slug: "a", Name: "A"},
		{ID: 2, Domain: DomainSMS, Slug: "b", Name: "B"},
		{ID: 3, Domain: DomainSMS, Slug: "c", Name: "C"},
	}
	repo.configs[1] = &Config{PluginID: 1, Values: map[string]any{"api_url": "https://x"}}
	repo.configs[2] = &Config{PluginID: 2, Values: map[string]any{}, SecretConfigured: map[string]bool{"ak": true}}
	// 3 没有配置行
	svc := newService(t, repo, nil)

	got, err := svc.List(context.Background(), DomainSMS)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("返回 %d 条，期望 3", len(got))
	}
	want := []bool{true, true, false}
	for i, w := range want {
		if got[i].ConfigConfigured != w {
			t.Errorf("插件 %d config_configured = %v，期望 %v", got[i].Plugin.ID, got[i].ConfigConfigured, w)
		}
	}
}

// TestListPropagatesRepoError DB 故障必须作为错误返回，不得返回空清单。
func TestListPropagatesRepoError(t *testing.T) {
	repo := newFakeRepo()
	repo.listErr = errors.New("db down")
	svc := newService(t, repo, nil)
	if _, err := svc.List(context.Background(), ""); err == nil {
		t.Fatal("仓储错误应透传")
	}
}

// ── 服务：配置读 ────────────────────────────────────────────────────────

// TestGetConfigBuildsFields 字段清单来自 schema，值来自配置。
func TestGetConfigBuildsFields(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url", "title": "接口地址"},
			map[string]any{"key": "api_key", "title": "密钥", "secret": true},
			map[string]any{"key": "empty_field", "title": "空值字段"},
		),
	}}
	repo.configs[1] = &Config{
		PluginID:         1,
		Values:           map[string]any{"api_url": "https://api.example.com"},
		SecretConfigured: map[string]bool{"api_key": true},
	}
	svc := newService(t, repo, nil)

	view, err := svc.GetConfig(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(view.Fields) != 3 {
		t.Fatalf("字段数 = %d，期望 3", len(view.Fields))
	}
	if f := view.Fields[0]; !f.Configured || f.ValuePreview == nil || *f.ValuePreview != "https://api.example.com" {
		t.Fatalf("非敏感字段映射错误: %+v", f)
	}
	if f := view.Fields[1]; f.Secret != true || !f.Configured {
		t.Fatalf("凭据字段映射错误: %+v", f)
	} else if f.ValuePreview != nil {
		t.Fatalf("凭据字段不得有预览，实际 %v", *f.ValuePreview)
	}
	if f := view.Fields[2]; f.Configured || f.ValuePreview != nil {
		t.Fatalf("未配置字段应为未配置且无预览: %+v", f)
	}
}

// TestGetConfigWithoutConfigRow 没有配置行时字段全部未配置，不报错。
func TestGetConfigWithoutConfigRow(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url", "title": "地址"}),
	}}
	svc := newService(t, repo, nil)
	view, err := svc.GetConfig(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(view.Fields) != 1 || view.Fields[0].Configured {
		t.Fatalf("期望 1 个未配置字段，实际 %+v", view.Fields)
	}
}

// TestGetConfigNotFound 不存在返回 404。
func TestGetConfigNotFound(t *testing.T) {
	svc := newService(t, nil, nil)
	_, err := svc.GetConfig(context.Background(), 999)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

// TestGetConfigRejectsZeroID ID=0 是参数错误而不是 404。
func TestGetConfigRejectsZeroID(t *testing.T) {
	svc := newService(t, nil, nil)
	_, err := svc.GetConfig(context.Background(), 0)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 422，实际 %v", err)
	}
}

// ── 服务：状态写 ────────────────────────────────────────────────────────

// TestUpdateStatusEnableSingleDomainConflict 单启用域已有别的启用插件 → 409。
func TestUpdateStatusEnableSingleDomainConflict(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{
		{ID: 1, Domain: DomainCaptcha, Slug: "geetest", Name: "极验", Status: StatusEnabled},
		{ID: 2, Domain: DomainCaptcha, Slug: "turnstile", Name: "Turnstile", Status: StatusDisabled},
	}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	change, err := svc.UpdateStatus(context.Background(), 2, true, 42)
	if !errors.Is(err, ErrDomainConflict) {
		t.Fatalf("期望 ErrDomainConflict，实际 %v", err)
	}
	if change == nil || change.Conflict == nil || change.Conflict.ID != 1 {
		t.Fatalf("冲突对象应为插件 1，实际 %+v", change)
	}
	if writer.updated != nil {
		t.Fatal("冲突时不得写库")
	}
}

// TestUpdateStatusEnableNonSingleDomain 非单启用域不受互斥限制。
func TestUpdateStatusEnableNonSingleDomain(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{
		{ID: 1, Domain: DomainPayment, Slug: "alipay", Status: StatusEnabled},
		{ID: 2, Domain: DomainPayment, Slug: "wechat", Status: StatusDisabled},
	}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateStatus(context.Background(), 2, true, 42); err != nil {
		t.Fatalf("payment 域不应互斥: %v", err)
	}
	if writer.updated == nil || writer.updated.status != StatusEnabled {
		t.Fatalf("应写入启用状态，实际 %+v", writer.updated)
	}
	if writer.updated.enabledAt == nil || writer.updated.disabledAt != nil {
		t.Fatalf("启用时应只设置 enabledAt，实际 %+v", writer.updated)
	}
	if writer.updated.actorID != 42 {
		t.Fatalf("操作人应为 42，实际 %d", writer.updated.actorID)
	}
}

// TestUpdateStatusDisable 停用只设置 disabledAt，不碰 enabledAt。
func TestUpdateStatusDisable(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusEnabled}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	change, err := svc.UpdateStatus(context.Background(), 1, false, 7)
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if change.Noop {
		t.Fatal("状态确有变化，不应标记 Noop")
	}
	if writer.updated == nil || writer.updated.status != StatusDisabled {
		t.Fatalf("应写入停用状态，实际 %+v", writer.updated)
	}
	if writer.updated.disabledAt == nil || writer.updated.enabledAt != nil {
		t.Fatalf("停用时应只设置 disabledAt，实际 %+v", writer.updated)
	}
}

// TestUpdateStatusIdempotent 目标状态与当前一致时不写库（幂等）。
func TestUpdateStatusIdempotent(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusEnabled}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	change, err := svc.UpdateStatus(context.Background(), 1, true, 7)
	if err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if !change.Noop {
		t.Fatal("重复启用应标记 Noop")
	}
	if writer.updated != nil {
		t.Fatal("幂等路径不得写库")
	}
}

// TestUpdateStatusNotFound 不存在返回 404。
func TestUpdateStatusNotFound(t *testing.T) {
	writer := &fakeWriter{}
	svc := newService(t, nil, writer)
	_, err := svc.UpdateStatus(context.Background(), 999, true, 1)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

// TestUpdateStatusTxErrorPropagates 事务错误必须透传（不能当作成功）。
func TestUpdateStatusTxErrorPropagates(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}
	writer := &fakeWriter{txErr: errors.New("commit failed")}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateStatus(context.Background(), 1, true, 1); err == nil {
		t.Fatal("事务失败应报错")
	}
	if writer.updated != nil {
		t.Fatal("事务失败后不应有写操作")
	}
}

// TestUpdateStatusSameDomainSelfIsExcluded 自己启用的插件不应与自己冲突。
func TestUpdateStatusSameDomainSelfIsExcluded(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{
		{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled},
		{ID: 2, Domain: DomainSMS, Slug: "b", Status: StatusDisabled},
	}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)
	if _, err := svc.UpdateStatus(context.Background(), 1, true, 1); err != nil {
		t.Fatalf("同域无其它启用插件时应成功: %v", err)
	}
}

// ── 服务：配置写 ────────────────────────────────────────────────────────

// TestUpdateConfigRejectsSecretFields 凭据字段必须 422，且不得写库。
func TestUpdateConfigRejectsSecretFields(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_key", "secret": true},
			map[string]any{"key": "api_url"},
		),
	}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateConfig(context.Background(), 1, map[string]any{
		"api_key": "s3cret",
		"api_url": "https://x",
	}, 42)
	if !errors.Is(err, ErrSecretWriteUnsupported) {
		t.Fatalf("期望 ErrSecretWriteUnsupported，实际 %v", err)
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 422，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("错误正文应点名被拒的字段，实际 %q", err.Error())
	}
	if writer.saved != nil {
		t.Fatal("被拒的提交不得写库（静默丢弃是最坏的语义）")
	}
}

// TestUpdateConfigBlankSecretIsIgnored 空值凭据 = 不修改（前端整表回传的常态）。
func TestUpdateConfigBlankSecretIsIgnored(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_key", "secret": true},
			map[string]any{"key": "api_url"},
		),
	}}
	repo.configs[1] = &Config{PluginID: 1, SecretConfigured: map[string]bool{"api_key": true}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateConfig(context.Background(), 1, map[string]any{
		"api_key": "",
		"api_url": "https://x",
	}, 42); err != nil {
		t.Fatalf("空值凭据应被忽略: %v", err)
	}
	if writer.saved == nil {
		t.Fatal("应写入配置")
	}
	if !writer.saved.secrets["api_key"] {
		t.Fatal("原有凭据投影应保留")
	}
	if got := writer.saved.values["api_url"]; got != "https://x" {
		t.Fatalf("非敏感值应写入，实际 %v", got)
	}
}

// TestUpdateConfigUnknownKey 未在 schema 里的键必须 422。
func TestUpdateConfigUnknownKey(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"typo_key": "x"}, 42)
	if !errors.Is(err, ErrUnknownField) {
		t.Fatalf("期望 ErrUnknownField，实际 %v", err)
	}
	if writer.saved != nil {
		t.Fatal("未知键不得写库")
	}
}

// TestUpdateConfigRequiredMissing 合并后仍缺必填项 → 422。
func TestUpdateConfigRequiredMissing(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url", "required": true},
			map[string]any{"key": "api_secret", "required": true, "secret": true},
		),
	}}
	repo.configs[1] = &Config{PluginID: 1, SecretConfigured: map[string]bool{"api_secret": true}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"api_url": ""}, 42)
	if !errors.Is(err, ErrConfigRequiredMissing) {
		t.Fatalf("期望 ErrConfigRequiredMissing，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "api_url") {
		t.Fatalf("错误应点名缺失字段，实际 %q", err.Error())
	}
	if writer.saved != nil {
		t.Fatal("必填缺失不得写库")
	}
}

// TestUpdateConfigMergesPartialInput 部分提交必须与旧值合并（不是整表覆盖）。
func TestUpdateConfigMergesPartialInput(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url"},
			map[string]any{"key": "timeout"},
		),
	}}
	repo.configs[1] = &Config{
		PluginID: 1,
		Values:   map[string]any{"api_url": "https://old", "timeout": json.Number("30")},
	}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	view, err := svc.UpdateConfig(context.Background(), 1, map[string]any{
		"api_url": "https://new",
	}, 42)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if got := writer.saved.values["timeout"]; got == nil {
		t.Fatalf("未提交的旧值应保留，实际 %+v", writer.saved.values)
	}
	if got := writer.saved.values["api_url"]; got != "https://new" {
		t.Fatalf("提交的值应覆盖，实际 %v", got)
	}
	// 回读后的视图应反映新值。
	if len(view.Fields) != 2 {
		t.Fatalf("回读字段数 = %d", len(view.Fields))
	}
}

// TestUpdateConfigKeepsExistingSecretProjection 保存非敏感配置**不得**清掉凭据投影。
//
// 这是本批最容易写错、且后果最隐蔽的一条：`has_secret_json` 是「密文键存在性」
// 的派生事实。若保存非敏感配置时把它重算/覆盖成空，管理员会看到「凭据未配置」
// 并重新录入，而旧密文仍指向已轮换的密钥——运行时鉴权全部失败且难以归因。
//
// 本批无加密写入能力，因此投影必须**原样透传**给仓储（由仓储在 SQL 层
// 保证 UPDATE 分支不碰该列，见 cmd/adapter/plugin_test.go 的守卫）。
func TestUpdateConfigKeepsExistingSecretProjection(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t,
			map[string]any{"key": "api_url"},
			map[string]any{"key": "api_key", "secret": true},
		),
	}}
	// 已有凭据：投影里 api_key=true，但本次提交完全不提它。
	repo.configs[1] = &Config{
		PluginID:         1,
		Values:           map[string]any{"api_url": "https://old"},
		SecretConfigured: map[string]bool{"api_key": true},
	}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateConfig(context.Background(), 1, map[string]any{
		"api_url": "https://new",
	}, 42); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if writer.saved == nil {
		t.Fatal("应写库")
	}
	if !writer.saved.secrets["api_key"] {
		t.Fatalf("已有凭据投影必须原样保留，实际 %+v", writer.saved.secrets)
	}

	// 视图也应继续显示「已配置」，而不是因为本次没提交就变成未配置。
	view, err := svc.GetConfig(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	var secretField *ConfigField
	for i := range view.Fields {
		if view.Fields[i].Key == "api_key" {
			secretField = &view.Fields[i]
		}
	}
	if secretField == nil {
		t.Fatal("视图缺 api_key 字段")
	}
	if !secretField.Configured {
		t.Fatal("已有凭据在视图里应仍为已配置")
	}
}

// TestUpdateConfigEmptySchema schema 为空时任何提交都是 422。
func TestUpdateConfigEmptySchema(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainAddons, Slug: "legacy"}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"a": 1}, 42)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 422，实际 %v", err)
	}
}

// TestUpdateConfigNotFound 不存在返回 404。
func TestUpdateConfigNotFound(t *testing.T) {
	writer := &fakeWriter{}
	svc := newService(t, nil, writer)
	_, err := svc.UpdateConfig(context.Background(), 999, map[string]any{}, 1)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

// ── 服务：运行时日志 ──────────────────────────────────────────────────────

// TestListRuntimeLogsPaging 分页归一化与摘要派生。
func TestListRuntimeLogsPaging(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.logs[1] = []RuntimeLog{
		{ID: 3, Task: "send", Status: LogStatusOK, RequestMeta: json.RawMessage(`{"a":1}`)},
		{ID: 2, Task: "send", Status: LogStatusFailed},
		{ID: 1, Task: "send", Status: LogStatusTimeout},
	}
	svc := newService(t, repo, nil)

	page, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 2)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if page.Total != 3 || page.TotalPages != 2 || page.Page != 1 || page.PageSize != 2 {
		t.Fatalf("分页元数据错误: %+v", page)
	}
	if len(page.Items) != 2 {
		t.Fatalf("第一页应有 2 条，实际 %d", len(page.Items))
	}
	if page.Items[0].RequestDigest == "" {
		t.Fatal("有入参的日志应派生 request_digest")
	}
	if page.Items[0].RequestMeta != nil {
		t.Fatal("摘要派生后必须清空原文（不得随 DTO 外泄）")
	}
	if page.Items[1].RequestDigest != "" {
		t.Fatalf("无入参时摘要应为空，实际 %q", page.Items[1].RequestDigest)
	}
}

// TestListRuntimeLogsNormalizesPage 越界分页参数必须归一化而不是报错。
func TestListRuntimeLogsNormalizesPage(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	svc := newService(t, repo, nil)

	page, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 0, 1000)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if page.Page != 1 || page.PageSize != maxRuntimeLogPageSize {
		t.Fatalf("归一化错误: page=%d page_size=%d", page.Page, page.PageSize)
	}
}

// TestListRuntimeLogsInvalidStatus 非法状态 → 422。
func TestListRuntimeLogsInvalidStatus(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	svc := newService(t, repo, nil)
	bad := RuntimeLogStatus("bogus")
	_, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1, Status: &bad}, 1, 20)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 422，实际 %v", err)
	}
}

// TestListRuntimeLogsPluginNotFound 插件不存在 → 404（先校验父资源）。
func TestListRuntimeLogsPluginNotFound(t *testing.T) {
	svc := newService(t, nil, nil)
	_, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 999}, 1, 20)
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
}

// TestListRuntimeLogsCountError DB 故障不得返回「0 条」的假象。
func TestListRuntimeLogsCountError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.countErr = errors.New("db down")
	svc := newService(t, repo, nil)
	if _, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 20); err == nil {
		t.Fatal("统计失败应报错")
	}
}

// ── 工具函数 ────────────────────────────────────────────────────────────

// TestIsBlankValue false 与 0 不是空值。
func TestIsBlankValue(t *testing.T) {
	blank := []any{nil, "", "   ", []any{}, map[string]any{}}
	for _, v := range blank {
		if !isBlankValue(v) {
			t.Errorf("%#v 应视为空", v)
		}
	}
	notBlank := []any{false, 0, 0.0, "x", []any{1}, map[string]any{"a": 1}, json.Number("0")}
	for _, v := range notBlank {
		if isBlankValue(v) {
			t.Errorf("%#v 不应视为空（false 与 0 是有效配置值）", v)
		}
	}
}

// TestPreviewValueTruncates 长值必须截断且不切断多字节字符。
func TestPreviewValueTruncates(t *testing.T) {
	long := strings.Repeat("配", 300) // 900 字节
	got := previewValue(long)
	if len(got) > 203 { // 200 字节 + 省略号（3 字节）
		t.Fatalf("截断后 %d 字节，超过预期", len(got))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("截断应追加省略号，实际尾部 %q", got[len(got)-8:])
	}
	for _, r := range got {
		if r == '�' {
			t.Fatal("截断产生了非法 UTF-8 字符")
		}
	}
}

// TestDigestOfStable 同一入参摘要必须稳定，不同入参必须不同。
func TestDigestOfStable(t *testing.T) {
	a := digestOf(json.RawMessage(`{"a":1}`))
	b := digestOf(json.RawMessage(`{"a":1}`))
	c := digestOf(json.RawMessage(`{"a":2}`))
	if a != b {
		t.Fatal("同一入参摘要应稳定")
	}
	if a == c {
		t.Fatal("不同入参摘要应不同")
	}
	if len(a) != 16 {
		t.Fatalf("摘要长度 = %d，期望 16", len(a))
	}
	if got := digestOf(nil); got != "" {
		t.Fatalf("空入参应返回空串，实际 %q", got)
	}
}

// ── 依赖故障（领域层） ──────────────────────────────────────────────────
//
// 上面只测了 List / UpdateStatus / CountRuntimeLogs 三条故障路径。
// 其余读路径（逐条配置读取、运行时日志列表）与写路径（保存配置、回读）
// 的 DB 故障同样必须上抛：把它们吞成「空值」会让运营看到
// 「凭据没配过」「没有日志」这类**看起来正常**的错误结论。

// TestGetConfigPropagatesRepoError 配置读取失败必须上抛。
func TestGetConfigPropagatesRepoError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.confErr = errors.New("db down")
	svc := newService(t, repo, nil)

	if _, err := svc.GetConfig(context.Background(), 1); err == nil {
		t.Fatal("配置读取失败应报错（不得返回空视图）")
	}
}

// TestListPropagatesPerPluginConfigError 列表里逐条读配置失败必须上抛。
func TestListPropagatesPerPluginConfigError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.confErr = errors.New("db down")
	svc := newService(t, repo, nil)

	if _, err := svc.List(context.Background(), ""); err == nil {
		t.Fatal("逐条读配置失败应报错（不得把 config_configured 静默降级成 false）")
	}
}

// TestListRuntimeLogsListError 日志列表读取失败必须上抛（计数成功也不行）。
//
// 计数成功、列表失败是最容易「看起来正常」的故障：若把列表错误吞成空切片，
// 客户端会看到 total=3 但 list=[] 的自相矛盾响应。
func TestListRuntimeLogsListError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.logs[1] = []RuntimeLog{{ID: 1, Task: "send", Status: LogStatusOK}}
	repo.logsErr = errors.New("db down")
	svc := newService(t, repo, nil)

	if _, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 20); err == nil {
		t.Fatal("列表读取失败应报错")
	}
}

// TestUpdateStatusUpdateError 落库失败必须上抛（不得回 204）。
func TestUpdateStatusUpdateError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}
	writer := &fakeWriter{updateErr: errors.New("db down")}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateStatus(context.Background(), 1, true, 42); err == nil {
		t.Fatal("更新状态失败应报错")
	}
}

// TestUpdateConfigSaveError 保存失败必须上抛（不得回读旧值当成功）。
func TestUpdateConfigSaveError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}
	writer := &fakeWriter{saveErr: errors.New("db down")}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"api_url": "https://x"}, 42)
	if err == nil {
		t.Fatal("保存失败应报错")
	}
	if !errors.Is(err, writer.saveErr) {
		t.Fatalf("应保留原始错误链，实际 %v", err)
	}
}

// TestUpdateConfigReadbackError 保存成功但回读失败也必须上抛。
//
// 回读失败时**不能**手工拼一个视图返回：响应与下一次读取会不一致
// （键顺序、数字精度由数据库决定）。
func TestUpdateConfigReadbackError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}
	writer := &fakeWriter{}
	svc := newService(t, repo, writer)
	// 第一次 GetConfig（读既有配置）正常，第二次（保存后回读）失败。
	repo.confErr = errors.New("db down")
	repo.failConfigAfterFirst = 1

	if _, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"api_url": "https://x"}, 42); err == nil {
		t.Fatal("回读失败应报错（不得手工拼装视图）")
	}
}

// ── 边界（领域层） ──────────────────────────────────────────────────────

// TestStatusValid 状态闭集只认 0/1。
func TestStatusValid(t *testing.T) {
	if !StatusDisabled.Valid() || !StatusEnabled.Valid() {
		t.Fatal("0/1 应是合法状态")
	}
	for _, s := range []Status{2, 255, Status(99)} {
		if s.Valid() {
			t.Fatalf("状态 %d 不应合法", s)
		}
	}
	if StatusDisabled.Enabled() || !StatusEnabled.Enabled() {
		t.Fatal("Enabled() 映射错误")
	}
}

// TestClampInt32 越界必须饱和而不是回绕成负数。
func TestClampInt32(t *testing.T) {
	cases := []struct {
		in   int64
		want int32
	}{
		{0, 0},
		{42, 42},
		{math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 1, math.MaxInt32},
		{math.MaxInt64, math.MaxInt32},
		{math.MinInt32, math.MinInt32},
		{math.MinInt32 - 1, math.MinInt32},
		{math.MinInt64, math.MinInt32},
	}
	for _, c := range cases {
		if got := clampInt32(c.in); got != c.want {
			t.Errorf("clampInt32(%d) = %d，期望 %d", c.in, got, c.want)
		}
	}
}

// TestNormalizePageBoundary 分页归一化的四个边界。
func TestNormalizePageBoundary(t *testing.T) {
	cases := []struct {
		page, size         int32
		wantPage, wantSize int32
	}{
		{1, 20, 1, 20},
		{0, 0, 1, defaultRuntimeLogPageSize},     // 双零 → 默认
		{-5, -1, 1, defaultRuntimeLogPageSize},   // 双负 → 默认
		{2, 101, 2, maxRuntimeLogPageSize},       // 上限夹紧
		{math.MaxInt32, 100, math.MaxInt32, 100}, // page 不夹（由 HTTP 层另设上限）
	}
	for _, c := range cases {
		p, s := normalizePage(c.page, c.size)
		if p != c.wantPage || s != c.wantSize {
			t.Errorf("normalizePage(%d,%d) = (%d,%d)，期望 (%d,%d)",
				c.page, c.size, p, s, c.wantPage, c.wantSize)
		}
	}
}

// TestListRuntimeLogsNilItems Serialize 成 [] 而不是 null。
func TestListRuntimeLogsNilItems(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	svc := newService(t, repo, nil)

	page, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 20)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if page.Items == nil {
		t.Fatal("无日志时 Items 必须是空切片（序列化为 [] 而不是 null）")
	}
	if page.Total != 0 || page.TotalPages != 0 {
		t.Fatalf("空结果的分页元数据错误: %+v", page)
	}
}

// TestUpdateConfigPreservesNumbers 配置里的大整数必须保留原文。
//
// 走 json.Number 而不是 float64：浮点会把 9007199254740993 压成 9007199254740992。
func TestUpdateConfigPreservesNumbers(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "account_id"}),
	}}
	svc := newService(t, repo, &fakeWriter{})

	view, err := svc.UpdateConfig(context.Background(), 1,
		map[string]any{"account_id": json.Number("9007199254740993")}, 42)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if len(view.Fields) != 1 || view.Fields[0].ValuePreview == nil {
		t.Fatalf("字段视图错误: %+v", view.Fields)
	}
	if got := *view.Fields[0].ValuePreview; got != "9007199254740993" {
		t.Fatalf("大整数预览被改了精度: %q", got)
	}
}

// TestListRuntimeLogsOffsetSaturates 超大 page 的 offset 必须饱和到 int32 上限。
//
// 不饱和时 (page-1)*page_size 溢出成负数，SQL OFFSET 会报错或返回错误数据。
func TestListRuntimeLogsOffsetSaturates(t *testing.T) {
	var gotOffset int32 = -1
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.logs[1] = nil
	// 用一个小包装记录传进仓储的 offset。
	wrapped := &offsetRecorder{fakeRepo: repo, seen: &gotOffset}
	svc := newService(t, nil, nil)
	svc.repo = wrapped

	page := int32(math.MaxInt32)
	if _, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, page, 100); err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	// 把实际值提升到 int64 再比：maxRuntimeLogOffset 本来就是 int64，
	// 反向收窄会引入一次可能截断的转换（gocritic truncateCmp）。
	if int64(gotOffset) != maxRuntimeLogOffset {
		t.Fatalf("offset 应饱和到 %d，实际 %d", maxRuntimeLogOffset, gotOffset)
	}
}

// offsetRecorder 记录仓储收到的 offset。
type offsetRecorder struct {
	*fakeRepo
	seen *int32
}

func (r *offsetRecorder) ListRuntimeLogs(ctx context.Context, q RuntimeLogQuery, limit, offset int32) ([]RuntimeLog, error) {
	*r.seen = offset
	return r.fakeRepo.ListRuntimeLogs(ctx, q, limit, offset)
}

// TestListRuntimeLogsTotalPagesSaturates 总数极大时 total_pages 不得溢出。
func TestListRuntimeLogsTotalPagesSaturates(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	repo.countOverride = math.MaxInt64
	repo.hasOverride = true
	svc := newService(t, repo, nil)

	page, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 1)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if page.TotalPages != maxRuntimeLogTotalPages {
		t.Fatalf("total_pages 应饱和到 %d，实际 %d", maxRuntimeLogTotalPages, page.TotalPages)
	}
}

// TestListNilPluginSliceIsEmpty 适配器违约返回 nil 切片时对外仍是空切片。
func TestListNilPluginSliceIsEmpty(t *testing.T) {
	repo := &nilListRepo{}
	svc, err := NewService(repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if got == nil {
		t.Fatal("nil 切片必须归一成空切片（序列化为 [] 而不是 null）")
	}
}

// nilListRepo 的 List 永远返回 (nil, nil)（模拟适配器违约）。
type nilListRepo struct{ fakeRepo }

func (r *nilListRepo) List(context.Context, string) ([]Plugin, error) { return nil, nil }
func (r *nilListRepo) GetConfig(context.Context, uint64) (*Config, error) {
	return nil, nil
}

// TestUpdateStatusIgnoresNilCurrentRow 适配器返回 (nil, nil) 时必须按 404 处理。
//
// 若把 nil 透出去，变更对象解引用会 panic → 500，把「插件不存在」
// 伪装成「服务端 bug」。
func TestUpdateStatusIgnoresNilCurrentRow(t *testing.T) {
	repo := newFakeRepo()
	writer := &fakeWriter{repo: repo, lockNil: true}
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}
	svc := newService(t, repo, writer)

	_, err := svc.UpdateStatus(context.Background(), 1, true, 42)
	if err == nil {
		t.Fatal("(nil, nil) 应按不存在处理并报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", err)
	}
	if writer.updated != nil {
		t.Fatal("不得写库")
	}
}

// TestBuildConfigViewEmptySchema schema 为空时返回空字段清单（不是 nil）。
func TestBuildConfigViewEmptySchema(t *testing.T) {
	view := buildConfigView(&Plugin{ID: 3}, nil)
	if view == nil || view.PluginID != 3 {
		t.Fatalf("视图错误: %+v", view)
	}
	if view.Fields == nil {
		t.Fatal("Fields 必须是空切片（序列化为 [] 而不是 null）")
	}
	if got := buildConfigView(nil, nil); got == nil || got.Fields == nil {
		t.Fatalf("nil 插件也应返回空视图，实际 %+v", got)
	}
}

// TestGetPluginRejectsNilRepoResult 适配器违约 (nil, nil) 必须按 404 处理。
func TestGetPluginRejectsNilRepoResult(t *testing.T) {
	svc, err := NewService(&nilGetRepo{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, gerr := svc.GetConfig(context.Background(), 7)
	if e := errs.As(gerr); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("期望 404，实际 %v", gerr)
	}
}

// nilGetRepo 的 GetByID 永远返回 (nil, nil)（模拟适配器违约）。
type nilGetRepo struct{ fakeRepo }

func (r *nilGetRepo) GetByID(context.Context, uint64) (*Plugin, error) { return nil, nil }

// TestGetPluginPropagatesGetByIDError 非哨兵错误必须原样上抛。
func TestGetPluginPropagatesGetByIDError(t *testing.T) {
	repo := newFakeRepo()
	repo.getErr = errors.New("db down")
	svc := newService(t, repo, nil)
	if _, err := svc.GetConfig(context.Background(), 1); err == nil {
		t.Fatal("DB 故障应上抛")
	}
}

// TestConfigConfiguredSecretProjection 只有凭据配置时也算已配置。
func TestConfigConfiguredSecretProjection(t *testing.T) {
	if configConfigured(nil) {
		t.Fatal("无配置行应为 false")
	}
	if configConfigured(&Config{Values: map[string]any{}, SecretConfigured: map[string]bool{"ak": false}}) {
		t.Fatal("凭据都没配应为 false")
	}
	if !configConfigured(&Config{SecretConfigured: map[string]bool{"ak": true}}) {
		t.Fatal("有凭据配置应为 true")
	}
	if !configConfigured(&Config{Values: map[string]any{"k": 0}}) {
		t.Fatal("有非敏感值（哪怕 0）应为 true")
	}
}

// TestMissingRequiredBothKinds 必填校验要同时覆盖凭据与非凭据字段。
func TestMissingRequiredBothKinds(t *testing.T) {
	schema := []schemaItem{
		{Key: "b_plain", Required: true},
		{Key: "a_secret", Required: true, Secret: true},
		{Key: "optional"},
	}
	got := missingRequired(schema, map[string]any{}, map[string]bool{})
	if len(got) != 2 || got[0] != "a_secret" || got[1] != "b_plain" {
		t.Fatalf("缺失项应排序后返回 [a_secret b_plain]，实际 %v", got)
	}
	// 凭据配了、非敏感值也填了 → 无缺失。
	if got := missingRequired(schema, map[string]any{"b_plain": "x"}, map[string]bool{"a_secret": true}); len(got) != 0 {
		t.Fatalf("应无缺失，实际 %v", got)
	}
}

// TestPreviewValueNonStringTypes 非字符串类型走 JSON 原文 / fmt.Sprint。
func TestPreviewValueNonStringTypes(t *testing.T) {
	if got := previewValue(json.Number("123456789012345")); got != "123456789012345" {
		t.Fatalf("json.Number 应保留原文，实际 %q", got)
	}
	if got := previewValue(map[string]any{"a": 1}); got != `{"a":1}` {
		t.Fatalf("对象应渲染成 JSON，实际 %q", got)
	}
	if got := previewValue([]any{"x", "y"}); got != `["x","y"]` {
		t.Fatalf("数组应渲染成 JSON，实际 %q", got)
	}
	// 不可序列化的值退回 fmt.Sprint（不得 panic）。
	if got := previewValue(make(chan int)); got == "" {
		t.Fatal("不可序列化的值应至少回退成 fmt.Sprint 的非空串")
	}
}

// TestReadOnlyAssemblyRejectsWrites 只读装配（writer=nil）时写方法必须明确报错。
func TestReadOnlyAssemblyRejectsWrites(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}
	svc := newService(t, repo, nil) // 不注入 Writer

	if _, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"api_url": "x"}, 42); err == nil {
		t.Fatal("只读装配下 UpdateConfig 必须报错")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("应为内部装配错误，实际 %v", err)
	}
}

// TestZeroServiceAllMethods 零值 Service 的每个方法都必须报错而不是 panic。
func TestZeroServiceAllMethods(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()

	if _, err := svc.List(ctx, ""); err == nil {
		t.Error("List 应报错")
	}
	if _, err := svc.GetConfig(ctx, 1); err == nil {
		t.Error("GetConfig 应报错")
	}
	if _, err := svc.ListRuntimeLogs(ctx, RuntimeLogQuery{PluginID: 1}, 1, 20); err == nil {
		t.Error("ListRuntimeLogs 应报错")
	}
	if _, err := svc.UpdateStatus(ctx, 1, true, 42); err == nil {
		t.Error("UpdateStatus 应报错")
	}
	if _, err := svc.UpdateConfig(ctx, 1, nil, 42); err == nil {
		t.Error("UpdateConfig 应报错")
	}
}

// TestFindEnabledInDomainErrorPropagates 单启用域互斥的前置查询失败必须上抛。
//
// 吞掉这个错误会让「同域已有启用插件」的校验静默失效，
// 出现两个同域插件同时启用。
func TestFindEnabledInDomainErrorPropagates(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a", Status: StatusDisabled}}
	writer := &fakeWriter{findErr: errors.New("db down")}
	svc := newService(t, repo, writer)

	if _, err := svc.UpdateStatus(context.Background(), 1, true, 42); err == nil {
		t.Fatal("互斥校验查询失败应报错（不得放行启用）")
	}
	if writer.updated != nil {
		t.Fatal("校验失败时不得写库")
	}
}

// TestUpdateConfigExistingReadError 读既有配置失败必须上抛（不得当成「从未配置」）。
func TestUpdateConfigExistingReadError(t *testing.T) {
	repo := newFakeRepo()
	repo.plugins = []Plugin{{
		ID: 1, Domain: DomainSMS, Slug: "a",
		ConfigSchema: configSchemaJSON(t, map[string]any{"key": "api_url"}),
	}}
	repo.confErr = errors.New("db down")
	svc := newService(t, repo, &fakeWriter{})

	if _, err := svc.UpdateConfig(context.Background(), 1, map[string]any{"api_url": "x"}, 42); err == nil {
		t.Fatal("读既有配置失败应报错")
	}
}

// TestGetPluginZeroServiceAndZeroID 零值服务与零 ID 的边界。
func TestGetPluginZeroServiceAndZeroID(t *testing.T) {
	if _, err := (&Service{}).getPlugin(context.Background(), 1); err == nil {
		t.Fatal("零值服务应报错")
	}
	svc := newService(t, nil, nil)
	if _, err := svc.getPlugin(context.Background(), 0); err == nil {
		t.Fatal("ID=0 应报 422")
	}
}

// TestListRuntimeLogsNilSliceFromRepo 适配器返回 nil 切片时必须归一成空切片。
func TestListRuntimeLogsNilSliceFromRepo(t *testing.T) {
	repo := &nilLogsRepo{fakeRepo: newFakeRepo()}
	repo.plugins = []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}
	svc := newService(t, nil, nil)
	svc.repo = repo

	page, err := svc.ListRuntimeLogs(context.Background(), RuntimeLogQuery{PluginID: 1}, 1, 20)
	if err != nil {
		t.Fatalf("ListRuntimeLogs: %v", err)
	}
	if page.Items == nil {
		t.Fatal("nil 切片必须归一成空切片（否则序列化成 null）")
	}
}

// nilLogsRepo 的 ListRuntimeLogs 永远返回 (nil, nil)（模拟适配器违约）。
type nilLogsRepo struct{ *fakeRepo }

func (r *nilLogsRepo) ListRuntimeLogs(context.Context, RuntimeLogQuery, int32, int32) ([]RuntimeLog, error) {
	return nil, nil
}
