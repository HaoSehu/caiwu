package services

// 重装系统两个端点的用例层测试。
//
// 覆盖五类必需路径（成功 / 未认证 / 越权 404 / 状态冲突或参数非法 / 仓储故障），
// 外加本批**最关键的四条不变量**：
//
//  1. **变更类调用必须带 Idempotency-Key**——用真实 httptest 上游断言请求头，
//     而不是只断言「我们传了参数」：插件看到的是头，不是我们的结构体。
//  2. **只有运行中的服务允许重装**——其余状态必须在调上游之前就 409，
//     且**不留下任何副作用**（证据链不写、上游没收到请求）。
//  3. **上游不支持的字段显式 422**——收下不转发会让用户以为密码生效了。
//  4. **列表解析对坏条目逐条跳过**，不因一条脏数据让整页 502。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 上游夹具（可编排响应体） ───────────────────────────────────────────

// reinstallUpstreamStub 是一个可编排响应体与状态码的假插件。
type reinstallUpstreamStub struct {
	*httptest.Server
	mu      sync.Mutex
	gotPath string
	gotKeys []string
	gotBody []string
	calls   int
}

// newReinstallUpstream 启动假插件：返回固定 body / status。
func newReinstallUpstream(t *testing.T, status int, body string) *reinstallUpstreamStub {
	t.Helper()
	u := &reinstallUpstreamStub{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 8192)
		n, _ := r.Body.Read(buf)
		u.mu.Lock()
		u.calls++
		u.gotPath = r.URL.Path
		u.gotKeys = append(u.gotKeys, r.Header.Get("Idempotency-Key"))
		u.gotBody = append(u.gotBody, string(buf[:n]))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(u.Close)
	return u
}

// targetForReinstallUpstream 构造指向该上游的解析结果。
func targetForReinstallUpstream(u *reinstallUpstreamStub) *UpstreamTarget {
	return &UpstreamTarget{
		Config:      &plugincall.PluginConfig{ID: 11, Key: "zjmf", BaseURL: u.URL},
		HostID:      "9001",
		ProviderKey: "zjmf",
	}
}

// ── 用例构造 ───────────────────────────────────────────────────────────

// newReinstallOptionsUC 构造依赖齐备的列表用例。
func newReinstallOptionsUC(t *testing.T, opts ...func(*ReinstallOptionsDeps)) *ReinstallOptionsUseCase {
	t.Helper()
	deps := &ReinstallOptionsDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Client:   newTestPluginClient(t),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewReinstallOptionsUseCase(deps)
	if err != nil {
		t.Fatalf("构造列表用例: %v", err)
	}
	return uc
}

// newReinstallUC 构造依赖齐备的重装用例。
func newReinstallUC(t *testing.T, opts ...func(*ReinstallDeps)) (*ReinstallUseCase, *stubRecorder, *stubTargets) {
	t.Helper()
	rec := &stubRecorder{}
	tg := &stubTargets{}
	deps := &ReinstallDeps{
		Services: newMemServices(testService(1)),
		Targets:  tg,
		Recorder: rec,
		Client:   newTestPluginClient(t),
		Guard:    NewMemoryActionGuard(fixedClock()),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewReinstallUseCase(deps)
	if err != nil {
		t.Fatalf("构造重装用例: %v", err)
	}
	return uc, rec, tg
}

// ── 构造器 fail-closed ─────────────────────────────────────────────────

// TestNewReinstallOptionsUseCaseRejectsNilDeps 任一依赖为 nil 都必须构造失败。
func TestNewReinstallOptionsUseCaseRejectsNilDeps(t *testing.T) {
	ok := &ReinstallOptionsDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Client:   mustTestClient(t),
	}
	cases := map[string]func(*ReinstallOptionsDeps){
		"nil deps": nil,
		"services": func(d *ReinstallOptionsDeps) { d.Services = nil },
		"targets":  func(d *ReinstallOptionsDeps) { d.Targets = nil },
		"client":   func(d *ReinstallOptionsDeps) { d.Client = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var deps *ReinstallOptionsDeps
			if mutate != nil {
				cp := *ok
				deps = &cp
				mutate(deps)
			}
			if _, err := NewReinstallOptionsUseCase(deps); err == nil {
				t.Fatalf("期望构造失败，实际成功")
			}
		})
	}
}

