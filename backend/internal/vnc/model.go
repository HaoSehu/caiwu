// model.go —— VNC 票券与会话的纯数据与不变量。
//
// 本文件**不做 I/O**：时间由调用方给定、随机数由工具函数产出（不触网、不触库）。
//
// # 三种凭据，三种寿命
//
//	票券（Ticket.Value）  发行 → 兑换，一次性，默认 5 分钟
//	会话（Session.Token） 兑换 → relay 建连，一次性，默认 60 秒
//	上游载荷（Ticket.Upstream）不透明字节，随会话一起交给 relay
//
// 三者都在**存储里只以 SHA-256 摘要作键**：键列表可能被备份、监控或只读
// 账号导出，凭据原文出现在键里等于多了一份副本。
package vnc

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// 凭据寿命。
const (
	// DefaultTicketTTL 是票券的有效期。
	//
	// 5 分钟：够用户在控制台点开新窗口、完成页面加载；又短到「链接被转发到
	// 聊天工具后基本已失效」。旧系统公开 token 取 10 分钟，那是**直接可用的**
	// noVNC 链接；本实现的票券还必须再兑换一次，因此可以更短。
	DefaultTicketTTL = 5 * time.Minute

	// DefaultSessionTTL 是 relay 会话令牌的有效期。
	//
	// 60 秒：只够一次 WebSocket 建连握手。旧系统 relay token 同样取 60 秒
	// （`CacheTtl::VNC_RELAY_TOKEN_SECONDS`）。令牌在 relay 校验后即可作废，
	// 寿命长于一次握手没有任何好处，只会放大「握手日志被翻出来」的窗口。
	DefaultSessionTTL = 60 * time.Second

	// tombstoneTTL 是「曾签发」墓碑的保留时长。
	//
	// 比票券寿命长 10 分钟：它的唯一用途是在票券过期/被兑换后把 404 与 410
	// 区分开。保留太久会让「一个月前的伪造票券」也拿到 410（等于确认该值
	// 曾被签发过），保留太短则刚过期的票券会退化成 404（用户看到「链接无效」
	// 而不是「请重新获取」）。
	tombstoneTTL = DefaultTicketTTL + 10*time.Minute
)

// 凭据形状。
const (
	// ticketBytes / sessionBytes 是随机凭据的熵。
	//
	// 32 字节（256 bit）与 24 字节（192 bit）都远超暴力枚举。票券取 32 是因为
	// 它是**可被转发**的凭据（出现在浏览器地址栏/历史记录里）；会话令牌只在
	// JSON 响应里出现一次，192 bit 已足够。
	ticketBytes  = 32
	sessionBytes = 24

	// minTicketLen / maxTicketLen 是路径参数的形状边界。
	//
	// 上界防止有人拿 10KB 的字符串来算摘要（每次兑换都会做一次 SHA-256）；
	// 下界不必精确——形状不符一律 404（见 RedeemService），不泄露「格式对了
	// 但票券不存在」与「格式不对」的差异。
	minTicketLen = 16
	maxTicketLen = 128
)

// ticketPattern 是票券的字符集：十六进制（发行方用 NewToken 产出）。
//
// 只允许小写十六进制：大小写不敏感会让「同一票券的两种写法」产生两个不同的
// 摘要，其中一份永远查不到——那正是「链接复制时被自动大写」这类真实故障的形态。
var ticketPattern = regexp.MustCompile(`^[0-9a-f]+$`)

// 领域哨兵。
var (
	// ErrTicketGone 表示票券曾签发但已过期或已被兑换（HTTP 410）。
	//
	// 与「不存在」（404）分开：410 告诉客户端「这个链接过期了，去重新获取」，
	// 404 则可能是伪造或路径写错。两者对用户的动作指引完全不同。
	ErrTicketGone = errors.New("vnc: 票据已过期或已使用")

	// ErrTicketNotFound 表示从未签发过该票券。
	ErrTicketNotFound = errors.New("vnc: 票据不存在")

	// ErrTicketCorrupt 表示存储里的票券载荷无法解析（数据损坏，500）。
	//
	// 与「不存在」严格区分：那是正常的过期/伪造路径，这是**我们自己写坏了**。
	// 若把损坏当成 404，损坏会长期无人发现——用户只会反复说「链接无效」。
	ErrTicketCorrupt = errors.New("vnc: 票据载荷损坏")

	// ErrTicketOwnerMismatch 表示票券属于另一个会员。
	//
	// 对外一律映射 404（越权与不存在同形）；保留独立哨兵是为了让测试与日志
	// 能区分「有人拿着别人的票券在试」与「票券真的不存在」。
	ErrTicketOwnerMismatch = errors.New("vnc: 票据不属于当前会员")
)

