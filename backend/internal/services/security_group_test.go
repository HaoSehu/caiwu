package services

// 安全组域层测试。
//
// 重点不是「能解析 JSON」，而是**安全不变量**：
//
//   - 第二层归属校验：gid 不在该服务的组列表里 → 404，且**不发出**任何变更请求；
//   - 列表拉取失败时**不执行**变更（无法确认归属即不能操作）；
//   - 变更类动作缺幂等键 → 422，且**先于**上游调用（无副作用）；
//   - 三个变更动作都先落证据、再调用、后落定；
//   - 上游响应不合约定 → 502，不伪造空对象；
//   - gid 白名单拦截路径穿越（`../`、`/`）。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// ── 替身扩展：按路径返回不同响应 ───────────────────────────────────────

// sgUpstream 是一个能按「方法 + 路径」编排响应的假上游。
//
// 比 power_test.go 的 `upstreamStub` 多一层路由表：安全组用例一次请求会
// 先 GET 列表（归属校验）再 POST 变更，单一固定响应无法覆盖。
type sgUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	routes map[string]sgRoute
	// calls 记录「方法 + 路径」序列，用于证明某些调用**没有发生**。
	calls []string
	// idemKeys 记录每次请求带的幂等键。
	idemKeys []string
	// bodies 记录请求体。
	bodies []string
}

// sgRoute 是一条上游响应。
type sgRoute struct {
	status int
	body   string
}

// newSGUpstream 启动一个按路由表应答的假插件。
func newSGUpstream(t *testing.T, routes map[string]sgRoute) *sgUpstream {
	t.Helper()
	u := &sgUpstream{routes: routes}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
		key := r.Method + " " + r.URL.Path
		u.mu.Lock()
		u.calls = append(u.calls, key)
		if idem := r.Header.Get("Idempotency-Key"); idem != "" {
			u.idemKeys = append(u.idemKeys, idem)
		}
		u.bodies = append(u.bodies, string(buf))
		route, ok := u.routes[key]
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			// 默认 404：漏配路由时宁可让用例看见，而不是拿到一个意外成功的响应。
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route"}`))
			return
		}
		w.WriteHeader(route.status)
		_, _ = w.Write([]byte(route.body))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *sgUpstream) sawCall(want string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.calls {
		if c == want {
			return true
		}
	}
	return false
}

// callCount 返回累计调用数（读锁，避免与 handler goroutine 竞争）。
func (u *sgUpstream) callCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.calls)
}

// idemKeySnapshot 返回幂等键序列的副本（加锁）。
func (u *sgUpstream) idemKeySnapshot() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, len(u.idemKeys))
	copy(out, u.idemKeys)
	return out
}

// callSnapshot 返回调用序列的副本（加锁，供错误信息打印）。
func (u *sgUpstream) callSnapshot() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, len(u.calls))
	copy(out, u.calls)
	return out
}

// bodyAt 返回第 i 次调用的请求体（i 从 0 起）。
func (u *sgUpstream) bodyAt(t *testing.T, i int) string {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if i < 0 || i >= len(u.bodies) {
		t.Fatalf("没有第 %d 次调用的请求体（共 %d 次）", i, len(u.bodies))
	}
	return u.bodies[i]
}

// ── 用例构造 ───────────────────────────────────────────────────────────

func newSecurityGroupUC(t *testing.T, up *sgUpstream, opts ...func(*SecurityGroupDeps)) (
	*SecurityGroupUseCase, *stubRecorder, *stubTargets,
) {
	t.Helper()
	rec := &stubRecorder{}
	tg := &stubTargets{}
	if up != nil {
		tg.target = &UpstreamTarget{
			Config:      &plugincall.PluginConfig{ID: 11, Key: "zjmf", BaseURL: up.URL},
			HostID:      "9001",
			ProviderKey: "zjmf",
		}
	}
	deps := &SecurityGroupDeps{
		Services: newMemServices(testService(1)),
		Targets:  tg,
		Recorder: rec,
		Client:   newTestPluginClient(t),
		Clock:    fixedClock(),
	}
	for _, o := range opts {
		o(deps)
	}
	uc, err := NewSecurityGroupUseCase(deps)
	if err != nil {
		t.Fatalf("构造安全组用例: %v", err)
	}
	return uc, rec, tg
}