// TestNewReinstallUseCaseRejectsNilDeps 任一依赖为 nil 都必须构造失败。
func TestNewReinstallUseCaseRejectsNilDeps(t *testing.T) {
	ok := &ReinstallDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Recorder: &stubRecorder{},
		Client:   mustTestClient(t),
		Guard:    NewMemoryActionGuard(nil),
	}
	cases := map[string]func(*ReinstallDeps){
		"nil deps": nil,
		"services": func(d *ReinstallDeps) { d.Services = nil },
		"targets":  func(d *ReinstallDeps) { d.Targets = nil },
		"recorder": func(d *ReinstallDeps) { d.Recorder = nil },
		"client":   func(d *ReinstallDeps) { d.Client = nil },
		"guard":    func(d *ReinstallDeps) { d.Guard = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var deps *ReinstallDeps
			if mutate != nil {
				cp := *ok
				deps = &cp
				mutate(deps)
			}
			if _, err := NewReinstallUseCase(deps); err == nil {
				t.Fatalf("期望构造失败，实际成功")
			}
		})
	}
}

// ── 镜像列表 ───────────────────────────────────────────────────────────

// TestReinstallOptionsParsesOldPluginShape 旧插件的 `{os:[...], os_group:[...]}` 形状。
func TestReinstallOptionsParsesOldPluginShape(t *testing.T) {
	body := `{"code":0,"data":{"os":[
		{"os_id":"101","name":"CentOS 7.9","group_name":"Linux"},
		{"os_id":"202","name":"Windows Server 2022","group_name":"Windows"},
		{"os_id":"303","name":"FreeBSD 14","group_name":"Other"}
	],"os_group":[{"group_name":"Linux"}]}}`
	up := newReinstallUpstream(t, http.StatusOK, body)
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{target: targetForReinstallUpstream(up)}

	images, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(images) != 3 {
		t.Fatalf("应解析 3 个镜像，实际 %d", len(images))
	}
	if images[0].ID != "101" || images[0].Name != "CentOS 7.9" || images[0].Family != OSFamilyLinux {
		t.Errorf("首项不符: %+v", images[0])
	}
	if images[1].Family != OSFamilyWindows {
		t.Errorf("Windows 分组应映射为 windows，实际 %q", images[1].Family)
	}
	// 未知分组一律 other，不猜。
	if images[2].Family != OSFamilyOther {
		t.Errorf("未知分组应为 other，实际 %q", images[2].Family)
	}
	if up.gotPath != "/v1/hosts/9001/module/reinstall" {
		t.Errorf("上游路径不符: %s", up.gotPath)
	}
	// 列表是读操作：不得带幂等键（带了也不会有害，但语义上不该有）。
	if len(up.gotKeys) != 1 || up.gotKeys[0] != "" {
		t.Errorf("读操作不应携带 Idempotency-Key，实际 %v", up.gotKeys)
	}
}

// TestReinstallOptionsParsesFlatArray 平坦数组形状。
func TestReinstallOptionsParsesFlatArray(t *testing.T) {
	body := `[{"id":"7","name":"Ubuntu 22.04","family":"linux","version":"22.04","arch":"amd64"}]`
	up := newReinstallUpstream(t, http.StatusOK, body)
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{target: targetForReinstallUpstream(up)}

	images, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("应解析 1 个镜像，实际 %d", len(images))
	}
	if images[0].Version != "22.04" {
		t.Errorf("version 未搬运: %+v", images[0])
	}
	if images[0].Arch != OSArchX8664 {
		t.Errorf("amd64 应归一为 x86_64，实际 %q", images[0].Arch)
	}
}

// TestReinstallOptionsSkipsBadItems 缺 id/name 的条目逐条跳过，不整页失败。
func TestReinstallOptionsSkipsBadItems(t *testing.T) {
	body := `{"os":[
		{"os_id":"1","name":"Good"},
		{"name":"No ID"},
		{"os_id":"2"},
		{"os_id":"3","name":"Also Good"}
	]}`
	up := newReinstallUpstream(t, http.StatusOK, body)
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{target: targetForReinstallUpstream(up)}

	images, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("应只保留 2 个合法镜像，实际 %d", len(images))
	}
}

