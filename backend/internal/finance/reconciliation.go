package finance

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// DiffStatus 是对账差异的处理状态。
type DiffStatus string

const (
	// DiffOpen 待处理
	DiffOpen DiffStatus = "open"
	// DiffResolved 已处理（差异已解释或已修正）
	DiffResolved DiffStatus = "resolved"
	// DiffIgnored 已忽略（确认为可接受的长期差异，必须写明理由）
	DiffIgnored DiffStatus = "ignored"
)

// Valid 报告状态是否合法。
func (s DiffStatus) Valid() bool {
	switch s {
	case DiffOpen, DiffResolved, DiffIgnored:
		return true
	}
	return false
}

// ReconciliationDiff 是一条对账差异。
//
// **必须可被运营查询与处理**（P0 红队 B-2）：旧系统
// `finance_reconciliation_diffs` 只有写入方，`grep -rni "reconcil" routes/v2-admin.php`
// 零命中——差异产生了却无人能看到、无人能处理。
type ReconciliationDiff struct {
	ID         uint64
	ObjectType string
	ObjectID   uint64
	// ExpectedValue / ActualValue 用字符串存：差异可能是金额、行数、哈希，不限于数字
	ExpectedValue  string
	ActualValue    string
	Status         DiffStatus
	Details        []byte
	CreatedAt      time.Time
	ResolvedAt     *time.Time
	ResolvedBy     *uint64
	ResolutionNote string
}

// DiffRepository 是对账差异的持久化契约。
type DiffRepository interface {
	// Upsert 写入或更新差异（同一 object 只保留一条，与唯一键 uk_object 一致）。
	Upsert(ctx context.Context, d *ReconciliationDiff) (uint64, error)
	// List 按状态查询（运营用）。
	List(ctx context.Context, status DiffStatus, limit int) ([]ReconciliationDiff, error)
	// Resolve 标记为已处理/已忽略。
	//
	// **必须是条件更新**（`WHERE id=? AND status='open'`），返回受影响行数。
	// 否则并发核销会互相覆盖，且「不允许重复处理」的约束形同虚设。
	Resolve(ctx context.Context, id, operatorID uint64, status DiffStatus, note string) (int64, error)
	// CountOpen 统计未处理差异数（供告警与门禁）
	CountOpen(ctx context.Context) (int64, error)
}

// ReconciliationService 是对账差异服务。
type ReconciliationService struct {
	repo  DiffRepository
	clock func() time.Time
}

// NewReconciliationService 构造服务。
func NewReconciliationService(repo DiffRepository, clock func() time.Time) (*ReconciliationService, error) {
	if repo == nil {
		return nil, errors.New("finance: DiffRepository 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &ReconciliationService{repo: repo, clock: clock}, nil
}

// Record 记录一条对账差异。
//
// 由对账任务（system）调用。**同一对象重复上报会更新原记录**，
// 而不是产生一堆重复差异——否则运营无法判断「这条是新问题还是老问题」。
func (s *ReconciliationService) Record(ctx context.Context, d *ReconciliationDiff) (uint64, error) {
	if d == nil {
		return 0, errors.New("finance: 差异记录不能为 nil")
	}
	if d.ObjectType == "" {
		return 0, errs.New(errs.CodeFINAmountInvalid, "object_type 不能为空")
	}
	// 列宽 64（迁移 000032 从 32 放宽）：对账按「对象类型 + 差异种类」编键
	// （如 `finance_account:ledger_vs_account`），32 装不下。
	if len(d.ObjectType) > 64 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "object_type 超过 64 字符")
	}
	if d.ObjectID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "object_id 不能为 0")
	}
	if d.ExpectedValue == "" || d.ActualValue == "" {
		return 0, errs.New(errs.CodeFINAmountInvalid, "期望值与实际值都不能为空（否则无法判断差异）")
	}
	if len(d.ExpectedValue) > 128 || len(d.ActualValue) > 128 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "期望值/实际值超过 128 字符")
	}
	// 期望值与实际值相同 = 没有差异，不应记录
	if d.ExpectedValue == d.ActualValue {
		return 0, errs.New(errs.CodeFINAmountInvalid, "期望值与实际值相同，不构成差异")
	}
	// 差异只能以 open 状态创建。
	//
	// **不能允许调用方直接写 resolved/ignored**：那会绕过 `Resolve` 强制的
	// 「操作人 + 理由」校验，产生一条无人负责、无理由的「已处理」记录。
	// 对账任务（system）只负责**发现**差异，处理必须走 `Resolve`。
	if d.Status != "" && d.Status != DiffOpen {
		return 0, errs.Newf(errs.CodeFINAmountInvalid,
			"差异创建时状态只能是 %q（处理需走 Resolve，以记录操作人与理由）", DiffOpen)
	}
	d.Status = DiffOpen
	if d.CreatedAt.IsZero() {
		d.CreatedAt = s.clock()
	}
	return s.repo.Upsert(ctx, d)
}

// ListOpen 列出待处理差异（运营查询入口）。
func (s *ReconciliationService) ListOpen(ctx context.Context, limit int) ([]ReconciliationDiff, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	return s.repo.List(ctx, DiffOpen, limit)
}

// Resolve 处理一条差异。
//
// **必须记录处理人与理由**：
//   - 处理人用于追责
//   - 理由用于事后审计（「为什么这条差异可以不管」）
//
// 不允许处理 `open` 之外的记录（防止重复处理覆盖原始处理意见）。
func (s *ReconciliationService) Resolve(ctx context.Context, id, operatorID uint64, status DiffStatus, note string) error {
	if id == 0 {
		return errs.New(errs.CodeFINAmountInvalid, "差异 ID 不能为 0")
	}
	if operatorID == 0 {
		return errs.New(errs.CodeIDNForbidden, "处理对账差异必须记录操作人")
	}
	if status != DiffResolved && status != DiffIgnored {
		return errs.Newf(errs.CodeFINAmountInvalid,
			"处理结果只能是 %s 或 %s（不能设为 %s）", DiffResolved, DiffIgnored, status)
	}
	if note == "" {
		return errs.New(errs.CodeFINAmountInvalid, "处理对账差异必须写明理由（这是审计要求）")
	}
	if len(note) > 1000 {
		return errs.New(errs.CodeFINAmountInvalid, "理由超过 1000 字符")
	}
	affected, err := s.repo.Resolve(ctx, id, operatorID, status, note)
	if err != nil {
		return err
	}
	if affected == 0 {
		return errs.New(errs.CodeFINConcurrentModified,
			"该差异已被处理（或已不存在），请刷新后确认")
	}
	return nil
}

// OpenCount 返回未处理差异数。
//
// **用于门禁**：对账差异 > 0 时「财务重算一致」这条门禁不成立。
func (s *ReconciliationService) OpenCount(ctx context.Context) (int64, error) {
	return s.repo.CountOpen(ctx)
}

// RequireClean 断言没有未处理差异（门禁第 3 条用）。
//
// 返回未处理数量；> 0 时返回错误。调用方（对账脚本）据此决定退出码。
func (s *ReconciliationService) RequireClean(ctx context.Context) error {
	n, err := s.OpenCount(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return errs.Newf(errs.CodeFINConcurrentModified,
			"存在 %d 条未处理对账差异，财务重算一致性门禁不成立", n)
	}
	return nil
}