// sgGroupsBody 是一条合法列表响应（两个组，第二个已应用）。
const sgGroupsBody = `{"data":[{"id":"g1","name":"web","rule_count":2},
  {"id":"g2","name":"db","description":"数据库组","is_applied":true,"rule_count":1}]}`

// sgRulesBody 是一条合法规则列表。
const sgRulesBody = `{"data":[
  {"id":"r1","direction":"in","protocol":"tcp","port_range":"22","cidr":"0.0.0.0/0","action":"accept"},
  {"id":"r2","direction":"egress","protocol":"any","port_start":1,"port_end":65535,"ip":"10.0.0.0/8","action":"deny"}
]}`

// ── 构造器 ─────────────────────────────────────────────────────────────

// TestNewSecurityGroupUseCaseRejectsNilDeps 任一依赖为 nil 都必须在构造期失败。
func TestNewSecurityGroupUseCaseRejectsNilDeps(t *testing.T) {
	ok := &SecurityGroupDeps{
		Services: newMemServices(testService(1)),
		Targets:  &stubTargets{},
		Recorder: &stubRecorder{},
		Client:   mustTestClient(t),
	}
	cases := map[string]func(*SecurityGroupDeps){
		"nil deps": nil,
		"services": func(d *SecurityGroupDeps) { d.Services = nil },
		"targets":  func(d *SecurityGroupDeps) { d.Targets = nil },
		"recorder": func(d *SecurityGroupDeps) { d.Recorder = nil },
		"client":   func(d *SecurityGroupDeps) { d.Client = nil },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var deps *SecurityGroupDeps
			if mutate != nil {
				cp := *ok
				deps = &cp
				mutate(deps)
			}
			if _, err := NewSecurityGroupUseCase(deps); err == nil {
				t.Fatal("期望构造失败，实际成功")
			}
		})
	}
}

// ── 列表 ───────────────────────────────────────────────────────────────

// TestSecurityGroupListSuccess 已应用的组排在最前，字段正确映射。
func TestSecurityGroupListSuccess(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	groups, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 7})
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("应有 2 个组，实际 %d", len(groups))
	}
	if !groups[0].Applied || groups[0].ID != "g2" {
		t.Errorf("已应用的组应排最前，实际 %+v", groups[0])
	}
	if groups[0].Description == nil || *groups[0].Description != "数据库组" {
		t.Errorf("描述未映射: %+v", groups[0])
	}
	if groups[1].RuleCount != 2 {
		t.Errorf("rule_count 应为 2，实际 %d", groups[1].RuleCount)
	}
}

// TestSecurityGroupListOtherUserIs404 越权 → 404，且**不调用上游**。
func TestSecurityGroupListOtherUserIs404(t *testing.T) {
	up := newSGUpstream(t, nil)
	uc, _, _ := newSecurityGroupUC(t, up)

	_, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 99})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("期望 ErrNotOwned，实际 %v", err)
	}
	if up.callCount() != 0 {
		t.Errorf("越权请求不应触达上游，实际调用 %v", up.callSnapshot())
	}
}

// TestSecurityGroupListTerminatedConflict 终止态 → 409，且不调用上游。
func TestSecurityGroupListTerminatedConflict(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusTerminated
	up := newSGUpstream(t, nil)
	uc, _, _ := newSecurityGroupUC(t, up, func(d *SecurityGroupDeps) {
		d.Services = newMemServices(svc)
	})

	_, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 7})
	mustCode(t, err, errs.CodeIDNConflict)
	if up.callCount() != 0 {
		t.Errorf("状态冲突时不应触达上游，实际 %v", up.callSnapshot())
	}
}

// TestSecurityGroupListMalformedResponseIs502 上游 200 但内容不合约定 → 502。
func TestSecurityGroupListMalformedResponseIs502(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, `<html>oops</html>`},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	_, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 7})
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("期望 ErrUpstreamUnavailable，实际 %v", err)
	}
}