// TestReinstallOptionsBadPayloadIs502 200 但形状不合约定 → 上游不可用哨兵（502）。
func TestReinstallOptionsBadPayloadIs502(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"unexpected":true}`)
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{target: targetForReinstallUpstream(up)}

	_, err := uc.List(context.Background(), 1, 7)
	if err == nil {
		t.Fatal("形状不合约定必须报错（不得返回空列表）")
	}
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("应为 ErrUpstreamUnavailable，实际 %v", err)
	}
}

// TestReinstallOptionsOtherUserIs404 越权 → ErrNotOwned（HTTP 层 404）。
func TestReinstallOptionsOtherUserIs404(t *testing.T) {
	uc := newReinstallOptionsUC(t)
	if _, err := uc.List(context.Background(), 1, 999); !errors.Is(err, ErrNotOwned) {
		t.Fatalf("应为 ErrNotOwned，实际 %v", err)
	}
}

// TestReinstallOptionsNotFound 服务不存在 → ErrServiceNotFound。
func TestReinstallOptionsNotFound(t *testing.T) {
	uc := newReinstallOptionsUC(t)
	if _, err := uc.List(context.Background(), 42, 7); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("应为 ErrServiceNotFound，实际 %v", err)
	}
}

// TestReinstallOptionsRepositoryError 仓储故障原样上抛（HTTP 层 500）。
func TestReinstallOptionsRepositoryError(t *testing.T) {
	repo := newMemServices(testService(1))
	repo.getErr = errors.New("db down")
	uc := newReinstallOptionsUC(t)
	uc.services = repo

	_, err := uc.List(context.Background(), 1, 7)
	if err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("仓储错误应上抛，实际 %v", err)
	}
}

// TestReinstallOptionsUpstreamNotConfigured 无上游目标 → ErrUpstreamNotConfigured（503）。
func TestReinstallOptionsUpstreamNotConfigured(t *testing.T) {
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{err: ErrUpstreamNotConfigured}
	if _, err := uc.List(context.Background(), 1, 7); !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
}

// TestReinstallOptionsEmptyHostIsNotConfigured 目标缺 host → 未配置而不是发空路径。
func TestReinstallOptionsEmptyHostIsNotConfigured(t *testing.T) {
	uc := newReinstallOptionsUC(t)
	uc.targets = &stubTargets{target: &UpstreamTarget{
		Config: &plugincall.PluginConfig{ID: 1, BaseURL: "https://x"},
		HostID: "  ",
	}}
	if _, err := uc.List(context.Background(), 1, 7); !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("缺 host 应为未配置，实际 %v", err)
	}
}

// ── 执行重装：成功 ─────────────────────────────────────────────────────

// TestReinstallExecuteSuccess 成功路径：带幂等键调上游、证据链 recorded→success。
func TestReinstallExecuteSuccess(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0,"msg":"ok"}`)
	uc, rec, tg := newReinstallUC(t)
	tg.target = targetForReinstallUpstream(up)

	op, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if op.Status != "pending" {
		t.Fatalf("受理回执的 status 应为 pending（异步动作），实际 %q", op.Status)
	}
	if op.Action != "reinstall" || op.Actor != "client" {
		t.Fatalf("回执字段不符: %+v", op)
	}
	if op.ID == 0 {
		t.Fatalf("回执必须带证据行 ID")
	}

	// 上游收到了正确的路径、方法、幂等键与体。
	if up.gotPath != "/v1/hosts/9001/module/reinstall" {
		t.Fatalf("上游路径不符: %s", up.gotPath)
	}
	if len(up.gotKeys) != 1 || up.gotKeys[0] != "idem-key-0123456789" {
		t.Fatalf("上游必须收到 Idempotency-Key，实际 %v", up.gotKeys)
	}
	if len(up.gotBody) != 1 || !strings.Contains(up.gotBody[0], `"os_id":"101"`) {
		t.Fatalf("上游请求体必须带 os_id，实际 %v", up.gotBody)
	}

	// 证据链：先 recorded，再 success；摘要不含密码。
	if len(rec.started) != 1 {
		t.Fatalf("应写一条证据，实际 %d", len(rec.started))
	}
	if rec.started[0].Action != "reinstall" {
		t.Fatalf("证据 action 不符: %s", rec.started[0].Action)
	}
	if !strings.Contains(string(rec.started[0].RequestMeta), `"image_id":"101"`) {
		t.Fatalf("证据摘要应含镜像 ID: %s", rec.started[0].RequestMeta)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptSuccess {
		t.Fatalf("证据应收敛为 success，实际 %+v", rec.finish)
	}
	if rec.finish[0].errCode != nil {
		t.Fatalf("成功时不应带 error_code")
	}
}

