package services

// VNC 票据与 NAT 转发规则的领域层测试。
//
// 用**真实 `plugincall.Client` + httptest 上游**（与 power_test.go 同做法）：
// 这样才能断言「幂等键真的进了请求头」「路径真的拼对了」「凭据不出现在响应里」，
// 而 mock 掉 Client 只能证明「我调了它」。
//
// 覆盖矩阵：
//
//	VNC：成功 / 上游缺 ticket（502）/ 状态不允许（409）/ 越权（404）/ 未绑定（503）
//	NAT 列表：裸数组 / data 信封 / data.list 信封 / 坏条目跳过
//	NAT 建：成功 / 缺幂等键 / 端口越界 / 协议非法 / IP 非法 / 上游拒绝（409）
//	NAT 删：成功 / 规则不属于该服务（404，且**不发上游 DELETE**）/ 列表拉不到（502，不删）

import (
	"context"
	"encoding/json"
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

// ── 上游夹具 ───────────────────────────────────────────────────────────

// routeStub 是一个按 (method, path) 编排响应的假插件。
type routeStub struct {
	*httptest.Server
	mu       sync.Mutex
	requests []stubRequest
}

// stubRequest 是一次被记录的上游请求。
type stubRequest struct {
	Method string
	Path   string
	Query  string
	Body   string
	Idem   string
}

// routeReply 是一条编排规则。
type routeReply struct {
	method string
	path   string
	status int
	body   string
}

// newRouteStub 启动假插件。未命中的请求返回 599（测试里能一眼看出「打到了
// 不该打的路径」，而 404 会被误当成「上游说资源不存在」）。
func newRouteStub(t *testing.T, replies ...routeReply) *routeStub {
	t.Helper()
	s := &routeStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 8192)
		n, _ := r.Body.Read(buf)
		s.mu.Lock()
		s.requests = append(s.requests, stubRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Body:   string(buf[:n]),
			Idem:   r.Header.Get("Idempotency-Key"),
		})
		s.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		for _, rep := range replies {
			if r.Method == rep.method && r.URL.Path == rep.path {
				w.WriteHeader(rep.status)
				_, _ = w.Write([]byte(rep.body))
				return
			}
		}
		w.WriteHeader(599)
		_, _ = w.Write([]byte(`{"error":"unexpected path"}`))
	}))
	t.Cleanup(s.Close)
	return s
}

// requestsSnapshot 取请求快照（并发安全）。
func (s *routeStub) requestsSnapshot() []stubRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]stubRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

