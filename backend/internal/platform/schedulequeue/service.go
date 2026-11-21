package schedulequeue

// 本文件是「调度队列作业」的用例层：列表 / 重试。
//
// # 两个用例
//
//	List   —— 按状态 / 聚合类型筛选分页
//	Retry  —— 把 failed / dead 的记录重置为 pending
//
// # 重试的顺序（顺序本身是规则）
//
//  1. **CAS 更新**（`WHERE id=? AND status IN ('failed','dead')`）；
//  2. 影响 0 行时**再读一次**，区分 404（不存在）与 409（状态不符）。
//
// 顺序不能反过来（先 Get 再 CAS）：成功路径会多一次查询，而失败路径本来
// 就是低频的。也不能只返回 409——那会让「ID 打错」看起来像「作业已成功」，
// 运营会去刷列表找一个不存在的 ID。与 alerts / schedule 两域同一口径。
//
// # 重试意味着什么（必须说清）
//
// 重置的是**投递**，不是业务动作。消费方按 `event_id` 去重（outbox 的
// 至少一次语义），因此重复投递不会产生第二笔业务副作用——但这依赖
// 消费方实现正确。真正的风险在**永远不重试**：一条 dead 的记录如果不
// 人工重置，就等于那笔业务事件永久丢失（例如「账单已支付」通知没发出）。
// 因此本域把重试做成显式动作，并在成功响应里回读重置后的状态。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 分页约束（与 httpx.MaxPageSize、契约 PageSize 的 maximum 一致）。
const maxPageSize = 100

// Repository 是队列作业的持久化契约，由 `cmd/adapter` 实现。
type Repository interface {
	// List 按筛选分页取作业（id 倒序）。
	//
	// dbStatuses 为空表示不筛状态；非空是 outbox 台账状态集合
	// （由 `Status.DBStatuses()` 展开）。queue / name 为空表示不筛。
	List(ctx context.Context, filter Filter, limit, offset int) ([]Record, error)
	// Count 统计条数，WHERE 必须与 List 逐字一致。
	Count(ctx context.Context, filter Filter) (int, error)
	// Get 按 id 取一条；不存在返回 ErrJobNotFound。
	Get(ctx context.Context, id uint64) (*Record, error)
	// Retry 把 **failed / dead** 的记录重置为 pending。
	//
	// 返回 false 表示状态不符（或行不存在），调用方据此回查区分 404 / 409。
	// 实现必须同时清空 claimed_at / claim_token 并把 attempts 归零：
	// 保留 attempts 会让下一次失败立刻撞上重试上限（表现为「重试了但马上又 dead」）。
	Retry(ctx context.Context, id uint64, now time.Time) (bool, error)
}

// Filter 是列表筛选条件；零值表示不筛。
type Filter struct {
	// Status 为空表示不按契约状态筛。
	Status Status
	// Queue 是 aggregate_type 的等值过滤（空表示不筛）。
	Queue string
	// Name 是 event_type 的等值过滤（空表示不筛）。
	//
	// 契约里 `name` 只是响应字段，没有对应的查询参数；本实现**不**暴露它
	// （见 http.go 的注释）。保留字段是为了将来产品要「按作业名过滤」时
	// 不需要改仓储契约。
	Name string
}

// DBStatuses 返回筛选用的台账状态集合（空表示不筛）。
func (f Filter) DBStatuses() []string {
	if f.Status == "" {
		return nil
	}
	return f.Status.DBStatuses()
}

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 作业仓储（必填）。
	Repository Repository
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
}

// Service 是队列作业域的用例集。
type Service struct {
	repo  Repository
	clock func() time.Time
}

// NewService 构造用例集；Repository 为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Repository == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"schedulequeue: Repository 不能为 nil（否则列表只能伪造空页）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: deps.Repository, clock: clock}, nil
}

// Clock 返回服务使用的时钟（测试用）。
func (s *Service) Clock() time.Time { return s.clock() }

// Page 是一页作业。
type Page struct {
	Items []Record
	Total int
}

// List 返回一页队列作业。
func (s *Service) List(ctx context.Context, f Filter, limit, offset int) (Page, error) {
	if limit < 1 || limit > maxPageSize {
		return Page{}, invalidf("page_size 必须在 1..%d 之间（收到 %d）", maxPageSize, limit).
			WithFields(fieldError("page_size", "超出允许范围"))
	}
	if offset < 0 {
		return Page{}, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}
	if f.Status != "" && !f.Status.Valid() {
		return Page{}, invalidf("不支持的作业状态: %s", string(f.Status)).
			WithFields(fieldError("status", "不支持的状态值"))
	}
	items, err := s.repo.List(ctx, f, limit, offset)
	if err != nil {
		return Page{}, fmt.Errorf("schedulequeue: 查询队列作业失败: %w", err)
	}
	total, err := s.repo.Count(ctx, f)
	if err != nil {
		return Page{}, fmt.Errorf("schedulequeue: 统计队列作业失败: %w", err)
	}
	if items == nil {
		items = []Record{} // 序列化成 [] 而不是 null
	}
	return Page{Items: items, Total: total}, nil
}

// Retry 重试一条 failed / dead 的作业，返回重置后的记录。
func (s *Service) Retry(ctx context.Context, id uint64) (*Record, error) {
	if id == 0 {
		return nil, ErrJobNotFound
	}
	ok, err := s.repo.Retry(ctx, id, s.clock().UTC())
	if err != nil {
		return nil, fmt.Errorf("schedulequeue: 重试队列作业失败: %w", err)
	}
	if !ok {
		return nil, s.explainCASMiss(ctx, id)
	}
	rec, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("schedulequeue: 回读重试后的作业失败: %w", err)
	}
	return rec, nil
}

// explainCASMiss 在 CAS 影响 0 行后给出准确原因。
//
// 两种可能：行不存在（404），或状态不符（409）。回查失败时**不**假装是
// 状态冲突：把回查错误一并返回，否则「数据库挂了」会被误报成「作业状态不对」。
func (s *Service) explainCASMiss(ctx context.Context, id uint64) error {
	rec, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrJobNotFound) {
			return ErrJobNotFound
		}
		return errors.Join(ErrJobNotRetryable,
			fmt.Errorf("schedulequeue: 回查作业状态失败: %w", err))
	}
	if rec == nil {
		return ErrJobNotFound
	}
	return fmt.Errorf("%w: 作业 #%d 当前状态为 %s，只有 failed 或重试耗尽的作业可以重试",
		ErrJobNotRetryable, id, string(normalizeStatus(rec.RawStatus)))
}
