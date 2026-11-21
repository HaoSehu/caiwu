package services

// 电源动作与密码重置的用例层测试。
//
// 覆盖四类必需路径（成功 / 未认证 / 越权 / 状态冲突或参数非法 / 仓储故障），
// 外加本批**最关键的两条不变量**：
//
//  1. **变更类调用必须带 Idempotency-Key**——用真实 httptest 上游断言请求头，
//     而不是只断言「我们传了参数」：插件看到的是头，不是我们的结构体。
//  2. **密码明文不进证据链**——断言 request_meta_json 里没有密码子串。
//
// 用真实 `plugincall.Client` + httptest 上游，而不是 mock 掉 Client：
// 本批的全部价值在「真的发出了一个带凭据/幂等键的请求」，mock 掉它测的只是
// 自己写的假实现。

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

// ── 替身 ───────────────────────────────────────────────────────────────

// stubTargets 是 UpstreamTargetReader 的替身。
type stubTargets struct {
	target *UpstreamTarget
	err    error
}

func (s *stubTargets) ResolveTarget(context.Context, uint64) (*UpstreamTarget, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.target, nil
}

// stubRecorder 是 OperationRecorder 的替身，记录全部写入。
type stubRecorder struct {
	mu        sync.Mutex
	started   []*OperationRecord
	startErr  error
	finish    []finishCall
	finishErr error
	nextID    uint64
}

type finishCall struct {
	id      uint64
	status  string
	errCode *string
	errMsg  *string
}

func (s *stubRecorder) Start(_ context.Context, rec *OperationRecord) (uint64, error) {
	if s.startErr != nil {
		return 0, s.startErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, rec)
	s.nextID++
	return s.nextID, nil
}

func (s *stubRecorder) Finish(_ context.Context, id uint64, status string, code, msg *string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finish = append(s.finish, finishCall{id: id, status: status, errCode: code, errMsg: msg})
	return s.finishErr
}

// noSecrets 是「插件无凭据要求」的 SecretResolver。
type noSecrets struct{}

func (noSecrets) Resolve(context.Context, uint64) (string, error) { return "", nil }

// ── 上游夹具 ───────────────────────────────────────────────────────────

// upstreamStub 是一个可编排的插件上游。
type upstreamStub struct {
	*httptest.Server
	mu      sync.Mutex
	gotPath string
	gotKeys []string
	gotBody []string
	status  int
}

// newUpstreamStub 启动一个记录请求细节的假插件。
func newUpstreamStub(t *testing.T, status int) *upstreamStub {
	t.Helper()
	u := &upstreamStub{status: status}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		u.mu.Lock()
		u.gotPath = r.URL.Path
		u.gotKeys = append(u.gotKeys, r.Header.Get("Idempotency-Key"))
		u.gotBody = append(u.gotBody, string(buf[:n]))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(`{"code":0,"data":{"ok":true}}`))
	}))
	t.Cleanup(u.Close)
	return u
}

// targetFor 构造一个指向该上游的解析结果。
func targetFor(u *upstreamStub) *UpstreamTarget {
	return &UpstreamTarget{
		Config:      &plugincall.PluginConfig{ID: 11, Key: "zjmf", BaseURL: u.URL},
		HostID:      "9001",
		ProviderKey: "zjmf",
	}
}

// newTestPluginClient 用真实 plugincall.Client 指向 httptest 上游。
func newTestPluginClient(t *testing.T) *plugincall.Client {
	t.Helper()
	c, err := plugincall.NewClient(plugincall.Options{Secrets: noSecrets{}})
	if err != nil {
		t.Fatalf("构造 plugincall.Client: %v", err)
	}
	return c
}

// newPowerUseCase 构造一个依赖齐备的电源用例。
func newPowerUseCase(t *testing.T, opts ...func(*PowerDeps)) (*PowerUseCase, *stubRecorder, *stubTargets) {
	t.Helper()
	rec := &stubRecorder{}
	tg := &stubTargets{}
	deps := &PowerDeps{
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
	uc, err := NewPowerUseCase(deps)
	if err != nil {
		t.Fatalf("构造电源用例: %v", err)
	}
	return uc, rec, tg
}

// ── 构造器 ─────────────────────────────────────────────────────────────

// TestNewPowerUseCaseRejectsNilDeps 任一依赖为 nil 都必须在构造期失败。
func TestNewPowerUseCaseRejectsNilDeps(t *testing.T) {
	ok := &PowerDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Recorder: &stubRecorder{},
		Client:   mustTestClient(t),
		Guard:    NewMemoryActionGuard(nil),
	}
	cases := map[string]func(*PowerDeps){
		"nil deps": nil,
		"services": func(d *PowerDeps) { d.Services = nil },
		"targets":  func(d *PowerDeps) { d.Targets = nil },
		"recorder": func(d *PowerDeps) { d.Recorder = nil },
		"client":   func(d *PowerDeps) { d.Client = nil },
		"guard":    func(d *PowerDeps) { d.Guard = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var deps *PowerDeps
			if mutate != nil {
				cp := *ok
				deps = &cp
				mutate(deps)
			}
			if _, err := NewPowerUseCase(deps); err == nil {
				t.Fatalf("期望构造失败，实际成功")
			}
		})
	}
}

