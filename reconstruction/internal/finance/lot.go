package finance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// FundingLot 是一笔入账形成的资金批次。
//
// **FIFO 消费**（DOMAIN-MODEL §2.1.2）：出账按**批次主键升序**从最早的批次扣，
// 不按时间——历史回放存在空时间（旧系统迁移时 `created_at` 可能为空）。
type FundingLot struct {
	ID             uint64
	LotNo          string
	AccountID      uint64
	UserID         uint64
	EntryID        uint64
	SourceType     string
	SourceID       *uint64
	OriginType     string
	OriginID       *uint64
	AmountCents    int64
	RemainingCents int64
	// DataQuality 取值：normal / legacy_restore / calibration / calibration_shortfall
	// calibration* 允许 remaining 与 amount 为负（迁移期差额，见迁移文件 CHECK）
	DataQuality string
	CreatedAt   time.Time
}

// DataQualityNormal 是正常批次的 data_quality。
const DataQualityNormal = "normal"

// IsCalibration 报告该批次是否为校准批次（允许负值）。
func (l *FundingLot) IsCalibration() bool {
	return len(l.DataQuality) >= 11 && l.DataQuality[:11] == "calibration"
}

// Consumption 是一条消费映射：某次出账从哪些批次各扣了多少。
type Consumption struct {
	ID          uint64
	AccountID   uint64
	UserID      uint64
	LotID       uint64
	EntryID     uint64
	SourceType  string
	SourceID    *uint64
	AmountCents int64
	// RestoredCents 已回补；RefundedCents 已追认退款
	RestoredCents int64
	RefundedCents int64
	// RestoredEntryID 回补对应的台账行
	RestoredEntryID *uint64
	CreatedAt       time.Time
}

// FundingLotRepository 是批次的持久化契约。
type FundingLotRepository interface {
	// Insert 写入一个批次。
	//
	// **实现方必须对 `entry_id` 建唯一约束**（一个入账台账行只能对应一个批次）。
	// 否则重试或并发的 `CreateLot` 会为同一笔入账写两个批次，
	// 导致 `Σ 批次剩余 != 账户余额`，且 FIFO 会把同一笔钱消费两次。
	// 冲突时必须返回唯一键错误，不得静默成功。
	Insert(ctx context.Context, l *FundingLot) (uint64, error)
	// ListForFIFO 按**主键升序**返回该账户还有剩余的批次（行锁读）。
	//
	// 必须在事务内调用：出账要锁住这些批次直到消费映射写完。
	ListForFIFO(ctx context.Context, accountID uint64) ([]FundingLot, error)
	// ListAll 按主键升序返回该账户的**全部**批次（不加锁、不过滤剩余）。
	//
	// **专供账务恒等式校验**：`ListForFIFO` 的 SQL 带 `remaining_cents > 0`，
	// 会把负数校准批次（迁移期差额）排除在外，用它求和得到的永远不是
	// 「Σ 批次剩余」，带校准批次的账户必然假失败或假通过（审计 FIN-LOT-2）。
	// 因此求和必须走本方法，由调用方自己按 remaining 累加。
	//
	// 不加锁：对账/门禁是只读，加了反而与业务写互相阻塞。
	ListAll(ctx context.Context, accountID uint64) ([]FundingLot, error)
	// UpdateRemaining 以**乐观锁**更新批次剩余。
	//
	// 必须实现为 `UPDATE ... SET remaining_cents = ? WHERE id = ? AND remaining_cents = ?`
	// （`expectedRemaining` 是调用方读到的旧值）。返回受影响行数：
	// 0 表示「读到的剩余已被别人改过」，调用方必须整笔重试。
	//
	// **签名必须带 expected**：只传新值的签名无法表达 CAS，
	// 两次并发分配会各自写入自己的计算结果，其中一次消费被静默丢失，
	// 导致批次剩余与消费映射不一致（账务恒等式破裂）。
	UpdateRemaining(ctx context.Context, id uint64, expectedRemaining, newRemaining int64) (int64, error)
}

// ConsumptionRepository 是消费映射的持久化契约。
type ConsumptionRepository interface {
	Insert(ctx context.Context, c *Consumption) (uint64, error)
}

// LotService 是资金批次与 FIFO 分配的服务。
type LotService struct {
	lots         FundingLotRepository
	consumptions ConsumptionRepository
	clock        func() time.Time
}

// NewLotService 构造服务。
func NewLotService(lots FundingLotRepository, cons ConsumptionRepository, clock func() time.Time) (*LotService, error) {
	if lots == nil {
		return nil, errors.New("finance: FundingLotRepository 不能为 nil")
	}
	if cons == nil {
		return nil, errors.New("finance: ConsumptionRepository 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &LotService{lots: lots, consumptions: cons, clock: clock}, nil
}

// CreateLot 为一次入账创建批次。
//
// 约束：
//   - `amount` 必须与来源台账行的 `change_cents` 一致（正数入账）
//   - 校准批次（`calibration*`）允许负数
func (s *LotService) CreateLot(ctx context.Context, l *FundingLot) (uint64, error) {
	if l == nil {
		return 0, errors.New("finance: 批次不能为 nil")
	}
	if l.AccountID == 0 || l.UserID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "批次必须带 account_id 与 user_id")
	}
	if l.EntryID == 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "批次必须带来源台账行 entry_id")
	}
	// entry_id 是幂等键：一个入账行只能产生一个批次。
	// 仓储层必须用唯一约束兜住；此处校验只是为了给出可读错误。
	if l.DataQuality == "" {
		l.DataQuality = DataQualityNormal
	}
	if !l.IsCalibration() && l.AmountCents <= 0 {
		return 0, errs.New(errs.CodeFINAmountInvalid, "非校准批次的金额必须为正")
	}
	if !l.IsCalibration() && (l.RemainingCents < 0 || l.RemainingCents > l.AmountCents) {
		return 0, errs.Newf(errs.CodeFINAmountInvalid,
			"非校准批次的剩余必须在 [0, %d] 内（实际 %d）", l.AmountCents, l.RemainingCents)
	}
	if l.IsCalibration() && l.RemainingCents > l.AmountCents {
		return 0, errs.New(errs.CodeFINAmountInvalid, "校准批次的剩余不得超过金额")
	}
	if l.LotNo == "" {
		l.LotNo = s.newLotNo()
	}
	if l.CreatedAt.IsZero() {
		l.CreatedAt = s.clock()
	}
	id, err := s.lots.Insert(ctx, l)
	if err != nil {
		return 0, fmt.Errorf(
			"finance: 写入批次失败（若为 entry_id 唯一键冲突，说明该入账已建过批次）: %w", err)
	}
	return id, nil
}