// TestSecurityGroupListSkipsBadRows 单条缺字段只跳过该条。
func TestSecurityGroupListSkipsBadRows(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200,
			`{"data":[{"id":"g1","name":"ok"},{"id":"g2"},{"name":"no-id"}]}`},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	groups, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 7})
	if err != nil {
		t.Fatalf("列表失败: %v", err)
	}
	if len(groups) != 1 || groups[0].ID != "g1" {
		t.Fatalf("应只剩 1 条合法组，实际 %+v", groups)
	}
}

// TestSecurityGroupListNoTargetIs503 无上游目标 → ErrUpstreamNotConfigured。
func TestSecurityGroupListNoTargetIs503(t *testing.T) {
	uc, _, _ := newSecurityGroupUC(t, nil) // 不设 target
	_, err := uc.List(context.Background(), &ListSecurityGroupsInput{ServiceID: 1, UserID: 7})
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("期望 ErrUpstreamNotConfigured，实际 %v", err)
	}
}

// ── 建组 ───────────────────────────────────────────────────────────────

// TestSecurityGroupCreateSuccess 建组成功：证据先落、幂等键透传、后落定。
func TestSecurityGroupCreateSuccess(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {201, `{"data":{"id":"g9","name":"web","rule_count":0}}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	desc := "  对外 Web  "
	group, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "  web  ", Description: &desc,
		IdempotencyKey: "idem-key-0000001",
	})
	if err != nil {
		t.Fatalf("建组失败: %v", err)
	}
	if group.ID != "g9" || group.Name != "web" {
		t.Errorf("建组结果错误: %+v", group)
	}
	if len(rec.started) != 1 || rec.started[0].Action != "security_group.create" {
		t.Fatalf("应落一条建组证据，实际 %+v", rec.started)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptSuccess {
		t.Errorf("证据应落定为 success，实际 %+v", rec.finish)
	}
	if keys := up.idemKeySnapshot(); len(keys) != 1 || keys[0] != "idem-key-0000001" {
		t.Errorf("幂等键应透传给上游，实际 %v", keys)
	}
	// 请求体必须带上去空白后的名称与描述。
	if body := up.bodyAt(t, 0); !strings.Contains(body, `"name":"web"`) {
		t.Errorf("名称应去空白后发送，实际 body=%s", body)
	}
	// 证据链摘要**不得**含描述原文（组描述可能内嵌客户业务信息）。
	if meta := string(rec.started[0].RequestMeta); strings.Contains(meta, "对外 Web") {
		t.Errorf("证据链摘要不应含描述原文: %s", meta)
	}
	// 上游请求体里的描述应已去空白。
	if body := up.bodyAt(t, 0); !strings.Contains(body, `"description":"对外 Web"`) {
		t.Errorf("上游请求体的描述应去空白: %s", body)
	}
}

// TestSecurityGroupCreateMissingIdempotencyKey 缺幂等键 → 422，且不触达上游。
func TestSecurityGroupCreateMissingIdempotencyKey(t *testing.T) {
	up := newSGUpstream(t, nil)
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "web",
	})
	mustCode(t, err, errs.CodePLTIdempotencyKeyInvalid)
	if up.callCount() != 0 {
		t.Errorf("缺幂等键时不应触达上游，实际 %v", up.callSnapshot())
	}
	if len(rec.started) != 0 {
		t.Errorf("缺幂等键时不应落证据，实际 %d 条", len(rec.started))
	}
}

// TestSecurityGroupCreateNameValidation 名称的边界。
func TestSecurityGroupCreateNameValidation(t *testing.T) {
	cases := map[string]string{
		"空名":   "",
		"全空白":  "   ",
		"超长":   strings.Repeat("a", maxSecurityGroupNameRunes+1),
		"控制字符": "web\nx",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			up := newSGUpstream(t, nil)
			uc, _, _ := newSecurityGroupUC(t, up)
			_, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
				ServiceID: 1, UserID: 7, Name: raw, IdempotencyKey: "idem-key-0000001",
			})
			mustCode(t, err, errs.CodePLTValidationFailed)
			if up.callCount() != 0 {
				t.Errorf("校验失败时不应触达上游，实际 %v", up.callSnapshot())
			}
		})
	}
}

// TestSecurityGroupCreateUpstreamUnreadableIs502 上游 201 但拿不到 id → 502，
// 且证据落成 failed（组可能已建，用户需自行核对）。
func TestSecurityGroupCreateUpstreamUnreadableIs502(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {201, `{"ok":true}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "web", IdempotencyKey: "idem-key-0000001",
	})
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("期望 ErrUpstreamUnavailable，实际 %v", err)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptFailed {
		t.Errorf("证据应落定为 failed，实际 %+v", rec.finish)
	}
}