func mustTestClient(t *testing.T) *plugincall.Client {
	t.Helper()
	return newTestPluginClient(t)
}

// ── 动作解析 ───────────────────────────────────────────────────────────

// TestParsePowerAction 闭集内外的解析与上游名映射。
func TestParsePowerAction(t *testing.T) {
	good := []struct {
		raw      string
		want     PowerAction
		upstream string
	}{
		{"start", PowerStart, "on"},
		{" Stop ", PowerStop, "off"},
		{"RESTART", PowerRestart, "reboot"},
		{"hard_stop", PowerHardStop, "hard_off"},
	}
	for _, tc := range good {
		got, err := ParsePowerAction(tc.raw)
		if err != nil {
			t.Fatalf("%q 应合法: %v", tc.raw, err)
		}
		if got != tc.want || got.UpstreamAction() != tc.upstream {
			t.Fatalf("%q → %q/%q，期望 %q/%q",
				tc.raw, got, got.UpstreamAction(), tc.want, tc.upstream)
		}
	}
	for _, bad := range []string{"", "shutdown", "on", "reboot", "hard", "stop; DROP"} {
		if _, err := ParsePowerAction(bad); err == nil {
			t.Fatalf("%q 应被拒绝", bad)
		} else if !errsHasCode(err, errs.CodePLTValidationFailed) {
			t.Fatalf("%q 的错误码应为 422，实际 %v", bad, err)
		}
	}
}

// ── 电源动作：成功 ─────────────────────────────────────────────────────

// TestPowerExecuteSuccess 成功路径：带幂等键调上游、证据链 recorded→success。
func TestPowerExecuteSuccess(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPowerUseCase(t)
	tg.target = targetFor(up)

	op, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("执行失败: %v", err)
	}
	if op.Status != "pending" {
		t.Fatalf("受理回执的 status 应为 pending（异步动作），实际 %q", op.Status)
	}
	if op.Action != "start" || op.Actor != "client" {
		t.Fatalf("回执字段不符: %+v", op)
	}
	if op.ID == 0 {
		t.Fatalf("回执必须带证据行 ID")
	}

	// 上游收到了正确的路径与幂等键。
	if got := up.gotPath; got != "/v1/hosts/9001/module/on" {
		t.Fatalf("上游路径不符: %s", got)
	}
	if len(up.gotKeys) != 1 || up.gotKeys[0] != "idem-key-0123456789" {
		t.Fatalf("上游必须收到 Idempotency-Key，实际 %v", up.gotKeys)
	}

	// 证据链：先 recorded，再 success。
	if len(rec.started) != 1 {
		t.Fatalf("应写一条证据，实际 %d", len(rec.started))
	}
	if rec.started[0].Action != "power.start" {
		t.Fatalf("证据 action 不符: %s", rec.started[0].Action)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptSuccess {
		t.Fatalf("证据应收敛为 success，实际 %+v", rec.finish)
	}
	if rec.finish[0].errCode != nil {
		t.Fatalf("成功时不应带 error_code")
	}
}

// TestPowerExecuteSendsUpstreamActionName 契约名与上游名的映射逐项验证。
func TestPowerExecuteSendsUpstreamActionName(t *testing.T) {
	cases := map[string]string{
		"start":     "/v1/hosts/9001/module/on",
		"stop":      "/v1/hosts/9001/module/off",
		"restart":   "/v1/hosts/9001/module/reboot",
		"hard_stop": "/v1/hosts/9001/module/hard_off",
	}
	for action, wantPath := range cases {
		t.Run(action, func(t *testing.T) {
			up := newUpstreamStub(t, http.StatusOK)
			uc, _, tg := newPowerUseCase(t)
			tg.target = targetFor(up)
			if _, err := uc.Execute(context.Background(), &PowerInput{
				ServiceID: 1, UserID: 7, Action: action, IdempotencyKey: "idem-key-0123456789",
			}); err != nil {
				t.Fatalf("执行失败: %v", err)
			}
			if up.gotPath != wantPath {
				t.Fatalf("上游路径 %s，期望 %s", up.gotPath, wantPath)
			}
		})
	}
}