// Allocation 是一条 FIFO 分配结果。
type Allocation struct {
	LotID  uint64
	Amount int64
}

// Allocate 为一次出账按 FIFO 分配批次。
//
// **必须在事务内调用**（调用方持有 account 行锁 + 批次行锁），
// 返回分配明细，由调用方写 `Consumption` 映射。
//
// 语义（DOMAIN-MODEL §2.1.2）：
//   - 按**批次主键升序**扣（不按 created_at）
//   - strict=true：批次不足时返回 `FIN_LOT_INSUFFICIENT`（出账必须能说明资金来源）
//   - strict=false：允许「分配不足」并登记差异（旧系统迁移期的历史虚高消费）
//
// **不为历史虚高消费伪造批次**（迁移规则 3）：不足就是不足，差异要显式登记。
func (s *LotService) Allocate(ctx context.Context, accountID uint64, needCents int64, strict bool) ([]Allocation, error) {
	if needCents <= 0 {
		return nil, errs.New(errs.CodeFINAmountInvalid, "分配金额必须为正")
	}
	lots, err := s.lots.ListForFIFO(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("finance: 读取批次失败: %w", err)
	}

	remainingNeed := needCents
	var out []Allocation

	for i := range lots {
		if remainingNeed == 0 {
			break
		}
		lot := &lots[i]
		// 校准批次不参与正向分配（它们的 remaining 可能为负）
		if lot.IsCalibration() {
			continue
		}
		if lot.RemainingCents <= 0 {
			continue
		}
		take := lot.RemainingCents
		if take > remainingNeed {
			take = remainingNeed
		}
		newRemaining := lot.RemainingCents - take
		affected, uerr := s.lots.UpdateRemaining(ctx, lot.ID, lot.RemainingCents, newRemaining)
		if uerr != nil {
			return nil, fmt.Errorf("finance: 更新批次剩余失败: %w", uerr)
		}
		if affected == 0 {
			// CAS 失败：读到的剩余已被别人改动。整笔分配失败，由上层重试——
			// 不能在中间状态继续（否则已扣的批次与消费映射对不上）。
			return nil, errs.New(errs.CodeFINConcurrentModified, "批次剩余被并发修改，请重试")
		}
		out = append(out, Allocation{LotID: lot.ID, Amount: take})
		remainingNeed -= take
	}

	if remainingNeed > 0 && strict {
		return nil, errs.Newf(errs.CodeFINLotInsufficient,
			"批次不足：还需 %d 分无法说明资金来源（strict 模式拒绝）", remainingNeed)
	}
	return out, nil
}

// SumRemaining 返回某账户的批次剩余合计。
//
// **用于账务恒等式校验**：`Σ 批次剩余 == 账户余额`（C-FIN-010，门禁第 3 条）。
//
// **必须走 `ListAll` 而不是 `ListForFIFO`**：后者带 `remaining_cents > 0`，
// 会把负数校准批次排除在外，求和结果不是 Σ 剩余。旧实现用 FIFO 列表求和，
// 带校准批次的账户永远「不相等」——门禁要么系统性误报，要么被关掉（FIN-LOT-2）。
//
// 注意这里**不是**「可分配总额」：0 剩余批次对可分配额没有贡献，但对
// Σ 剩余有（贡献 0），所以用同一份求和口径既正确又不影响分配逻辑。
func (s *LotService) SumRemaining(ctx context.Context, accountID uint64) (int64, error) {
	lots, err := s.lots.ListAll(ctx, accountID)
	if err != nil {
		return 0, err
	}
	// 溢出保护：Σ 剩余是账务恒等式的左侧，回绕会产生「假通过」或「假不匹配」
	var sum int64
	for i := range lots {
		next, serr := safeAdd(sum, lots[i].RemainingCents)
		if serr != nil {
			return 0, fmt.Errorf("finance: 批次剩余合计溢出（累计 %d + 本笔 %d）", sum, lots[i].RemainingCents)
		}
		sum = next
	}
	return sum, nil
}

// newLotNo 生成批次号：`LT` + 毫秒时间戳 + 6 位随机。
func (s *LotService) newLotNo() string {
	now := s.clock().UTC()
	ts := now.Format("20060102150405") + fmt.Sprintf("%03d", now.Nanosecond()/1e6)
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "LT" + ts + fmt.Sprintf("%06d", now.Nanosecond()%1000000)
	}
	return "LT" + ts + strings.ToUpper(hexEncode(b[:]))
}