// Ticket 是一张刚签发的票券。
//
// `Value` 是**原文**，只在签发的那一刻存在：写入存储的是它的摘要，
// 返回值交给客户端后服务端不再持有。
type Ticket struct {
	// Value 是票券原文（64 位小写十六进制）。
	Value string
	// UserID 是票券归属的会员（兑换时必须与 claims 一致）。
	UserID uint64
	// ServiceID 是票券对应的服务实例。
	ServiceID uint64
	// Upstream 是 relay 建连所需的上游参数（host/port/path/encrypt 等）。
	//
	// **本域不解释它**：格式由 relay 与上游插件约定，vnc 域只负责「原样保管、
	// 原样交给 relay」。这样上游参数格式变化（不同插件族字段不同）不会
	// 穿透到本域。它可能含 VNC 密码，因此只进存储、不进日志、不进响应。
	Upstream json.RawMessage
	// ExpiresAt 是票券过期时刻（UTC）。
	ExpiresAt time.Time
}

// Validate 校验签发入参。
func (t *Ticket) Validate() error {
	if t == nil {
		return errors.New("vnc: 票券不能为 nil")
	}
	if t.UserID == 0 {
		return errors.New("vnc: 票券必须归属一个会员（user_id=0）")
	}
	if t.ServiceID == 0 {
		return errors.New("vnc: 票券必须绑定一个服务实例（service_id=0）")
	}
	if len(t.Upstream) > 0 && !json.Valid(t.Upstream) {
		// 不透明的载荷也必须是合法 JSON：存储里放半截字节，relay 侧会以
		// 「解析失败」处理，而那看起来像 relay 的 bug。
		return errors.New("vnc: 上游载荷必须是合法 JSON")
	}
	return nil
}

// ticketPayload 是票券在存储里的形状（**不含票券原文**）。
//
// 原文由键本身承载（键是摘要），值里再放一份原文等于把摘要的意义抵消掉。
type ticketPayload struct {
	UserID    uint64          `json:"uid"`
	ServiceID uint64          `json:"sid"`
	Upstream  json.RawMessage `json:"up,omitempty"`
}

// encodeTicket 把票券序列化为存储载荷。
func encodeTicket(t *Ticket) ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(ticketPayload{
		UserID:    t.UserID,
		ServiceID: t.ServiceID,
		Upstream:  t.Upstream,
	})
	if err != nil {
		return nil, fmt.Errorf("vnc: 序列化票券失败: %w", err)
	}
	return raw, nil
}

// decodeTicket 解析存储载荷。
//
// 空载荷、非 JSON、或字段缺失（uid/sid 为 0）一律 ErrTicketCorrupt：
// 这些都不可能由 encodeTicket 产出，出现即数据损坏。
func decodeTicket(raw []byte) (*ticketPayload, error) {
	if len(raw) == 0 {
		return nil, ErrTicketCorrupt
	}
	var p ticketPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTicketCorrupt, err)
	}
	if p.UserID == 0 || p.ServiceID == 0 {
		return nil, ErrTicketCorrupt
	}
	return &p, nil
}

// Session 是兑换成功后签发的一次性 relay 会话。
type Session struct {
	// Token 是会话令牌原文（48 位小写十六进制）。
	Token     string
	UserID    uint64
	ServiceID uint64
	Upstream  json.RawMessage
	ExpiresAt time.Time
}

// sessionPayload 是会话在存储里的形状（不含令牌原文）。
type sessionPayload struct {
	UserID    uint64          `json:"uid"`
	ServiceID uint64          `json:"sid"`
	Upstream  json.RawMessage `json:"up,omitempty"`
}

// encodeSession 序列化会话载荷。
func encodeSession(s *Session) ([]byte, error) {
	if s == nil || s.UserID == 0 || s.ServiceID == 0 {
		return nil, errors.New("vnc: 会话必须归属会员与服务实例")
	}
	raw, err := json.Marshal(sessionPayload{
		UserID:    s.UserID,
		ServiceID: s.ServiceID,
		Upstream:  s.Upstream,
	})
	if err != nil {
		return nil, fmt.Errorf("vnc: 序列化会话失败: %w", err)
	}
	return raw, nil
}

// NewToken 生成一个随机凭据（十六进制原文）。
//
// n 是字节数；熵源失败返回错误而不是降级到弱随机——VNC 凭据是「知道即能用」，
// 弱随机会直接变成越权通道。
func NewToken(n int) (string, error) {
	if n <= 0 {
		return "", errors.New("vnc: 随机凭据长度必须为正")
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("vnc: 生成随机凭据失败（熵源不可用）: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// validTicketShape 报告路径参数是否具备票券形状。
//
// 只做**便宜的**形状检查（长度 + 字符集），不判断是否存在：
// 形状不符的请求连一次 SHA-256 与一次 Redis 往返都不该付出。
func validTicketShape(raw string) bool {
	if len(raw) < minTicketLen || len(raw) > maxTicketLen {
		return false
	}
	return ticketPattern.MatchString(raw)
}

// normalizeTicket 归一化路径参数（去空白）。
//
// **不做大小写归一**：见 ticketPattern 的注释——大小写是摘要的一部分。
func normalizeTicket(raw string) string { return strings.TrimSpace(raw) }
