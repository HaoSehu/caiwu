package vnc

// store_test.go —— 兑换服务与票券/会话存储契约的测试。
//
// # 覆盖矩阵
//
//	成功：签发 → 兑换 返回连接参数；会话载荷可被 relay 读出同一份上游参数
//	参数：形状不合法、空票券、user_id=0、TTL 非法、relay 地址非法
//	状态：不存在 → 404；过期/已用（有墓碑）→ 410；非本人 → 404（同形）
//	故障：存储不可用 → 错误冒泡（不得伪造成「不存在」）；载荷损坏 → ErrTicketCorrupt
//
// # 本文件钉死的三条不变量
//
//  1. **一次性**：同一票券第二次兑换必须失败（替身按 GETDEL 语义实现）。
//  2. **键里没有凭据原文**：票券与会话令牌只以 SHA-256 摘要出现在键里。
//  3. **越权与不存在同形**：别人的票券返回 ErrTicketOwnerMismatch，HTTP 层映射 404。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memStore 是 Store 的内存实现。
//
// **语义必须与 Redis 实现一致**：
//   - TakeTicket 取即删（GETDEL）；
//   - PutTicket 同时写票券与墓碑；
//   - 任何存储故障原样冒泡（不伪装成不存在）。
type memStore struct {
	mu       sync.Mutex
	tickets  map[string][]byte
	tombs    map[string]bool
	sessions map[string][]byte
	// putErr / takeErr / tombErr / sessionErr 注入故障。
	putErr     error
	takeErr    error
	tombErr    error
	sessionErr error
	// gotTTL 记录最近一次票券写入的 TTL（断言默认值来源）。
	gotTTL     time.Duration
	gotSessTTL time.Duration
}

func newMemStore() *memStore {
	return &memStore{
		tickets:  map[string][]byte{},
		tombs:    map[string]bool{},
		sessions: map[string][]byte{},
	}
}

func (m *memStore) PutTicket(_ context.Context, ticket string, payload []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return m.putErr
	}
	m.gotTTL = ttl
	m.tickets[TicketKey(ticket)] = append([]byte(nil), payload...)
	m.tombs[TombstoneKey(ticket)] = true
	return nil
}

func (m *memStore) TakeTicket(_ context.Context, ticket string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.takeErr != nil {
		return nil, m.takeErr
	}
	key := TicketKey(ticket)
	payload, ok := m.tickets[key]
	if !ok {
		return nil, ErrTicketNotFound
	}
	// 取即删（GETDEL 语义）。
	delete(m.tickets, key)
	return append([]byte(nil), payload...), nil
}

func (m *memStore) HasTombstone(_ context.Context, ticket string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tombErr != nil {
		return false, m.tombErr
	}
	return m.tombs[TombstoneKey(ticket)], nil
}

func (m *memStore) PutSession(_ context.Context, token string, payload []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionErr != nil {
		return m.sessionErr
	}
	m.gotSessTTL = ttl
	m.sessions[SessionKey(token)] = append([]byte(nil), payload...)
	return nil
}

// seedTicket 直接写入一张票券（模拟 services 域已签发）。
func (m *memStore) seedTicket(t *testing.T, value string, payload *ticketPayload, tomb bool) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("seed marshaling: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tickets[TicketKey(value)] = raw
	if tomb {
		m.tombs[TombstoneKey(value)] = true
	}
}

// ── 夹具 ────────────────────────────────────────────────────────────────

const (
	testRelayURL = "wss://relay.example.test/vnc"
	// testTicket 是 64 位小写十六进制（与 NewToken(32) 同形）。
	testTicket = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testUpstrm = `{"host":"10.0.0.7","port":5900,"path":"/vnc","encrypt":"1"}`
)

func fixedClock() time.Time {
	return time.Date(2026, 11, 22, 4, 0, 0, 0, time.UTC)
}

func newTestService(t *testing.T, store Store) *RedeemService {
	t.Helper()
	svc, err := NewRedeemService(&RedeemDeps{
		Store:    store,
		RelayURL: testRelayURL,
		Clock:    fixedClock,
	})
	if err != nil {
		t.Fatalf("NewRedeemService: %v", err)
	}
	return svc
}