// countPath 统计打到某路径的请求数。
func (s *routeStub) countPath(method, path string) int {
	n := 0
	for _, r := range s.requestsSnapshot() {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

// targetForStub 构造指向该上游的解析结果。
func targetForStub(u *routeStub) *UpstreamTarget {
	return &UpstreamTarget{
		Config:      &plugincall.PluginConfig{ID: 11, Key: "zjmf", BaseURL: u.URL},
		HostID:      "9001",
		ProviderKey: "zjmf",
	}
}

// fixedVncNatClock 是固定的测试时钟。
func fixedVncNatClock() Clock {
	return func() time.Time { return time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC) }
}

// newVncUseCase 构造一个依赖齐备的 VNC 用例。
func newVncUseCase(t *testing.T, svc *Service, tg *stubTargets) *VncTicketUseCase {
	t.Helper()
	uc, err := NewVncTicketUseCase(&VncTicketDeps{
		Services: newMemServices(svc),
		Targets:  tg,
		Client:   newTestPluginClient(t),
		Clock:    fixedVncNatClock(),
	})
	if err != nil {
		t.Fatalf("构造 VNC 用例: %v", err)
	}
	return uc
}

// newNatUseCase 构造一个依赖齐备的 NAT 用例。
func newNatUseCase(t *testing.T, svc *Service, tg *stubTargets) *NatRuleUseCase {
	t.Helper()
	uc, err := NewNatRuleUseCase(&NatRuleDeps{
		Services: newMemServices(svc),
		Targets:  tg,
		Client:   newTestPluginClient(t),
		Clock:    fixedVncNatClock(),
	})
	if err != nil {
		t.Fatalf("构造 NAT 用例: %v", err)
	}
	return uc
}

// ── 构造器 fail-closed ─────────────────────────────────────────────────

func TestNewVncTicketUseCaseRejectsMissingDeps(t *testing.T) {
	svc := newMemServices(testService(1))
	tg := &stubTargets{}
	client := &plugincall.Client{}
	cases := map[string]*VncTicketDeps{
		"nil deps":    nil,
		"no services": {Targets: tg, Client: client},
		"no targets":  {Services: svc, Client: client},
		"no client":   {Services: svc, Targets: tg},
	}
	for name, deps := range cases {
		if _, err := NewVncTicketUseCase(deps); err == nil {
			t.Errorf("%s：应拒绝构造", name)
		}
	}
}

func TestNewNatRuleUseCaseRejectsMissingDeps(t *testing.T) {
	svc := newMemServices(testService(1))
	tg := &stubTargets{}
	client := &plugincall.Client{}
	cases := map[string]*NatRuleDeps{
		"nil deps":    nil,
		"no services": {Targets: tg, Client: client},
		"no targets":  {Services: svc, Client: client},
		"no client":   {Services: svc, Targets: tg},
	}
	for name, deps := range cases {
		if _, err := NewNatRuleUseCase(deps); err == nil {
			t.Errorf("%s：应拒绝构造", name)
		}
	}
}

// ── VNC 票据 ───────────────────────────────────────────────────────────

func TestVncTicketSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 200,
		body: `{"code":0,"data":{"ticket":"tk-abc","expires_in":90}}`,
	})
	tg := &stubTargets{target: targetForStub(up)}
	uc := newVncUseCase(t, testService(1), tg)

	got, err := uc.Issue(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("取票失败: %v", err)
	}
	if got.Ticket != "tk-abc" {
		t.Errorf("ticket = %q，期望 tk-abc", got.Ticket)
	}
	if !got.UpstreamDeclared {
		t.Error("上游给了 expires_in，ExpiresAt 应标记为上游声明")
	}
	wantExp := fixedVncNatClock()().Add(90 * time.Second)
	if !got.ExpiresAt.Equal(wantExp) {
		t.Errorf("expires_at = %v，期望 %v", got.ExpiresAt, wantExp)
	}
	// 路径必须含上游实例 ID（拼错会导致「拿到的是别的机器的票据」）。
	if up.countPath("GET", "/v1/hosts/9001/vnc_ticket") != 1 {
		t.Errorf("上游未收到预期的取票请求: %+v", up.requestsSnapshot())
	}
}

// TestVncTicketDefaultTTLWhenUpstreamSilent 上游没给有效期时用保守默认值。
func TestVncTicketDefaultTTLWhenUpstreamSilent(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 200,
		body: `{"ticket":"tk-x"}`,
	})
	uc := newVncUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	got, err := uc.Issue(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("取票失败: %v", err)
	}
	if got.UpstreamDeclared {
		t.Error("上游未声明有效期，UpstreamDeclared 应为 false")
	}
	wantExp := fixedVncNatClock()().Add(defaultVncTicketTTL)
	if !got.ExpiresAt.Equal(wantExp) {
		t.Errorf("expires_at = %v，期望 %v", got.ExpiresAt, wantExp)
	}
}

// TestVncTicketMalformedResponseIs502 上游 200 但缺 ticket → 502（不是空票据）。
func TestVncTicketMalformedResponseIs502(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 200,
		body: `{"code":0,"data":{"url":"wss://relay/x"}}`,
	})
	uc := newVncUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	_, err := uc.Issue(context.Background(), 1, 7)
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("缺 ticket 应映射 ErrUpstreamUnavailable（502），实际 %v", err)
	}
}