// TestSecurityGroupCreateRecorderStartFails 证据写入失败 → 500 且不调用上游。
func TestSecurityGroupCreateRecorderStartFails(t *testing.T) {
	up := newSGUpstream(t, nil)
	uc, rec, _ := newSecurityGroupUC(t, up)
	rec.startErr = errors.New("db down")

	_, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "web", IdempotencyKey: "idem-key-0000001",
	})
	if err == nil {
		t.Fatal("期望错误，实际 nil")
	}
	if up.callCount() != 0 {
		t.Errorf("证据写入失败时不应调用上游（无证据即无授权），实际 %v", up.callSnapshot())
	}
}

// TestSecurityGroupCreateUpstreamRejected 上游 4xx → ErrUpstreamRejected。
func TestSecurityGroupCreateUpstreamRejected(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {409, `{"message":"duplicate"}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "web", IdempotencyKey: "idem-key-0000001",
	})
	if !errors.Is(err, plugincall.ErrUpstreamRejected) {
		t.Fatalf("期望 ErrUpstreamRejected，实际 %v", err)
	}
	if len(rec.finish) != 1 || rec.finish[0].status != attemptFailed {
		t.Errorf("证据应落 failed，实际 %+v", rec.finish)
	}
}

// ── 应用（第二层归属校验的核心用例） ───────────────────────────────────

// TestSecurityGroupApplySuccess 组属于该服务 → 调用 apply 并返回 pending 回执。
func TestSecurityGroupApplySuccess(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups":           {200, sgGroupsBody},
		"POST /v1/hosts/9001/security_groups/g2/apply": {202, `{"code":0}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	op, err := uc.Apply(context.Background(), &ApplySecurityGroupInput{
		ServiceID: 1, UserID: 7, GroupID: "g2", IdempotencyKey: "idem-key-0000001",
	})
	if err != nil {
		t.Fatalf("应用失败: %v", err)
	}
	if op.Status != "pending" || op.Actor != "client" {
		t.Errorf("回执状态错误: %+v", op)
	}
	if op.Action != "security_group.apply" {
		t.Errorf("action 应为 security_group.apply，实际 %q", op.Action)
	}
	if !up.sawCall("POST /v1/hosts/9001/security_groups/g2/apply") {
		t.Errorf("应调用 apply 端点，实际 %v", up.callSnapshot())
	}
	if len(rec.started) != 1 || rec.started[0].Action != "security_group.apply" {
		t.Fatalf("应落一条应用证据，实际 %+v", rec.started)
	}
}

// TestSecurityGroupApplyNotOwnedGroupIs404 组不在该服务的列表里 → 404 且不调用 apply。
//
// 这是本批最关键的安全用例：没有它，任何登录用户都能应用别人服务的组
// （等于改写对方防火墙）。
func TestSecurityGroupApplyNotOwnedGroupIs404(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.Apply(context.Background(), &ApplySecurityGroupInput{
		ServiceID: 1, UserID: 7, GroupID: "someone-elses-group", IdempotencyKey: "idem-key-0000001",
	})
	if !errors.Is(err, ErrSecurityGroupNotFound) {
		t.Fatalf("期望 ErrSecurityGroupNotFound，实际 %v", err)
	}
	if up.sawCall("POST /v1/hosts/9001/security_groups/someone-elses-group/apply") {
		t.Errorf("归属校验失败时**不得**调用 apply，实际调用 %v", up.callSnapshot())
	}
	if len(rec.started) != 0 {
		t.Errorf("归属校验失败时不应落证据，实际 %d 条", len(rec.started))
	}
}

// TestSecurityGroupApplyListFetchFails 列表拉取失败 → 不执行 apply。
func TestSecurityGroupApplyListFetchFails(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {500, `{"message":"boom"}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.Apply(context.Background(), &ApplySecurityGroupInput{
		ServiceID: 1, UserID: 7, GroupID: "g1", IdempotencyKey: "idem-key-0000001",
	})
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("期望 ErrUpstreamUnavailable，实际 %v", err)
	}
	for _, c := range up.callSnapshot() {
		if strings.HasPrefix(c, "POST ") {
			t.Errorf("无法确认归属时不得执行变更，实际调用 %v", up.callSnapshot())
		}
	}
	if len(rec.started) != 0 {
		t.Errorf("无法确认归属时不应落证据，实际 %d 条", len(rec.started))
	}
}

// TestSecurityGroupApplyRejectsBadGroupID 路径穿越/非法字符的 gid → 422，不触达上游。
func TestSecurityGroupApplyRejectsBadGroupID(t *testing.T) {
	bad := []string{
		"", "   ",
		"../../admin",
		"g1/../g2",
		"g1?x=1",
		"g1#frag",
		strings.Repeat("a", maxGroupIDLen+1),
		"组一",
	}
	for _, gid := range bad {
		t.Run(gid, func(t *testing.T) {
			up := newSGUpstream(t, nil)
			uc, _, _ := newSecurityGroupUC(t, up)
			_, err := uc.Apply(context.Background(), &ApplySecurityGroupInput{
				ServiceID: 1, UserID: 7, GroupID: gid, IdempotencyKey: "idem-key-0000001",
			})
			mustCode(t, err, errs.CodePLTValidationFailed)
			if up.callCount() != 0 {
				t.Errorf("非法 gid 不应触达上游，实际 %v", up.callSnapshot())
			}
		})
	}
}

// TestSecurityGroupApplyMissingIdempotencyKey 缺键 → 422。
func TestSecurityGroupApplyMissingIdempotencyKey(t *testing.T) {
	up := newSGUpstream(t, nil)
	uc, _, _ := newSecurityGroupUC(t, up)
	_, err := uc.Apply(context.Background(), &ApplySecurityGroupInput{
		ServiceID: 1, UserID: 7, GroupID: "g1",
	})
	mustCode(t, err, errs.CodePLTIdempotencyKeyInvalid)
	if up.callCount() != 0 {
		t.Errorf("缺键时不应触达上游，实际 %v", up.callSnapshot())
	}
}

// ── 规则列表 ───────────────────────────────────────────────────────────

// TestSecurityGroupListRulesSuccess 规则字段（in→ingress、accept→allow、
// start/end 端口与 ip 字段）正确归一。
func TestSecurityGroupListRulesSuccess(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups":          {200, sgGroupsBody},
		"GET /v1/hosts/9001/security_groups/g1/rules": {200, sgRulesBody},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	rules, err := uc.ListRules(context.Background(), &ListSecurityGroupRulesInput{
		ServiceID: 1, UserID: 7, GroupID: "g1",
	})
	if err != nil {
		t.Fatalf("规则列表失败: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("应有 2 条规则，实际 %d", len(rules))
	}
	if rules[0].Direction != DirectionIngress || rules[0].Action != RuleActionAllow {
		t.Errorf("in/accept 应归一为 ingress/allow，实际 %+v", rules[0])
	}
	if rules[1].PortRange != "1-65535" {
		t.Errorf("start/end 端口应合成为 1-65535，实际 %q", rules[1].PortRange)
	}
	if rules[1].CIDR != "10.0.0.0/8" {
		t.Errorf("ip 字段应映射到 cidr，实际 %q", rules[1].CIDR)
	}
	if rules[1].Action != RuleActionDeny {
		t.Errorf("deny 映射错误: %+v", rules[1])
	}
}

// TestSecurityGroupListRulesNotOwnedGroupIs404 组不属于该服务 → 404 且不拉规则。
func TestSecurityGroupListRulesNotOwnedGroupIs404(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	_, err := uc.ListRules(context.Background(), &ListSecurityGroupRulesInput{
		ServiceID: 1, UserID: 7, GroupID: "g9",
	})
	if !errors.Is(err, ErrSecurityGroupNotFound) {
		t.Fatalf("期望 ErrSecurityGroupNotFound，实际 %v", err)
	}
	if up.sawCall("GET /v1/hosts/9001/security_groups/g9/rules") {
		t.Errorf("归属校验失败时不得拉规则，实际调用 %v", up.callSnapshot())
	}
}

// TestSecurityGroupListRulesSkipsUnknownProtocol 未知协议的行被跳过而不是编造。
func TestSecurityGroupListRulesSkipsUnknownProtocol(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
		"GET /v1/hosts/9001/security_groups/g1/rules": {200, `{"data":[
			{"id":"r1","direction":"ingress","protocol":"tcp","port_range":"22","cidr":"0.0.0.0/0"},
			{"id":"r2","direction":"ingress","protocol":"sctp","port_range":"22","cidr":"0.0.0.0/0"}
		]}`},
	})
	uc, _, _ := newSecurityGroupUC(t, up)

	rules, err := uc.ListRules(context.Background(), &ListSecurityGroupRulesInput{
		ServiceID: 1, UserID: 7, GroupID: "g1",
	})
	if err != nil {
		t.Fatalf("规则列表失败: %v", err)
	}
	if len(rules) != 1 || rules[0].ID != "r1" {
		t.Fatalf("未知协议的行应被跳过，实际 %+v", rules)
	}
}

// ── 建规则 ─────────────────────────────────────────────────────────────

// TestSecurityGroupCreateRuleSuccess 建规则成功：归一 direction/action、幂等键透传。
func TestSecurityGroupCreateRuleSuccess(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups":           {200, sgGroupsBody},
		"POST /v1/hosts/9001/security_groups/g1/rules": {201, `{"data":{"id":"r9","direction":"ingress","protocol":"tcp","port_range":"443","cidr":"0.0.0.0/0","action":"allow"}}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	rule, err := uc.CreateRule(context.Background(), &CreateSecurityGroupRuleInput{
		ServiceID: 1, UserID: 7, GroupID: "g1",
		Direction: " INGRESS ", Protocol: "TCP", PortRange: " 443 ",
		CIDR: "0.0.0.0/0", Action: "",
		IdempotencyKey: "idem-key-0000001",
	})
	if err != nil {
		t.Fatalf("建规则失败: %v", err)
	}
	if rule.ID != "r9" || rule.PortRange != "443" {
		t.Errorf("建规则结果错误: %+v", rule)
	}
	if len(rec.started) != 1 || rec.started[0].Action != "security_rule.create" {
		t.Fatalf("应落一条建规则证据，实际 %+v", rec.started)
	}
	// action 空串按契约默认 allow，且归一后的协议/方向进入请求体。
	body := up.bodyAt(t, up.callCount()-1)
	if !strings.Contains(body, `"direction":"ingress"`) ||
		!strings.Contains(body, `"protocol":"tcp"`) ||
		!strings.Contains(body, `"action":"allow"`) {
		t.Errorf("请求体归一错误: %s", body)
	}
}

// TestSecurityGroupCreateRuleNotOwnedGroupIs404 组不属于该服务 → 404 且不建规则。
func TestSecurityGroupCreateRuleNotOwnedGroupIs404(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"GET /v1/hosts/9001/security_groups": {200, sgGroupsBody},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)

	_, err := uc.CreateRule(context.Background(), &CreateSecurityGroupRuleInput{
		ServiceID: 1, UserID: 7, GroupID: "g9",
		Direction: "ingress", Protocol: "tcp", PortRange: "22", CIDR: "0.0.0.0/0",
		IdempotencyKey: "idem-key-0000001",
	})
	if !errors.Is(err, ErrSecurityGroupNotFound) {
		t.Fatalf("期望 ErrSecurityGroupNotFound，实际 %v", err)
	}
	for _, c := range up.callSnapshot() {
		if strings.HasPrefix(c, "POST ") {
			t.Errorf("归属校验失败时不得建规则，实际调用 %v", up.callSnapshot())
		}
	}
	if len(rec.started) != 0 {
		t.Errorf("归属校验失败时不应落证据，实际 %d 条", len(rec.started))
	}
}

// TestSecurityGroupRuleFieldValidation 字段级校验的边界。
func TestSecurityGroupRuleFieldValidation(t *testing.T) {
	type tc struct {
		name string
		mut  func(*CreateSecurityGroupRuleInput)
	}
	cases := []tc{
		{"direction 非法", func(in *CreateSecurityGroupRuleInput) { in.Direction = "sideways" }},
		{"protocol 非法", func(in *CreateSecurityGroupRuleInput) { in.Protocol = "sctp" }},
		{"端口 0", func(in *CreateSecurityGroupRuleInput) { in.PortRange = "0" }},
		{"端口 越界", func(in *CreateSecurityGroupRuleInput) { in.PortRange = "65536" }},
		{"端口 倒序", func(in *CreateSecurityGroupRuleInput) { in.PortRange = "90-80" }},
		{"端口 逗号", func(in *CreateSecurityGroupRuleInput) { in.PortRange = "22,80" }},
		{"端口 空", func(in *CreateSecurityGroupRuleInput) { in.PortRange = "  " }},
		{"CIDR 非法", func(in *CreateSecurityGroupRuleInput) { in.CIDR = "300.1.1.1/8" }},
		{"CIDR any", func(in *CreateSecurityGroupRuleInput) { in.CIDR = "any" }},
		{"action 非法", func(in *CreateSecurityGroupRuleInput) { in.Action = "maybe" }},
		{"描述超长", func(in *CreateSecurityGroupRuleInput) {
			long := strings.Repeat("描", maxSecurityRuleDescriptionRunes+1)
			in.Description = &long
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			up := newSGUpstream(t, nil)
			uc, _, _ := newSecurityGroupUC(t, up)
			in := &CreateSecurityGroupRuleInput{
				ServiceID: 1, UserID: 7, GroupID: "g1",
				Direction: "ingress", Protocol: "tcp", PortRange: "22", CIDR: "0.0.0.0/0",
				IdempotencyKey: "idem-key-0000001",
			}
			c.mut(in)
			_, err := uc.CreateRule(context.Background(), in)
			mustCode(t, err, errs.CodePLTValidationFailed)
			if up.callCount() != 0 {
				t.Errorf("校验失败时不应触达上游，实际 %v", up.callSnapshot())
			}
		})
	}
}

// TestSecurityGroupCreateRuleMissingIdempotencyKey 缺键 → 422。
func TestSecurityGroupCreateRuleMissingIdempotencyKey(t *testing.T) {
	up := newSGUpstream(t, nil)
	uc, _, _ := newSecurityGroupUC(t, up)
	_, err := uc.CreateRule(context.Background(), &CreateSecurityGroupRuleInput{
		ServiceID: 1, UserID: 7, GroupID: "g1",
		Direction: "ingress", Protocol: "tcp", PortRange: "22", CIDR: "0.0.0.0/0",
	})
	mustCode(t, err, errs.CodePLTIdempotencyKeyInvalid)
	if up.callCount() != 0 {
		t.Errorf("缺键时不应触达上游，实际 %v", up.callSnapshot())
	}
}

// ── 解析单元 ───────────────────────────────────────────────────────────

// TestParseSecurityGroupsShapes 上游三种信封都接受。
func TestParseSecurityGroupsShapes(t *testing.T) {
	shapes := map[string]string{
		"裸数组":             `[{"id":"g1","name":"a"}]`,
		"data 数组":         `{"data":[{"id":"g1","name":"a"}]}`,
		"data.list":       `{"data":{"list":[{"id":"g1","name":"a"}]}}`,
		"顶层 list":         `{"list":[{"id":"g1","name":"a"}]}`,
		"security_groups": `{"security_groups":[{"id":"g1","name":"a"}]}`,
	}
	for name, raw := range shapes {
		t.Run(name, func(t *testing.T) {
			groups, skipped, err := parseSecurityGroups([]byte(raw))
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if skipped != 0 || len(groups) != 1 || groups[0].ID != "g1" {
				t.Fatalf("解析结果错误: %+v skipped=%d", groups, skipped)
			}
		})
	}
}

// TestParseSecurityGroupsRejectsNonJSON 非 JSON → 错误（调用方映射成 502）。
func TestParseSecurityGroupsRejectsNonJSON(t *testing.T) {
	for _, raw := range []string{``, `<html></html>`, `{"data":{}}`, `{"other":1}`} {
		if _, _, err := parseSecurityGroups([]byte(raw)); err == nil {
			t.Errorf("应拒绝 %q", raw)
		}
	}
}

// TestParseSecurityRuleFields 端口/IP 的合成与布尔/计数的宽容解析。
func TestParseSecurityRuleFields(t *testing.T) {
	raw := `{"data":{"rule":{"id":42,"dir":"out","proto":"all","start_port":"8000","end_port":8010,"ip_start":"10.0.0.1","ip_end":"10.0.0.9","policy":"drop"}}}`
	rule, err := parseSingleSecurityRule([]byte(raw))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if rule.ID != "42" {
		t.Errorf("数字 id 应转字符串，实际 %q", rule.ID)
	}
	if rule.Direction != DirectionEgress {
		t.Errorf("out 应归一为 egress，实际 %q", rule.Direction)
	}
	if rule.Protocol != sgProtocolAny {
		t.Errorf("all 应归一为 any，实际 %q", rule.Protocol)
	}
	if rule.PortRange != "8000-8010" {
		t.Errorf("端口合成错误: %q", rule.PortRange)
	}
	if rule.CIDR != "10.0.0.1-10.0.0.9" {
		t.Errorf("IP 合成错误: %q", rule.CIDR)
	}
	if rule.Action != RuleActionDeny {
		t.Errorf("drop 应归一为 deny，实际 %q", rule.Action)
	}
}

// TestFirstJSONBoolAndCount 宽容的布尔与计数解析。
func TestFirstJSONBoolAndCount(t *testing.T) {
	fields := decodeFields(t, `{"a":"true","b":1,"c":false,"n":"3","neg":-1}`)
	if v, ok := firstJSONBool(fields, "a"); !ok || !v {
		t.Errorf(`"true" 应解析为 true`)
	}
	if v, ok := firstJSONBool(fields, "b"); !ok || !v {
		t.Errorf("1 应解析为 true")
	}
	if v, ok := firstJSONBool(fields, "c"); !ok || v {
		t.Errorf("false 应解析为 false")
	}
	if v, ok := firstJSONCount(fields, "n"); !ok || v != 3 {
		t.Errorf(`"3" 应解析为 3，实际 %d ok=%v`, v, ok)
	}
	if _, ok := firstJSONCount(fields, "neg"); ok {
		t.Errorf("负数不应作为计数")
	}
	if _, ok := firstJSONBool(fields, "missing"); ok {
		t.Errorf("缺字段应返回 ok=false")
	}
}

// decodeFields 把 JSON 对象解成字段表（测试辅助）。
func decodeFields(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("解字段失败: %v", err)
	}
	return out
}