// TestReinstallExecuteTrimsImageID image_id 前后空白被归一。
func TestReinstallExecuteTrimsImageID(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	uc, _, tg := newReinstallUC(t)
	tg.target = targetForReinstallUpstream(up)

	if _, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "  101  ", IdempotencyKey: "idem-key-0123456789",
	}); err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if !strings.Contains(up.gotBody[0], `"os_id":"101"`) {
		t.Fatalf("image_id 应被 trim，实际 %q", up.gotBody[0])
	}
}

// ── 执行重装：入参校验 ─────────────────────────────────────────────────

// TestReinstallExecuteMissingImageID 缺 image_id → 422。
func TestReinstallExecuteMissingImageID(t *testing.T) {
	uc, rec, _ := newReinstallUC(t)
	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "  ", IdempotencyKey: "idem-key-0123456789",
	})
	if !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("缺 image_id 应为 422，实际 %v", err)
	}
	if len(rec.started) != 0 {
		t.Fatal("入参非法不得留下证据行")
	}
}

// TestReinstallExecuteRejectsRootPassword 上游不支持的 root_password → 显式 422。
func TestReinstallExecuteRejectsRootPassword(t *testing.T) {
	uc, rec, tg := newReinstallUC(t)
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	tg.target = targetForReinstallUpstream(up)

	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101",
		RootPassword: "S3cret-Pass", IdempotencyKey: "idem-key-0123456789",
	})
	if !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("root_password 应显式 422，实际 %v", err)
	}
	// **绝不能**把密码发到上游或写进证据链。
	if up.calls != 0 {
		t.Fatalf("拒绝的请求不得触达上游，实际调用 %d 次", up.calls)
	}
	if len(rec.started) != 0 {
		t.Fatal("拒绝的请求不得留下证据行")
	}
	if strings.Contains(err.Error(), "S3cret-Pass") {
		t.Fatalf("错误信息不得回显密码: %v", err)
	}
}

// TestReinstallExecuteRejectsSSHKeyID 上游不支持的 ssh_key_id → 显式 422。
func TestReinstallExecuteRejectsSSHKeyID(t *testing.T) {
	uc, _, tg := newReinstallUC(t)
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	tg.target = targetForReinstallUpstream(up)

	keyID := "ssh-key-1"
	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101",
		SSHKeyID: &keyID, IdempotencyKey: "idem-key-0123456789",
	})
	if !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("ssh_key_id 应显式 422，实际 %v", err)
	}
	if up.calls != 0 {
		t.Fatal("拒绝的请求不得触达上游")
	}
}

// TestReinstallExecuteAllowsNullSSHKeyID 显式 null / 空串视为「不指定」，不拒绝。
func TestReinstallExecuteAllowsNullSSHKeyID(t *testing.T) {
	empty := "  "
	for name, keyID := range map[string]*string{"nil": nil, "blank": &empty} {
		t.Run(name, func(t *testing.T) {
			up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
			uc, _, tg := newReinstallUC(t)
			tg.target = targetForReinstallUpstream(up)
			if _, err := uc.Execute(context.Background(), &ReinstallInput{
				ServiceID: 1, UserID: 7, ImageID: "101",
				SSHKeyID: keyID, IdempotencyKey: "idem-key-0123456789",
			}); err != nil {
				t.Fatalf("不指定 SSH 密钥应放行，实际 %v", err)
			}
		})
	}
}

// TestReinstallExecuteMissingIdempotencyKey 缺幂等键 → 422，且不触达上游。
func TestReinstallExecuteMissingIdempotencyKey(t *testing.T) {
	uc, rec, tg := newReinstallUC(t)
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	tg.target = targetForReinstallUpstream(up)

	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101",
	})
	if !errsHasCode(err, errs.CodePLTIdempotencyKeyInvalid) {
		t.Fatalf("缺幂等键应为 422，实际 %v", err)
	}
	if up.calls != 0 || len(rec.started) != 0 {
		t.Fatal("缺幂等键不得触达上游、不得留证据")
	}
}