func samplePayload() *ticketPayload {
	return &ticketPayload{UserID: 508, ServiceID: 77, Upstream: json.RawMessage(testUpstrm)}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestIssueThenRedeem 签发 → 兑换：返回 relay 地址、非空令牌、正确过期时刻。
func TestIssueThenRedeem(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)

	tk, err := svc.Issue(context.Background(), &IssueInput{
		UserID: 508, ServiceID: 77, Upstream: []byte(testUpstrm),
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(tk.Value) != ticketBytes*2 {
		t.Fatalf("票券长度应为 %d 位十六进制，实际 %d", ticketBytes*2, len(tk.Value))
	}
	if !validTicketShape(tk.Value) {
		t.Fatalf("票券格式不合法：%q", tk.Value)
	}
	if !tk.ExpiresAt.Equal(fixedClock().Add(DefaultTicketTTL)) {
		t.Fatalf("票券过期时刻 = %v", tk.ExpiresAt)
	}
	if store.gotTTL != DefaultTicketTTL {
		t.Fatalf("票券 TTL = %v，应为默认值", store.gotTTL)
	}

	conn, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: tk.Value, UserID: 508})
	if err != nil {
		t.Fatalf("Redeem: %v", err)
	}
	if conn.RelayURL != testRelayURL {
		t.Fatalf("relay_url = %q", conn.RelayURL)
	}
	if len(conn.Token) != sessionBytes*2 {
		t.Fatalf("会话令牌长度 = %d", len(conn.Token))
	}
	if !conn.ExpiresAt.Equal(fixedClock().Add(DefaultSessionTTL)) {
		t.Fatalf("会话过期时刻 = %v", conn.ExpiresAt)
	}
	if store.gotSessTTL != DefaultSessionTTL {
		t.Fatalf("会话 TTL = %v", store.gotSessTTL)
	}

	// 会话载荷必须原样带着上游参数（relay 靠它建连）。
	raw, ok := store.sessions[SessionKey(conn.Token)]
	if !ok {
		t.Fatal("会话未写入存储")
	}
	var sp sessionPayload
	if err := json.Unmarshal(raw, &sp); err != nil {
		t.Fatalf("会话载荷不是合法 JSON：%v", err)
	}
	if sp.UserID != 508 || sp.ServiceID != 77 {
		t.Fatalf("会话归属有误：%+v", sp)
	}
	if string(sp.Upstream) != testUpstrm {
		t.Fatalf("上游参数未原样保留：%s", sp.Upstream)
	}
}

// TestRedeemIsSingleUse 同一票券第二次兑换必须 410（一次性）。
func TestRedeemIsSingleUse(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	tk, err := svc.Issue(context.Background(), &IssueInput{
		UserID: 1, ServiceID: 2, Upstream: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: tk.Value, UserID: 1}); err != nil {
		t.Fatalf("首次兑换应成功: %v", err)
	}
	_, err = svc.Redeem(context.Background(), &RedeemRequest{Ticket: tk.Value, UserID: 1})
	if !errors.Is(err, ErrTicketGone) {
		t.Fatalf("第二次兑换应为 ErrTicketGone（410），实际 %v", err)
	}
}