// ── 电源动作：鉴权与归属 ───────────────────────────────────────────────

// TestPowerExecuteUserIDZeroIs500 claims 缺失是装配错误，必须 500 而不是放行。
func TestPowerExecuteUserIDZeroIs500(t *testing.T) {
	uc, _, tg := newPowerUseCase(t)
	tg.target = targetFor(newUpstreamStub(t, http.StatusOK))

	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 0, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if err == nil {
		t.Fatalf("userID=0 必须拒绝")
	}
	if !errsHasCode(err, errs.CodePLTInternal) {
		t.Fatalf("应为 500（claims 解析缺失），实际 %v", err)
	}
}

// TestPowerExecuteOtherUserIs404 越权返回 ErrNotOwned（HTTP 层映射 404）。
func TestPowerExecuteOtherUserIs404(t *testing.T) {
	uc, rec, tg := newPowerUseCase(t)
	tg.target = targetFor(newUpstreamStub(t, http.StatusOK))

	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 999, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("应为 ErrNotOwned，实际 %v", err)
	}
	if len(rec.started) != 0 {
		t.Fatalf("越权时不得写证据，也不得调用上游")
	}
}

// TestPowerExecuteNotFound 服务不存在。
func TestPowerExecuteNotFound(t *testing.T) {
	uc, _, _ := newPowerUseCase(t, func(d *PowerDeps) {
		d.Services = newMemServices() // 空库
	})
	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("应为 ErrServiceNotFound，实际 %v", err)
	}
}

// ── 电源动作：状态与参数 ───────────────────────────────────────────────

// TestPowerExecuteStateConflict 非 active 状态一律 409。
func TestPowerExecuteStateConflict(t *testing.T) {
	for _, st := range []ServiceStatus{StatusProvisioning, StatusSuspended, StatusTerminated, StatusFailed} {
		t.Run(string(st), func(t *testing.T) {
			svc := testService(1)
			svc.Status = st
			uc, _, tg := newPowerUseCase(t, func(d *PowerDeps) {
				d.Services = newMemServices(svc)
			})
			tg.target = targetFor(newUpstreamStub(t, http.StatusOK))
			_, err := uc.Execute(context.Background(), &PowerInput{
				ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
			})
			if !errsHasCode(err, errs.CodeIDNConflict) {
				t.Fatalf("状态 %s 应 409，实际 %v", st, err)
			}
		})
	}
}

// TestPowerExecuteMissingIdempotencyKey 缺幂等键必须 422，且不触达上游。
func TestPowerExecuteMissingIdempotencyKey(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPowerUseCase(t)
	tg.target = targetFor(up)

	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start",
	})
	if !errsHasCode(err, errs.CodePLTIdempotencyKeyInvalid) {
		t.Fatalf("缺幂等键应 422，实际 %v", err)
	}
	if up.gotPath != "" || len(rec.started) != 0 {
		t.Fatalf("缺幂等键时不得调用上游、不得写证据")
	}
}

// TestPowerExecuteConcurrentConflict 同服务并发第二个动作 409。
func TestPowerExecuteConcurrentConflict(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, _, tg := newPowerUseCase(t)
	tg.target = targetFor(up)

	release, ok, err := uc.guard.Acquire(context.Background(), 1, time.Minute)
	if err != nil || !ok {
		t.Fatalf("首次占用应成功: %v / %v", ok, err)
	}
	defer release()

	_, err = uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrActionInProgress) {
		t.Fatalf("应为 ErrActionInProgress（409），实际 %v", err)
	}
}