// TestSortGroupsAppliedFirstThenName 排序：已应用 → 名称 → ID。
func TestSortGroupsAppliedFirstThenName(t *testing.T) {
	groups := []SecurityGroup{
		{ID: "g3", Name: "b"},
		{ID: "g2", Name: "a", Applied: true},
		{ID: "g1", Name: "a"},
	}
	sortGroups(groups)
	if groups[0].ID != "g2" || groups[1].ID != "g1" || groups[2].ID != "g3" {
		t.Fatalf("排序错误: %+v", groups)
	}
}

// TestSecurityGroupTimestampsAreUTC 证据链的 attempted_at 用 UTC。
func TestSecurityGroupTimestampsAreUTC(t *testing.T) {
	up := newSGUpstream(t, map[string]sgRoute{
		"POST /v1/hosts/9001/security_groups": {201, `{"data":{"id":"g9","name":"web"}}`},
	})
	uc, rec, _ := newSecurityGroupUC(t, up)
	if _, err := uc.Create(context.Background(), &CreateSecurityGroupInput{
		ServiceID: 1, UserID: 7, Name: "web", IdempotencyKey: "idem-key-0000001",
	}); err != nil {
		t.Fatalf("建组失败: %v", err)
	}
	if got := rec.started[0].AttemptedAt.Location(); got != time.UTC {
		t.Errorf("evidence attempted_at 应为 UTC，实际 %v", got)
	}
}