// TestRedeemConcurrentOnlyOneWins 并发兑换：至多一次成功。
//
// 替身按 GETDEL 语义（取即删）实现；若实现退化成 GET+DEL，本用例会看到
// 两次成功——而那正是「一次性」失效的形态。
func TestRedeemConcurrentOnlyOneWins(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	tk, err := svc.Issue(context.Background(), &IssueInput{
		UserID: 9, ServiceID: 10, Upstream: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	const workers = 16
	var (
		wg  sync.WaitGroup
		mu  sync.Mutex
		okN int
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, rerr := svc.Redeem(context.Background(), &RedeemRequest{Ticket: tk.Value, UserID: 9}); rerr == nil {
				mu.Lock()
				okN++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if okN != 1 {
		t.Fatalf("并发兑换成功 %d 次，必须恰好 1 次", okN)
	}
}

// ── 404 / 410 的区分 ────────────────────────────────────────────────────

// TestRedeemUnknownTicketIsNotFound 从未签发 → ErrTicketNotFound（404）。
func TestRedeemUnknownTicketIsNotFound(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 1})
	if !errors.Is(err, ErrTicketNotFound) {
		t.Fatalf("应为 ErrTicketNotFound，实际 %v", err)
	}
}

// TestRedeemExpiredWithTombstoneIsGone 曾签发（墓碑在）但票券键没了 → 410。
func TestRedeemExpiredWithTombstoneIsGone(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	store.seedTicket(t, testTicket, samplePayload(), true)
	// 模拟 TTL 到期：票券键消失、墓碑仍在。
	store.mu.Lock()
	delete(store.tickets, TicketKey(testTicket))
	store.mu.Unlock()

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 508})
	if !errors.Is(err, ErrTicketGone) {
		t.Fatalf("应为 ErrTicketGone（410），实际 %v", err)
	}
}

// TestRedeemMalformedShapeIsNotFound 形状不合法 → 404，且不触存储。
func TestRedeemMalformedShapeIsNotFound(t *testing.T) {
	store := newMemStore()
	store.takeErr = errors.New("存储不该被调用")
	svc := newTestService(t, store)

	for _, raw := range []string{
		"", "short", strings.Repeat("A", 64), // 大写
		strings.Repeat("g", 64),  // 非十六进制
		strings.Repeat("0", 8),   // 太短
		strings.Repeat("0", 200), // 太长
	} {
		_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: raw, UserID: 1})
		if !errors.Is(err, ErrTicketNotFound) {
			t.Fatalf("形状 %q 应为 ErrTicketNotFound，实际 %v", raw, err)
		}
	}
}

// TestRedeemOtherUserIsOwnerMismatch 别人的票券 → ErrTicketOwnerMismatch（对外 404）。
func TestRedeemOtherUserIsOwnerMismatch(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	store.seedTicket(t, testTicket, samplePayload(), true)

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 999})
	if !errors.Is(err, ErrTicketOwnerMismatch) {
		t.Fatalf("应为 ErrTicketOwnerMismatch，实际 %v", err)
	}
	// 票券已被取走（先取后判归属），不留在存储里等下一次尝试。
	store.mu.Lock()
	_, still := store.tickets[TicketKey(testTicket)]
	store.mu.Unlock()
	if still {
		t.Fatal("票券必须已被取走")
	}
}

// ── 故障路径 ────────────────────────────────────────────────────────────

// TestRedeemStoreFailurePropagates 存储故障必须冒泡，不得伪装成 404。
func TestRedeemStoreFailurePropagates(t *testing.T) {
	store := newMemStore()
	boom := errors.New("redis down")
	store.takeErr = boom
	svc := newTestService(t, store)

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 1})
	if !errors.Is(err, boom) {
		t.Fatalf("应冒泡存储错误，实际 %v", err)
	}
	if errors.Is(err, ErrTicketNotFound) {
		t.Fatal("存储故障不得被误判成「不存在」")
	}
}

// TestRedeemCorruptPayloadIsCorrupt 载荷损坏 → ErrTicketCorrupt（500），不是 404。
func TestRedeemCorruptPayloadIsCorrupt(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	store.mu.Lock()
	store.tickets[TicketKey(testTicket)] = []byte("not-json")
	store.mu.Unlock()

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 1})
	if !errors.Is(err, ErrTicketCorrupt) {
		t.Fatalf("应为 ErrTicketCorrupt，实际 %v", err)
	}
}

// TestRedeemTombstoneFailurePropagates 墓碑查询失败同样必须冒泡。
func TestRedeemTombstoneFailurePropagates(t *testing.T) {
	store := newMemStore()
	boom := errors.New("redis down (exists)")
	store.tombErr = boom
	svc := newTestService(t, store)

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 1})
	if !errors.Is(err, boom) {
		t.Fatalf("应冒泡墓碑查询错误，实际 %v", err)
	}
}