// TestMemoryActionGuardReleaseIsOwnerScoped 释放只删自己那条。
func TestMemoryActionGuardReleaseIsOwnerScoped(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	g := NewMemoryActionGuard(clock)

	release1, ok, err := g.Acquire(context.Background(), 5, time.Second)
	if err != nil || !ok {
		t.Fatalf("首次占用失败: %v %v", ok, err)
	}
	// 时间前进越过 TTL，第二个持有者占用同一服务。
	now = now.Add(2 * time.Second)
	release2, ok, err := g.Acquire(context.Background(), 5, time.Second)
	if err != nil || !ok {
		t.Fatalf("过期后应可重新占用: %v %v", ok, err)
	}
	// 第一个持有者迟到的 release 不能清掉第二个的槽位。
	release1()
	if _, ok, _ := g.Acquire(context.Background(), 5, time.Second); ok {
		t.Fatalf("前一个持有者的 release 不应清除新持有者的槽位")
	}
	release2()
	if _, ok, _ := g.Acquire(context.Background(), 5, time.Second); !ok {
		t.Fatalf("正常释放后应可再次占用")
	}
}

// ── 电源动作：上游故障映射 ─────────────────────────────────────────────

// TestPowerExecuteUpstreamNotConfigured 无目标 → ErrUpstreamNotConfigured（503）。
func TestPowerExecuteUpstreamNotConfigured(t *testing.T) {
	uc, _, tg := newPowerUseCase(t, func(d *PowerDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
	_ = tg
}

// TestPowerExecuteEmptyBaseURLIsNotConfigured 解析出空 base_url 同样是「未配置」。
func TestPowerExecuteEmptyBaseURLIsNotConfigured(t *testing.T) {
	uc, _, tg := newPowerUseCase(t)
	tg.target = &UpstreamTarget{Config: &plugincall.PluginConfig{ID: 11}, HostID: "9001"}
	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("空 base_url 应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
}

// TestPowerExecuteUpstreamErrorMapping 5xx → ErrUpstreamUnavailable、4xx → ErrUpstreamRejected。
func TestPowerExecuteUpstreamErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"5xx", http.StatusBadGateway, plugincall.ErrUpstreamUnavailable},
		{"4xx", http.StatusBadRequest, plugincall.ErrUpstreamRejected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstreamStub(t, tc.status)
			uc, rec, tg := newPowerUseCase(t)
			tg.target = targetFor(up)
			_, err := uc.Execute(context.Background(), &PowerInput{
				ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("应为 %v，实际 %v", tc.want, err)
			}
			if len(rec.finish) != 1 || rec.finish[0].status != attemptFailed {
				t.Fatalf("失败也要落定证据为 failed，实际 %+v", rec.finish)
			}
			if rec.finish[0].errCode == nil || *rec.finish[0].errCode == "" {
				t.Fatalf("失败证据必须带 error_code")
			}
		})
	}
}

// TestPowerExecuteRecorderStartFails 证据写不进去 → 500，且不调用上游。
func TestPowerExecuteRecorderStartFails(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPowerUseCase(t)
	tg.target = targetFor(up)
	rec.startErr = errors.New("db down")

	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if err == nil {
		t.Fatalf("证据写入失败必须拒绝")
	}
	if up.gotPath != "" {
		t.Fatalf("证据写不进去时不得调用上游")
	}
}

// TestPowerExecuteFinishFailureDoesNotFailRequest 证据落定失败不改变「已受理」。
func TestPowerExecuteFinishFailureDoesNotFailRequest(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPowerUseCase(t)
	tg.target = targetFor(up)
	rec.finishErr = errors.New("db down")

	op, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("证据落定失败不应让请求失败: %v", err)
	}
	if op.Status != "pending" {
		t.Fatalf("回执仍应为 pending")
	}
}

// TestPowerExecuteInactiveServiceRejected 服务状态非 active 时不写证据、不调上游。
func TestPowerExecuteInactiveServiceNoSideEffects(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusTerminated
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPowerUseCase(t, func(d *PowerDeps) {
		d.Services = newMemServices(svc)
	})
	tg.target = targetFor(up)
	_, _ = uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if up.gotPath != "" || len(rec.started) != 0 {
		t.Fatalf("状态冲突时不得有副作用")
	}
}

// TestPowerRepositoryErrorIs500 仓储故障必须上抛（HTTP 层归一 500）。
func TestPowerRepositoryErrorIs500(t *testing.T) {
	repo := newMemServices(testService(1))
	repo.getErr = errors.New("db down")
	uc, _, _ := newPowerUseCase(t, func(d *PowerDeps) {
		d.Services = repo
	})
	_, err := uc.Execute(context.Background(), &PowerInput{
		ServiceID: 1, UserID: 7, Action: "start", IdempotencyKey: "idem-key-0123456789",
	})
	if err == nil {
		t.Fatalf("仓储故障必须返回错误")
	}
	if errsHasCode(err, errs.CodePLTNotFound) {
		t.Fatalf("仓储故障不能被归一成 404")
	}
}

