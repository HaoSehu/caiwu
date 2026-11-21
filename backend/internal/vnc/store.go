// store.go —— 票券与会话的存储契约。
//
// 契约放在域层、实现放在 `cmd/adapter`（Redis）：域不 import go-redis，
// 这样「一次性语义」可以被内存替身与真实 Redis 分别验证，而服务层逻辑
// 只有一份。
package vnc

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// TicketStore 是票券的持久化契约。
//
// **入参是票券原文，不是键**：摘要算法、键前缀与墓碑语义都是域层不变量
// （见 keys.go）。让适配器收键字符串会逼它「从键反推墓碑键」或「自己拼一份」，
// 两条路都会在摘要算法变更时漂移，而漂移的表现是「签发侧写入、兑换侧查不到」。
//
// 实现方必须保证的三条语义（缺一条都会削弱兑换的一次性）：
//
//  1. **TakeTicket 是原子的「取并删」**：同一票券的两次并发兑换，至多一次返回
//     载荷。实现成 GET + DEL 会让两次兑换都成功、各签发一份 relay 会话。
//  2. **PutTicket 同时写墓碑**：票券键与墓碑键一次下发（管道/事务）。
//     墓碑缺失会让过期票券退化成 404，用户看到「链接无效」而非「请重新获取」。
//  3. **失败即错误**：存储不可用返回 error，绝不当成「票券不存在」。
//     后者会把一次 Redis 抖动变成「所有链接突然失效」且无法排查。
type TicketStore interface {
	// PutTicket 写入票券（TTL 由调用方给定），并写墓碑。
	PutTicket(ctx context.Context, ticket string, payload []byte, ttl time.Duration) error
	// TakeTicket 原子取走票券载荷；不存在返回 ErrTicketNotFound。
	TakeTicket(ctx context.Context, ticket string) ([]byte, error)
	// HasTombstone 报告该票券是否曾签发过（用于区分 410 与 404）。
	HasTombstone(ctx context.Context, ticket string) (bool, error)
}

// SessionStore 是 relay 会话的持久化契约。
//
// 只写不读：会话令牌的消费方是 relay 进程，不是 API。API 签发后即结束，
// 读路径不存在——若将来 API 也需要校验令牌，再在此追加 Get（并同时定义
// 「读是否作废」的语义，二者不可含糊）。
type SessionStore interface {
	// PutSession 写入会话（键由域层从令牌原文推出），TTL 由调用方给定。
	PutSession(ctx context.Context, token string, payload []byte, ttl time.Duration) error
}

// TicketIssuer 是「签发一张票券」的能力（供 services 域经适配层调用）。
//
// 它定义在 vnc 域而不是 adapter：services 域签发时必须复用**同一份**键格式、
// 摘要算法与墓碑语义，否则兑换侧永远查不到签发票。
//
// 实现方必须是 `*RedeemService`（见其 Issue），或一个等价包装。
type TicketIssuer interface {
	Issue(ctx context.Context, in *IssueInput) (*Ticket, error)
}

// 编译期断言：兑换服务同时是签发能力。
var _ TicketIssuer = (*RedeemService)(nil)

// Store 是存储的聚合契约（实现方一次提供两者）。
type Store interface {
	TicketStore
	SessionStore
}

// ── 服务 ────────────────────────────────────────────────────────────────

// RedeemDeps 是兑换服务的依赖。
type RedeemDeps struct {
	// Store 必填：没有存储就没有一次性语义（进程内 map 在多实例下不成立）。
	Store Store
	// RelayURL 是 relay 的公网 WebSocket 地址（wss://…）。
	//
	// **构造期拒绝空值**：返回一个空 relay_url 会让前端连到一个空地址，
	// 表现为「一片黑屏」，而服务端没有任何错误可查。
	RelayURL string
	// TicketTTL / SessionTTL 可选；零值用 DefaultTicketTTL / DefaultSessionTTL。
	TicketTTL  time.Duration
	SessionTTL time.Duration
	// Clock 可选（测试注入）；nil 用 time.Now。
	Clock func() time.Time
}

// RedeemService 是「签发票券 + 兑换连接参数」的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewRedeemService 构造。
type RedeemService struct {
	store      Store
	relayURL   string
	ticketTTL  time.Duration
	sessionTTL time.Duration
	clock      func() time.Time
}