// TestVncTicketStatusConflict 开通中/终止/异常都拒绝。
func TestVncTicketStatusConflict(t *testing.T) {
	for _, st := range []ServiceStatus{StatusProvisioning, StatusTerminated, StatusFailed} {
		svc := testService(1)
		svc.Status = st
		uc := newVncUseCase(t, svc, &stubTargets{})
		_, err := uc.Issue(context.Background(), 1, 7)
		e := errs.As(err)
		if e == nil || e.Code != errs.CodeIDNConflict {
			t.Errorf("状态 %s 应返回冲突，实际 %v", st, err)
		}
	}
}

// TestVncTicketSuspendedAllowed 暂停态仍可进控制台（欠费时用户最需要备份数据）。
func TestVncTicketSuspendedAllowed(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/vnc_ticket", status: 200,
		body: `{"ticket":"tk-s"}`,
	})
	svc := testService(1)
	svc.Status = StatusSuspended
	uc := newVncUseCase(t, svc, &stubTargets{target: targetForStub(up)})

	if _, err := uc.Issue(context.Background(), 1, 7); err != nil {
		t.Fatalf("暂停态应允许取票，实际 %v", err)
	}
}

func TestVncTicketNotOwned(t *testing.T) {
	uc := newVncUseCase(t, testService(1), &stubTargets{})
	_, err := uc.Issue(context.Background(), 1, 99)
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("越权应返回 ErrNotOwned，实际 %v", err)
	}
}

func TestVncTicketUnboundService(t *testing.T) {
	uc := newVncUseCase(t, testService(1), &stubTargets{err: ErrUpstreamNotConfigured})
	_, err := uc.Issue(context.Background(), 1, 7)
	if !errors.Is(err, ErrUpstreamNotConfigured) {
		t.Fatalf("未绑定上游应返回 ErrUpstreamNotConfigured，实际 %v", err)
	}
}

// ── VNC 响应解析（纯函数） ────────────────────────────────────────────

func TestParseVncTicketShapes(t *testing.T) {
	now := fixedVncNatClock()()
	cases := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{"flat ticket", `{"ticket":"a"}`, "a", false},
		{"data envelope", `{"data":{"ticket":"b"}}`, "b", false},
		{"token alias", `{"token":"c"}`, "c", false},
		{"numeric token", `{"token":12345}`, "12345", false},
		{"blank ticket", `{"ticket":"   "}`, "", true},
		{"empty object", `{}`, "", true},
		{"empty body", ``, "", true},
		{"not json", `not-json`, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseVncTicket([]byte(c.raw), now)
			if c.wantErr {
				if err == nil {
					t.Fatalf("应报错，实际 %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if got.Ticket != c.want {
				t.Errorf("ticket = %q，期望 %q", got.Ticket, c.want)
			}
		})
	}
}

// TestParseVncTicketExpiresAtRFC3339 expires_at 字符串形态优先于默认值。
func TestParseVncTicketExpiresAtRFC3339(t *testing.T) {
	now := fixedVncNatClock()()
	got, err := parseVncTicket([]byte(`{"ticket":"t","expires_at":"2026-11-22T11:30:00Z"}`), now)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	want := time.Date(2026, 11, 22, 11, 30, 0, 0, time.UTC)
	if !got.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v，期望 %v", got.ExpiresAt, want)
	}
	if !got.UpstreamDeclared {
		t.Error("应标记为上游声明")
	}
}

// ── NAT：列表 ──────────────────────────────────────────────────────────

func TestNatListSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"code":0,"data":{"list":[
			{"id":"r2","protocol":"udp","external_port":2000,"internal_port":22},
			{"id":"r1","protocol":"tcp","external_port":1000,"internal_port":80,"internal_ip":"10.0.0.5"}
		]}}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	rules, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("拉列表失败: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("期望 2 条规则，实际 %d", len(rules))
	}
	// 必须按外部端口升序（上游按 id DESC 返回）。
	if rules[0].ID != "r1" || rules[1].ID != "r2" {
		t.Errorf("排序错误: %+v", rules)
	}
	if rules[0].InternalIP == nil || *rules[0].InternalIP != "10.0.0.5" {
		t.Errorf("internal_ip 未解析: %+v", rules[0])
	}
}

func TestNatListEmptyIsNonNilSlice(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"data":[]}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	rules, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("拉列表失败: %v", err)
	}
	if rules == nil {
		t.Fatal("空列表必须是非 nil 切片（前端 .map() 不该判空）")
	}
	if len(rules) != 0 {
		t.Errorf("期望空列表，实际 %+v", rules)
	}
}

// TestNatListSkipsBadEntries 单条坏数据跳过而不是整列表 502。
func TestNatListSkipsBadEntries(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `[{"id":"ok","protocol":"tcp","external_port":1000,"internal_port":80},
		       {"id":"bad-proto","protocol":"icmp","external_port":1001,"internal_port":81},
		       {"protocol":"tcp","external_port":1002,"internal_port":82},
		       {"id":"bad-port","protocol":"tcp","external_port":"abc","internal_port":83}]`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	rules, err := uc.List(context.Background(), 1, 7)
	if err != nil {
		t.Fatalf("拉列表失败: %v", err)
	}
	if len(rules) != 1 || rules[0].ID != "ok" {
		t.Fatalf("只应保留合法条目，实际 %+v", rules)
	}
}