// TestReinstallExecuteNilInput nil 入参 → 422。
func TestReinstallExecuteNilInput(t *testing.T) {
	uc, _, _ := newReinstallUC(t)
	if _, err := uc.Execute(context.Background(), nil); !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("nil 入参应为 422，实际 %v", err)
	}
}

// ── 执行重装：身份与归属 ───────────────────────────────────────────────

// TestReinstallExecuteUserIDZeroIs500 claims 缺失是装配错误，必须 500 而不是放行。
func TestReinstallExecuteUserIDZeroIs500(t *testing.T) {
	uc, _, _ := newReinstallUC(t)
	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 0, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if !errsHasCode(err, errs.CodePLTInternal) {
		t.Fatalf("应为 500（claims 解析缺失），实际 %v", err)
	}
}

// TestReinstallExecuteOtherUserIs404 越权 → ErrNotOwned（HTTP 层 404），且不触达上游。
func TestReinstallExecuteOtherUserIs404(t *testing.T) {
	uc, rec, tg := newReinstallUC(t)
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	tg.target = targetForReinstallUpstream(up)

	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 999, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("应为 ErrNotOwned，实际 %v", err)
	}
	if up.calls != 0 || len(rec.started) != 0 {
		t.Fatal("越权不得触达上游、不得留证据")
	}
}

// TestReinstallExecuteNotFound 服务不存在 → ErrServiceNotFound。
func TestReinstallExecuteNotFound(t *testing.T) {
	uc, _, _ := newReinstallUC(t)
	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 42, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("应为 ErrServiceNotFound，实际 %v", err)
	}
}

// ── 执行重装：状态闸门 ─────────────────────────────────────────────────

// TestReinstallExecuteStateConflict 非运行中状态一律 409，且不触达上游。
func TestReinstallExecuteStateConflict(t *testing.T) {
	statuses := []ServiceStatus{
		StatusProvisioning, StatusSuspended, StatusTerminated, StatusFailed,
	}
	for _, st := range statuses {
		t.Run(string(st), func(t *testing.T) {
			svc := testService(1)
			svc.Status = st
			up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
			uc, rec, tg := newReinstallUC(t, func(d *ReinstallDeps) {
				d.Services = newMemServices(svc)
			})
			tg.target = targetForReinstallUpstream(up)

			_, err := uc.Execute(context.Background(), &ReinstallInput{
				ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
			})
			if !errsHasCode(err, errs.CodeIDNConflict) {
				t.Fatalf("%s 下重装应 409，实际 %v", st, err)
			}
			if up.calls != 0 {
				t.Fatalf("%s 下不得触达上游", st)
			}
			if len(rec.started) != 0 {
				t.Fatalf("%s 下不得留下证据行", st)
			}
		})
	}
}

// TestReinstallExecuteConcurrentConflict 同服务已有控制台动作 → 409。
func TestReinstallExecuteConcurrentConflict(t *testing.T) {
	uc, rec, tg := newReinstallUC(t)
	guard := NewMemoryActionGuard(fixedClock())
	uc.guard = guard
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	tg.target = targetForReinstallUpstream(up)

	release, ok, err := guard.Acquire(context.Background(), 1, time.Minute)
	if err != nil || !ok {
		t.Fatalf("占用失败: %v %v", ok, err)
	}
	defer release()

	_, execErr := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(execErr, ErrActionInProgress) {
		t.Fatalf("并发动作应为 ErrActionInProgress，实际 %v", execErr)
	}
	if up.calls != 0 || len(rec.started) != 0 {
		t.Fatal("并发冲突不得触达上游、不得留证据")
	}
}

// TestReinstallExecuteReleasesGuardOnSuccess 成功后槽位必须释放（否则后续动作全被阻塞）。
func TestReinstallExecuteReleasesGuardOnSuccess(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	uc, _, tg := newReinstallUC(t)
	tg.target = targetForReinstallUpstream(up)

	for i := 0; i < 2; i++ {
		if _, err := uc.Execute(context.Background(), &ReinstallInput{
			ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
		}); err != nil {
			t.Fatalf("第 %d 次执行失败（槽位未释放？）: %v", i+1, err)
		}
	}
}

// ── 执行重装：上游错误与故障 ───────────────────────────────────────────