// NewRedeemService 构造；任一必填依赖缺失即拒绝（fail-closed）。
func NewRedeemService(deps *RedeemDeps) (*RedeemService, error) {
	switch {
	case deps == nil:
		return nil, errors.New("vnc: RedeemDeps 不能为 nil")
	case deps.Store == nil:
		return nil, errors.New("vnc: Store 不能为 nil（一次性语义必须由存储保证）")
	case !validRelayURL(deps.RelayURL):
		return nil, errors.New("vnc: RelayURL 必须是 ws:// 或 wss:// 地址（否则前端连不上且无错误可查）")
	}
	ttl := deps.TicketTTL
	if ttl <= 0 {
		ttl = DefaultTicketTTL
	}
	sttl := deps.SessionTTL
	if sttl <= 0 {
		sttl = DefaultSessionTTL
	}
	if sttl >= ttl {
		// 会话寿命必须短于票券：否则「换出来的令牌」比「换它的凭据」活得更久，
		// 票券的一次性语义就失去意义（丢一个令牌比丢一张票券更危险）。
		return nil, errors.New("vnc: 会话有效期必须短于票券有效期")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &RedeemService{
		store:      deps.Store,
		relayURL:   trimRelayURL(deps.RelayURL),
		ticketTTL:  ttl,
		sessionTTL: sttl,
		clock:      clock,
	}, nil
}

// IssueInput 是签发一张票券的入参（由 services 域经适配层构造）。
type IssueInput struct {
	// UserID 是当前会员（只来自 claims）。
	UserID uint64
	// ServiceID 是票券绑定的服务实例。
	ServiceID uint64
	// Upstream 是 relay 建连所需的上游参数（不透明 JSON，可能含 VNC 密码）。
	Upstream []byte
}

// Issue 签发票券并写入存储。
//
// 返回的 Ticket.Value 是**唯一一次**出现的原文；调用方必须原样交给客户端，
// 不得写日志、不得落库。
func (s *RedeemService) Issue(ctx context.Context, in *IssueInput) (*Ticket, error) {
	if in == nil {
		return nil, errors.New("vnc: 签发票券的入参不能为 nil")
	}
	value, err := NewToken(ticketBytes)
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	t := &Ticket{
		Value:     value,
		UserID:    in.UserID,
		ServiceID: in.ServiceID,
		Upstream:  in.Upstream,
		ExpiresAt: now.Add(s.ticketTTL),
	}
	payload, err := encodeTicket(t)
	if err != nil {
		return nil, err
	}
	if perr := s.store.PutTicket(ctx, value, payload, s.ticketTTL); perr != nil {
		return nil, perr
	}
	return t, nil
}

// RedeemRequest 是兑换的入参。
type RedeemRequest struct {
	// Ticket 是路径里的票券原文。
	Ticket string
	// UserID 是当前会员（只来自 claims）。
	UserID uint64
}

// Connection 是兑换结果（契约 `VncConnection`）。
//
// `Token` 是 relay 会话令牌原文：只出现在本次响应里，不落日志、不进审计。
type Connection struct {
	RelayURL  string
	Token     string
	ExpiresAt time.Time
}

// Redeem 兑换一张票券。
//
// 顺序（顺序即语义）：
//
//  1. 形状校验 → 404（凭据形状不对的请求不付出 SHA-256 与存储往返）；
//  2. **原子取走**票券：成功即已失效（无论后续归属检查是否通过——
//     这是刻意的：别人的票券也不该留在存储里等下一次尝试）；
//  3. 归属校验 → 404（越权与不存在同形）；
//  4. 载荷解析失败 → 500（ErrTicketCorrupt，**不是** 404）；
//  5. 写入会话 → 返回连接参数。
//
// 第 2 步先于第 3 步的代价是「攻击者拿别人的票券能让它失效」。票券是
// 256 bit 随机值，拿到原文的人本来就等同于拿到了控制台；而且票据寿命只有
// 5 分钟，这个代价远小于「先查归属再取」带来的并发窗口（那会让同一票券
// 在两次并发请求里都被读出）。
func (s *RedeemService) Redeem(ctx context.Context, req *RedeemRequest) (*Connection, error) {
	if req == nil {
		return nil, errors.New("vnc: 兑换入参不能为 nil")
	}
	if req.UserID == 0 {
		return nil, errors.New("vnc: 兑换必须有会员身份")
	}
	raw := normalizeTicket(req.Ticket)
	if !validTicketShape(raw) {
		return nil, ErrTicketNotFound
	}

	payloadRaw, err := s.store.TakeTicket(ctx, raw)
	if err != nil {
		if errors.Is(err, ErrTicketNotFound) {
			// 票券键已不存在：区分「曾签发（过期/已用）」与「从未存在」。
			gone, terr := s.store.HasTombstone(ctx, raw)
			if terr != nil {
				return nil, terr
			}
			if gone {
				return nil, ErrTicketGone
			}
			return nil, ErrTicketNotFound
		}
		return nil, err
	}

	payload, derr := decodeTicket(payloadRaw)
	if derr != nil {
		// 载荷损坏：票券已经被取走（不会再次兑换），这里报 500 让监控看到。
		// **不记票券原文，也不记键**：摘要虽不可逆，但仍能把「最近有人试过
		// 哪几张票券」串起来，而这些票券里可能有尚未过期的那一张。
		slog.ErrorContext(ctx, "vnc: 票券载荷损坏（兑换已失败，票券已被消费）",
			slog.String("error", derr.Error()))
		return nil, derr
	}
	if payload.UserID != req.UserID {
		return nil, ErrTicketOwnerMismatch
	}

	sessionToken, err := NewToken(sessionBytes)
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	expiresAt := now.Add(s.sessionTTL)
	sess := &Session{
		Token:     sessionToken,
		UserID:    payload.UserID,
		ServiceID: payload.ServiceID,
		Upstream:  payload.Upstream,
		ExpiresAt: expiresAt,
	}
	sessPayload, err := encodeSession(sess)
	if err != nil {
		return nil, err
	}
	if err := s.store.PutSession(ctx, sessionToken, sessPayload, s.sessionTTL); err != nil {
		return nil, err
	}
	return &Connection{
		RelayURL:  s.relayURL,
		Token:     sessionToken,
		ExpiresAt: expiresAt,
	}, nil
}