// TestNatListEnvelopeShapes 三种信封形状都要能解。
func TestNatListEnvelopeShapes(t *testing.T) {
	bodies := map[string]string{
		"bare array": `[{"id":"a","protocol":"tcp","external_port":1,"internal_port":2}]`,
		"data array": `{"data":[{"id":"a","protocol":"tcp","external_port":1,"internal_port":2}]}`,
		"data.list":  `{"data":{"list":[{"id":"a","protocol":"tcp","external_port":1,"internal_port":2}]}}`,
		"data.items": `{"data":{"items":[{"id":"a","protocol":"tcp","external_port":1,"internal_port":2}]}}`,
		"data.rules": `{"data":{"rules":[{"id":"a","protocol":"tcp","external_port":1,"internal_port":2}]}}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			up := newRouteStub(t, routeReply{
				method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200, body: body,
			})
			uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})
			rules, err := uc.List(context.Background(), 1, 7)
			if err != nil {
				t.Fatalf("解析 %s 失败: %v", name, err)
			}
			if len(rules) != 1 || rules[0].ID != "a" {
				t.Fatalf("%s 解析错误: %+v", name, rules)
			}
		})
	}
}

// TestNatListMalformedIs502 响应不是数组 → 502。
func TestNatListMalformedIs502(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"data":{"total":0}}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	_, err := uc.List(context.Background(), 1, 7)
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("响应不合约定应映射 ErrUpstreamUnavailable，实际 %v", err)
	}
}

// ── NAT：创建 ──────────────────────────────────────────────────────────

func TestNatCreateSuccess(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"code":0,"data":{"id":"new-1","protocol":"tcp","external_port":1000,"internal_port":80}}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	ip := "10.0.0.5"
	rule, err := uc.Create(context.Background(), &CreateNatRuleInput{
		ServiceID: 1, UserID: 7,
		Protocol: "TCP", ExternalPort: 1000, InternalPort: 80, InternalIP: &ip,
		IdempotencyKey: "idem-key-0123456789",
	})
	if err != nil {
		t.Fatalf("建规则失败: %v", err)
	}
	if rule.ID != "new-1" {
		t.Errorf("id = %q，期望 new-1", rule.ID)
	}

	reqs := up.requestsSnapshot()
	if len(reqs) != 1 {
		t.Fatalf("应只打一次上游，实际 %d 次", len(reqs))
	}
	// **幂等键必须真的进了请求头**：漏传就等于「超时重试会建两条」。
	if reqs[0].Idem != "idem-key-0123456789" {
		t.Errorf("Idempotency-Key = %q，期望已透传", reqs[0].Idem)
	}
	// 协议必须归一小写（上游只认 tcp/udp）。
	if !strings.Contains(reqs[0].Body, `"protocol":"tcp"`) {
		t.Errorf("请求体协议未归一: %s", reqs[0].Body)
	}
	if !strings.Contains(reqs[0].Body, `"internal_ip":"10.0.0.5"`) {
		t.Errorf("请求体缺少 internal_ip: %s", reqs[0].Body)
	}
}

func TestNatCreateRequiresIdempotencyKey(t *testing.T) {
	uc := newNatUseCase(t, testService(1), &stubTargets{})
	_, err := uc.Create(context.Background(), &CreateNatRuleInput{
		ServiceID: 1, UserID: 7, Protocol: "tcp", ExternalPort: 1, InternalPort: 2,
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("缺幂等键应返回 PLT_IDEMPOTENCY_KEY_INVALID，实际 %v", err)
	}
}

func TestNatCreateValidation(t *testing.T) {
	uc := newNatUseCase(t, testService(1), &stubTargets{})
	bad := "not-an-ip"
	cases := []struct {
		name string
		in   *CreateNatRuleInput
	}{
		{"bad protocol", &CreateNatRuleInput{ServiceID: 1, UserID: 7, Protocol: "icmp",
			ExternalPort: 1, InternalPort: 2, IdempotencyKey: "idem-key-0123456789"}},
		{"ext port 0", &CreateNatRuleInput{ServiceID: 1, UserID: 7, Protocol: "tcp",
			ExternalPort: 0, InternalPort: 2, IdempotencyKey: "idem-key-0123456789"}},
		{"ext port too high", &CreateNatRuleInput{ServiceID: 1, UserID: 7, Protocol: "tcp",
			ExternalPort: 65536, InternalPort: 2, IdempotencyKey: "idem-key-0123456789"}},
		{"int port negative", &CreateNatRuleInput{ServiceID: 1, UserID: 7, Protocol: "tcp",
			ExternalPort: 1000, InternalPort: -1, IdempotencyKey: "idem-key-0123456789"}},
		{"bad ip", &CreateNatRuleInput{ServiceID: 1, UserID: 7, Protocol: "tcp",
			ExternalPort: 1000, InternalPort: 80, InternalIP: &bad, IdempotencyKey: "idem-key-0123456789"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := uc.Create(context.Background(), c.in)
			e := errs.As(err)
			if e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("应返回 422 校验失败，实际 %v", err)
			}
		})
	}
}

// TestNatCreateBlankInternalIPIsUnset 空串 IP 视作「不指定」，不是错误。
func TestNatCreateBlankInternalIPIsUnset(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `{"id":"n","protocol":"tcp","external_port":1000,"internal_port":80}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})
	blank := "   "
	if _, err := uc.Create(context.Background(), &CreateNatRuleInput{
		ServiceID: 1, UserID: 7, Protocol: "tcp", ExternalPort: 1000, InternalPort: 80,
		InternalIP: &blank, IdempotencyKey: "idem-key-0123456789",
	}); err != nil {
		t.Fatalf("空 IP 应视作不指定，实际 %v", err)
	}
	if strings.Contains(up.requestsSnapshot()[0].Body, "internal_ip") {
		t.Error("空 IP 不应出现在请求体")
	}
}

