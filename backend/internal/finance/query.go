package finance

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// LedgerQuery 是流水查询条件。
//
// **必须支持按时间范围分页**：旧系统客户端流水有分页，管理端**零路由**
// （`grep -n "ledger" routes/v2-admin.php` 零命中）——运营核查
// ack_pending / 对账差异时看不到全站流水。
type LedgerQuery struct {
	// UserID 为 0 表示不限用户（**仅管理端可用**）
	UserID uint64
	// AccountType 为空表示不限（cash / referral / …）
	AccountType string
	// EventType 为空表示不限
	EventType EventType
	// SourceType / SourceID 用于追溯某笔业务
	SourceType string
	SourceID   *uint64
	// From / To 是创建时间范围（闭区间）
	From *time.Time
	To   *time.Time
	// Limit / Offset 分页
	Limit  int
	Offset int
}

// LedgerQueryRepository 是流水查询的持久化契约（只读）。
type LedgerQueryRepository interface {
	ServiceLedgerReader
	Query(ctx context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error)
}

// LedgerQueryService 是流水查询服务。
type LedgerQueryService struct {
	repo LedgerQueryRepository
}

// NewLedgerQueryService 构造服务。
func NewLedgerQueryService(repo LedgerQueryRepository) (*LedgerQueryService, error) {
	if repo == nil {
		return nil, errors.New("finance: LedgerQueryRepository 不能为 nil")
	}
	return &LedgerQueryService{repo: repo}, nil
}

// 分页上限。
const (
	// DefaultQueryLimit 是默认每页条数
	DefaultQueryLimit = 20
	// MaxQueryLimit 是最大每页条数（与 API-DESIGN §1.2 的 page_size 上限一致）
	MaxQueryLimit = 100
)

// QueryClient 是**用户端**流水查询：强制限定 userID。
//
// **越权防护**：userID 由服务端从 JWT 取，不由客户端传。
// 调用方（client handler）必须从 claims 取 userID 再调用本方法。
func (s *LedgerQueryService) QueryClient(ctx context.Context, userID uint64, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	if userID == 0 {
		return nil, 0, errs.New(errs.CodeFINAmountInvalid, "userID 不能为 0")
	}
	// **强制覆盖**：即使调用方传了别的 userID，也以参数为准
	q.UserID = userID
	return s.query(ctx, q)
}

// QueryAdmin 是**管理端**全站流水查询：可跨用户。
//
// 旧系统没有这个入口（管理端仅用户详情页可看单用户流水），
// 导致运营无法核对「ack_pending / 对账差异」涉及的流水。
func (s *LedgerQueryService) QueryAdmin(ctx context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	return s.query(ctx, q)
}

// query 是统一实现（分页参数归一 + 时间范围校验）。
// query 是统一实现。q 用指针：归一化（limit/offset）需就地生效，
// 且 96 字节结构体按值传递会触发 gocritic 的 hugeParam。
func (s *LedgerQueryService) query(ctx context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	// 分页归一
	if q.Limit <= 0 {
		q.Limit = DefaultQueryLimit
	}
	if q.Limit > MaxQueryLimit {
		q.Limit = MaxQueryLimit
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	// 时间范围：From 必须 <= To
	if q.From != nil && q.To != nil && q.From.After(*q.To) {
		return nil, 0, errs.New(errs.CodeFINAmountInvalid, "时间范围的起点必须早于终点")
	}

	// 事件类型：非空时必须是已登记类型
	if q.EventType != "" && !q.EventType.Valid() {
		return nil, 0, errs.Newf(errs.CodeFINAmountInvalid, "未登记的事件类型 %q", q.EventType)
	}

	entries, total, err := s.repo.Query(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	if entries == nil {
		entries = []LedgerEntry{}
	}
	return entries, total, nil
}