// ── 改密 ───────────────────────────────────────────────────────────────

// newPasswordUseCase 构造一个依赖齐备的改密用例。
func newPasswordUseCase(t *testing.T, opts ...func(*PasswordResetDeps)) (*PasswordResetUseCase, *stubRecorder, *stubTargets) {
	t.Helper()
	rec := &stubRecorder{}
	tg := &stubTargets{}
	deps := &PasswordResetDeps{
		Services: newMemServices(testService(1)),
		Targets:  tg,
		Recorder: rec,
		Client:   newTestPluginClient(t),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewPasswordResetUseCase(deps)
	if err != nil {
		t.Fatalf("构造改密用例: %v", err)
	}
	return uc, rec, tg
}

// TestPasswordResetSuccess 成功路径：上游收到密码、证据链不含密码。
func TestPasswordResetSuccess(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPasswordUseCase(t)
	tg.target = targetFor(up)

	res, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 7, Username: "root",
		Password: "S3cret-Pass", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("改密失败: %v", err)
	}
	if res.Password != "S3cret-Pass" || res.Username != "root" {
		t.Fatalf("回执不符: %+v", res)
	}
	if up.gotPath != "/v1/hosts/9001/module/repassword" {
		t.Fatalf("上游路径不符: %s", up.gotPath)
	}
	if !strings.Contains(up.gotBody[0], `"password":"S3cret-Pass"`) {
		t.Fatalf("上游应收到密码，实际 %s", up.gotBody[0])
	}
	if up.gotKeys[0] != "idem-key-0123456789" {
		t.Fatalf("改密也必须带幂等键，实际 %q", up.gotKeys[0])
	}
	// **关键**：证据链里不能出现密码。
	for _, r := range rec.started {
		if strings.Contains(string(r.RequestMeta), "S3cret-Pass") {
			t.Fatalf("证据链泄露了密码: %s", r.RequestMeta)
		}
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptSuccess {
		t.Fatalf("证据应收敛为 success，实际 %+v", rec.finish)
	}
}

// TestPasswordResetGeneratesWhenBlank 留空由服务端生成（16 位、无易混字符）。
func TestPasswordResetGeneratesWhenBlank(t *testing.T) {
	up := newUpstreamStub(t, http.StatusOK)
	uc, rec, tg := newPasswordUseCase(t)
	tg.target = targetFor(up)

	res, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 7, Username: "root", IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("改密失败: %v", err)
	}
	if len(res.Password) != generatedPwLen {
		t.Fatalf("生成密码长度应为 %d，实际 %d", generatedPwLen, len(res.Password))
	}
	for _, ch := range res.Password {
		if !strings.ContainsRune(passwordCharset, ch) {
			t.Fatalf("生成密码含字符集外字符 %q", ch)
		}
	}
	// 上游收到的就是生成的密码（用户拿到的与生效的一致）。
	if !strings.Contains(up.gotBody[0], res.Password) {
		t.Fatalf("上游收到的密码与响应不一致")
	}
	// 证据链标记「由服务端生成」，但不含密码。
	if !strings.Contains(string(rec.started[0].RequestMeta), `"generated":true`) {
		t.Fatalf("证据应标记 generated=true: %s", rec.started[0].RequestMeta)
	}
}

// TestPasswordResetValidation 用户名/密码长度/幂等键三类参数校验。
func TestPasswordResetValidation(t *testing.T) {
	cases := []struct {
		name string
		in   *PasswordResetInput
		code errs.Code
	}{
		{"空用户名", &PasswordResetInput{ServiceID: 1, UserID: 7, Username: "  ", IdempotencyKey: "idem-key-0123456789"}, errs.CodePLTValidationFailed},
		{"用户名过长", &PasswordResetInput{ServiceID: 1, UserID: 7, Username: strings.Repeat("a", 65), IdempotencyKey: "idem-key-0123456789"}, errs.CodePLTValidationFailed},
		{"密码过短", &PasswordResetInput{ServiceID: 1, UserID: 7, Username: "root", Password: "short", IdempotencyKey: "idem-key-0123456789"}, errs.CodePLTValidationFailed},
		{"密码过长", &PasswordResetInput{ServiceID: 1, UserID: 7, Username: "root", Password: strings.Repeat("x", 65), IdempotencyKey: "idem-key-0123456789"}, errs.CodePLTValidationFailed},
		{"缺幂等键", &PasswordResetInput{ServiceID: 1, UserID: 7, Username: "root", Password: "S3cret-Pass"}, errs.CodePLTIdempotencyKeyInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newUpstreamStub(t, http.StatusOK)
			uc, rec, tg := newPasswordUseCase(t)
			tg.target = targetFor(up)
			_, err := uc.Reset(context.Background(), tc.in)
			if !errsHasCode(err, tc.code) {
				t.Fatalf("应为 %s，实际 %v", tc.code, err)
			}
			if up.gotPath != "" || len(rec.started) != 0 {
				t.Fatalf("参数非法时不得有副作用")
			}
		})
	}
}