// TestReinstallExecuteUpstreamNotConfigured 无上游目标 → 503 哨兵，不写证据。
func TestReinstallExecuteUpstreamNotConfigured(t *testing.T) {
	uc, rec, tg := newReinstallUC(t)
	tg.err = ErrUpstreamNotConfigured

	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
	if len(rec.started) != 0 {
		t.Fatal("未配置上游时不得留下证据行")
	}
}

// TestReinstallExecuteUpstreamErrorMapping 上游 4xx/5xx 分类 + 证据落 failed。
func TestReinstallExecuteUpstreamErrorMapping(t *testing.T) {
	cases := map[string]struct {
		status int
		want   error
		code   string
	}{
		"5xx→unavailable": {http.StatusInternalServerError, plugincall.ErrUpstreamUnavailable, "upstream_unavailable"},
		"4xx→rejected":    {http.StatusBadRequest, plugincall.ErrUpstreamRejected, "upstream_rejected"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			up := newReinstallUpstream(t, tc.status, `{"code":1}`)
			uc, rec, tg := newReinstallUC(t)
			tg.target = targetForReinstallUpstream(up)

			_, err := uc.Execute(context.Background(), &ReinstallInput{
				ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("应为 %v，实际 %v", tc.want, err)
			}
			if len(rec.finish) != 1 || rec.finish[0].status != attemptFailed {
				t.Fatalf("证据应落 failed，实际 %+v", rec.finish)
			}
			if rec.finish[0].errCode == nil || *rec.finish[0].errCode != tc.code {
				t.Fatalf("证据 error_code 应为 %q，实际 %v", tc.code, rec.finish[0].errCode)
			}
		})
	}
}

// TestReinstallExecuteRecorderStartFails 证据写入失败 → 500，且不触达上游。
func TestReinstallExecuteRecorderStartFails(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	uc, rec, tg := newReinstallUC(t)
	rec.startErr = errors.New("insert failed")
	tg.target = targetForReinstallUpstream(up)

	_, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if err == nil {
		t.Fatal("证据写入失败必须报错")
	}
	if up.calls != 0 {
		t.Fatal("证据失败时不得触达上游（先落库后调用）")
	}
}

// TestReinstallExecuteFinishFailureDoesNotFailRequest 证据落定失败不改变已发生的事实。
func TestReinstallExecuteFinishFailureDoesNotFailRequest(t *testing.T) {
	up := newReinstallUpstream(t, http.StatusOK, `{"code":0}`)
	uc, rec, tg := newReinstallUC(t)
	rec.finishErr = errors.New("update failed")
	tg.target = targetForReinstallUpstream(up)

	op, err := uc.Execute(context.Background(), &ReinstallInput{
		ServiceID: 1, UserID: 7, ImageID: "101", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("证据落定失败不应让请求失败（上游已执行）: %v", err)
	}
	if op == nil || op.ID == 0 {
		t.Fatal("仍应返回受理回执")
	}
}

// ── 镜像归一 ───────────────────────────────────────────────────────────

// TestNormalizeOSFamily 只认明确的 linux/windows，其余一律 other。
func TestNormalizeOSFamily(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"linux"}, OSFamilyLinux},
		{[]string{"  Windows  "}, OSFamilyWindows},
		{[]string{"win"}, OSFamilyWindows},
		{[]string{"CentOS 7"}, OSFamilyOther},
		{[]string{"", "linux"}, OSFamilyLinux}, // 前一个为空则看后一个
		{[]string{"freebsd"}, OSFamilyOther},
		{nil, OSFamilyOther},
	}
	for _, tc := range cases {
		if got := normalizeOSFamily(tc.in...); got != tc.want {
			t.Errorf("normalizeOSFamily(%v) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

// TestNormalizeOSArch 架构归一；未知返回空串。
func TestNormalizeOSArch(t *testing.T) {
	cases := map[string]string{
		"x86_64":  OSArchX8664,
		"amd64":   OSArchX8664,
		"x64":     OSArchX8664,
		"arm64":   OSArchARM64,
		"aarch64": OSArchARM64,
		"mips":    "",
		"":        "",
	}
	for in, want := range cases {
		if got := normalizeOSArch(in); got != want {
			t.Errorf("normalizeOSArch(%q) = %q，期望 %q", in, got, want)
		}
	}
}