// TestNatCreateUpstreamRejectedIsConflict 上游 4xx → 409（端口冲突/配额）。
func TestNatCreateUpstreamRejectedIsConflict(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "POST", path: "/v1/hosts/9001/nat_rules", status: 409,
		body: `{"message":"port in use"}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	_, err := uc.Create(context.Background(), &CreateNatRuleInput{
		ServiceID: 1, UserID: 7, Protocol: "tcp", ExternalPort: 1000, InternalPort: 80,
		IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, plugincall.ErrUpstreamRejected) {
		t.Fatalf("上游 4xx 应映射 ErrUpstreamRejected，实际 %v", err)
	}
}

// ── NAT：删除 ──────────────────────────────────────────────────────────

func TestNatDeleteSuccess(t *testing.T) {
	up := newRouteStub(t,
		routeReply{
			method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
			body: `[{"id":"r1","protocol":"tcp","external_port":1000,"internal_port":80}]`,
		},
		routeReply{method: "DELETE", path: "/v1/hosts/9001/nat_rules/r1", status: 204, body: ``},
	)
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	if err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 7, RuleID: "r1", IdempotencyKey: "idem-key-0123456789",
	}); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if up.countPath("DELETE", "/v1/hosts/9001/nat_rules/r1") != 1 {
		t.Errorf("上游未收到 DELETE: %+v", up.requestsSnapshot())
	}
	// 幂等键同样必须透传到 DELETE。
	for _, r := range up.requestsSnapshot() {
		if r.Method == "DELETE" && r.Idem != "idem-key-0123456789" {
			t.Errorf("DELETE 缺幂等键: %+v", r)
		}
	}
}

// TestNatDeleteForeignRuleIs404AndNoUpstreamDelete 规则不属于该服务 → 404，
// 且**绝不上游发 DELETE**（否则就是越权删除）。
func TestNatDeleteForeignRuleIs404AndNoUpstreamDelete(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 200,
		body: `[{"id":"mine","protocol":"tcp","external_port":1000,"internal_port":80}]`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 7, RuleID: "someone-elses", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrNatRuleNotFound) {
		t.Fatalf("越权删除应返回 ErrNatRuleNotFound，实际 %v", err)
	}
	if n := up.countPath("DELETE", "/v1/hosts/9001/nat_rules/someone-elses"); n != 0 {
		t.Fatalf("越权删除**不得**打到上游，实际 %d 次", n)
	}
}

// TestNatDeleteListFailureAborts 拉列表失败（502）时**不删除**。
func TestNatDeleteListFailureAborts(t *testing.T) {
	up := newRouteStub(t, routeReply{
		method: "GET", path: "/v1/hosts/9001/nat_rules", status: 500,
		body: `{"error":"boom"}`,
	})
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 7, RuleID: "r1", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, plugincall.ErrUpstreamUnavailable) {
		t.Fatalf("列表拉不到应返回 ErrUpstreamUnavailable，实际 %v", err)
	}
	if n := len(up.requestsSnapshot()); n != 1 {
		t.Fatalf("列表失败后不得再发 DELETE，实际共 %d 次请求", n)
	}
}

func TestNatDeleteRequiresIdempotencyKey(t *testing.T) {
	uc := newNatUseCase(t, testService(1), &stubTargets{})
	err := uc.Delete(context.Background(), &DeleteNatRuleInput{ServiceID: 1, UserID: 7, RuleID: "r1"})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("缺幂等键应返回 PLT_IDEMPOTENCY_KEY_INVALID，实际 %v", err)
	}
}

func TestNatDeleteBlankRuleID(t *testing.T) {
	uc := newNatUseCase(t, testService(1), &stubTargets{})
	err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 7, RuleID: "  ", IdempotencyKey: "idem-key-0123456789",
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("空 rule_id 应 422，实际 %v", err)
	}
}

func TestNatDeleteNotOwned(t *testing.T) {
	uc := newNatUseCase(t, testService(1), &stubTargets{})
	err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 99, RuleID: "r1", IdempotencyKey: "idem-key-0123456789",
	})
	if !errors.Is(err, ErrNotOwned) {
		t.Fatalf("越权应返回 ErrNotOwned，实际 %v", err)
	}
}

// ── 解析辅助 ───────────────────────────────────────────────────────────

func TestFirstJSONPortAcceptsStringAndNumber(t *testing.T) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(`{"external_port":"8080","internal_port":22}`), &fields); err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if p, ok := firstJSONPort(fields, "external_port"); !ok || p != 8080 {
		t.Errorf("字符串端口解析错误: %d %v", p, ok)
	}
	if p, ok := firstJSONPort(fields, "internal_port"); !ok || p != 22 {
		t.Errorf("数字端口解析错误: %d %v", p, ok)
	}
}

func TestValidatePortBounds(t *testing.T) {
	if err := validatePort("x", 1); err != nil {
		t.Errorf("1 应合法: %v", err)
	}
	if err := validatePort("x", 65535); err != nil {
		t.Errorf("65535 应合法: %v", err)
	}
	for _, p := range []int32{0, -1, 65536} {
		if err := validatePort("x", p); err == nil {
			t.Errorf("%d 应被拒绝", p)
		}
	}
}

func TestNormalizeInternalIP(t *testing.T) {
	if v, err := normalizeInternalIP(nil); err != nil || v != nil {
		t.Errorf("nil 应原样返回: %v %v", v, err)
	}
	blank := "  "
	if v, err := normalizeInternalIP(&blank); err != nil || v != nil {
		t.Errorf("空串应视作未指定: %v %v", v, err)
	}
	ok := " 10.0.0.5 "
	v, err := normalizeInternalIP(&ok)
	if err != nil || v == nil || *v != "10.0.0.5" {
		t.Errorf("应去空白后返回: %v %v", v, err)
	}
	bad := "10.0.0.999"
	if _, err := normalizeInternalIP(&bad); err == nil {
		t.Error("非法 IP 应被拒绝")
	}
}

// TestNormalizeRuleIDRejectsPathTraversal 规则 ID 会被拼进上游 URL 路径，
// 因此 `/`、`..`、`?`、`#` 等必须拒绝（否则可把删除请求指向别的上游端点）。
func TestNormalizeRuleIDRejectsPathTraversal(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"../vnc_ticket",
		"a/b",
		"a?x=1",
		"a#frag",
		"a b",
		"-leading-dash",
		"_leading-underscore",
		strings.Repeat("a", 65),
		"a%2Fb",
	}
	for _, raw := range bad {
		if got, err := normalizeRuleID(raw); err == nil {
			t.Errorf("%q 应被拒绝，实际返回 %q", raw, got)
		}
	}

	good := []string{"r1", "rule_1", "abc-def", "A1", strings.Repeat("a", 64)}
	for _, raw := range good {
		got, err := normalizeRuleID(raw)
		if err != nil {
			t.Errorf("%q 应通过，实际 %v", raw, err)
			continue
		}
		if got != raw {
			t.Errorf("%q 归一化后应保持不变，实际 %q", raw, got)
		}
	}
}

// TestNatDeleteRejectsPathTraversalRuleID 越权路径注入在**域层**就被挡住，
// 连上游列表都不该拉（无需为非法输入消耗上游资源）。
func TestNatDeleteRejectsPathTraversalRuleID(t *testing.T) {
	up := newRouteStub(t)
	uc := newNatUseCase(t, testService(1), &stubTargets{target: targetForStub(up)})

	err := uc.Delete(context.Background(), &DeleteNatRuleInput{
		ServiceID: 1, UserID: 7, RuleID: "../vnc_ticket", IdempotencyKey: "idem-key-0123456789",
	})
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("路径注入应 422，实际 %v", err)
	}
	if n := len(up.requestsSnapshot()); n != 0 {
		t.Fatalf("非法 rule_id 不得打到上游，实际 %d 次", n)
	}
}