// TestPasswordResetOtherUserIs404 越权。
func TestPasswordResetOtherUserIs404(t *testing.T) {
	uc, _, tg := newPasswordUseCase(t)
	tg.target = targetFor(newUpstreamStub(t, http.StatusOK))
	_, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 999, Username: "root", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("应为 ErrNotOwned，实际 %v", err)
	}
}

// TestPasswordResetStateConflict 非 active 状态 409。
func TestPasswordResetStateConflict(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusSuspended
	uc, _, tg := newPasswordUseCase(t, func(d *PasswordResetDeps) {
		d.Services = newMemServices(svc)
	})
	tg.target = targetFor(newUpstreamStub(t, http.StatusOK))
	_, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 7, Username: "root", IdempotencyKey: "idem-key-0123456789",
	})
	if !errsHasCode(err, errs.CodeIDNConflict) {
		t.Fatalf("应为 409，实际 %v", err)
	}
}

// TestPasswordResetUpstreamFailure 上游 5xx → ErrUpstreamUnavailable，证据记 failed。
func TestPasswordResetUpstreamFailure(t *testing.T) {
	up := newUpstreamStub(t, http.StatusInternalServerError)
	uc, rec, tg := newPasswordUseCase(t)
	tg.target = targetFor(up)
	_, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 7, Username: "root", Password: "S3cret-Pass",
		IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("应为 ErrUpstreamUnavailable，实际 %v", err)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptFailed {
		t.Fatalf("证据应为 failed，实际 %+v", rec.finish)
	}
	// 失败时也不得把密码写进证据。
	if rec.finish[0].errMsg == nil || strings.Contains(*rec.finish[0].errMsg, "S3cret-Pass") {
		t.Fatalf("错误摘要不得包含密码")
	}
}

// TestGeneratePasswordUniqueness 生成器不应产生明显重复（16 位、10 次采样）。
func TestGeneratePasswordUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 10; i++ {
		pw, err := generatePassword(generatedPwLen)
		if err != nil {
			t.Fatalf("生成失败: %v", err)
		}
		if seen[pw] {
			t.Fatalf("生成器出现重复密码（熵源异常）")
		}
		seen[pw] = true
	}
	if _, err := generatePassword(0); err == nil {
		t.Fatalf("长度 0 应被拒绝")
	}
}

// TestPasswordResetMissingTargetIsNotConfigured 无上游目标 → 503 语义。
func TestPasswordResetMissingTargetIsNotConfigured(t *testing.T) {
	uc, _, _ := newPasswordUseCase(t, func(d *PasswordResetDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	_, err := uc.Reset(context.Background(), &PasswordResetInput{
		ServiceID: 1, UserID: 7, Username: "root", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("应为 ErrUpstreamNotConfigured，实际 %v", err)
	}
}

// TestPowerExecuteNilInput nil 入参。
func TestPowerExecuteNilInput(t *testing.T) {
	uc, _, _ := newPowerUseCase(t)
	if _, err := uc.Execute(context.Background(), nil); !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("nil 入参应 422，实际 %v", err)
	}
	if _, err := newPasswordUCMust(t).Reset(context.Background(), nil); !errsHasCode(err, errs.CodePLTValidationFailed) {
		t.Fatalf("nil 入参应 422，实际 %v", err)
	}
}

func newPasswordUCMust(t *testing.T) *PasswordResetUseCase {
	t.Helper()
	uc, _, _ := newPasswordUseCase(t)
	return uc
}

// 编译期断言：替身满足契约（防止签名漂移）。
var (
	_ UpstreamTargetReader = (*stubTargets)(nil)
	_ OperationRecorder    = (*stubRecorder)(nil)
	_ ActionGuard          = (*MemoryActionGuard)(nil)
)

// errsHasCode 断言错误的业务码（errs 包没有 Is，用 As 提取后比对）。
func errsHasCode(err error, code errs.Code) bool {
	e := errs.As(err)
	return e != nil && e.Code == code
}