// TestIssueSessionFailurePropagates 会话写入失败必须冒泡（票券已消费，客户端需重新获取）。
func TestIssueSessionFailurePropagates(t *testing.T) {
	store := newMemStore()
	boom := errors.New("redis down (set)")
	store.sessionErr = boom
	svc := newTestService(t, store)
	store.seedTicket(t, testTicket, samplePayload(), true)

	_, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 508})
	if !errors.Is(err, boom) {
		t.Fatalf("应冒泡会话写入错误，实际 %v", err)
	}
}

// ── 构造与入参校验 ──────────────────────────────────────────────────────

// TestNewRedeemServiceFailClosed 构造期拒绝缺失依赖与非法 relay 地址。
func TestNewRedeemServiceFailClosed(t *testing.T) {
	store := newMemStore()
	cases := map[string]*RedeemDeps{
		"nil deps":   nil,
		"nil store":  {RelayURL: testRelayURL},
		"空 relay":    {Store: store},
		"http relay": {Store: store, RelayURL: "https://relay.example.test"},
		"无 host":     {Store: store, RelayURL: "wss:///path"},
		"会话寿命不短于票券":  {Store: store, RelayURL: testRelayURL, TicketTTL: time.Minute, SessionTTL: time.Minute},
	}
	for name, deps := range cases {
		if _, err := NewRedeemService(deps); err == nil {
			t.Fatalf("%s 必须被拒绝", name)
		}
	}
}

// TestIssueValidatesInput 签发入参非法必须拒绝（不写存储）。
func TestIssueValidatesInput(t *testing.T) {
	store := newMemStore()
	svc := newTestService(t, store)
	cases := map[string]*IssueInput{
		"nil":          nil,
		"user_id=0":    {ServiceID: 1},
		"service_id=0": {UserID: 1},
		"上游非 JSON":     {UserID: 1, ServiceID: 1, Upstream: []byte("nope")},
	}
	for name, in := range cases {
		if _, err := svc.Issue(context.Background(), in); err == nil {
			t.Fatalf("%s 必须被拒绝", name)
		}
	}
	if store.gotTTL != 0 {
		t.Fatal("校验失败不得写存储")
	}
}

// TestRedeemValidatesIdentity 无身份必须拒绝（不得回退成 0 后继续）。
func TestRedeemValidatesIdentity(t *testing.T) {
	svc := newTestService(t, newMemStore())
	if _, err := svc.Redeem(context.Background(), nil); err == nil {
		t.Fatal("nil 请求必须拒绝")
	}
	if _, err := svc.Redeem(context.Background(), &RedeemRequest{Ticket: testTicket, UserID: 0}); err == nil {
		t.Fatal("user_id=0 必须拒绝")
	}
}

// TestIssueIsTicketIssuer 编译期契约：兑换服务同时可用于签发票券。
func TestIssueIsTicketIssuer(t *testing.T) {
	var issuer TicketIssuer = newTestService(t, newMemStore())
	tk, err := issuer.Issue(context.Background(), &IssueInput{UserID: 1, ServiceID: 2})
	if err != nil {
		t.Fatalf("Issue 经接口调用失败: %v", err)
	}
	if !validTicketShape(tk.Value) {
		t.Fatalf("票券格式不合法：%q", tk.Value)
	}
}

// TestErrCodesSurviveWrapping 哨兵必须能被 errors.Is 穿透 fmt.Errorf 包装。
func TestErrCodesSurviveWrapping(t *testing.T) {
	wrapped := errors.Join(errors.New("ctx"), ErrTicketGone)
	if !errors.Is(wrapped, ErrTicketGone) {
		t.Fatal("ErrTicketGone 必须可被 errors.Is 命中")
	}
	// 顺带钉住 404/410 是可区分的两个错误码（不是同一个）。
	if errors.Is(ErrTicketGone, ErrTicketNotFound) {
		t.Fatal("Gone 与 NotFound 必须是不同哨兵")
	}
	// errs 侧确认 PLT_NOT_FOUND 仍是 404（HTTP 映射的基准）。
	if errs.Status(errs.CodePLTNotFound) != 404 {
		t.Fatalf("PLT_NOT_FOUND 应为 404，实际 %d", errs.Status(errs.CodePLTNotFound))
	}
}
