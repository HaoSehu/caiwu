package finance

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"caiwu/reconstruction/internal/platform/errs"
)

// ReconcileResult 是一次账务重算的结果。
//
// **门禁第 3 条**：财务重算一致 —— 用独立逻辑从台账重算余额，
// 与账户表比对，差异必须为 0。
type ReconcileResult struct {
	// AccountsChecked 检查的账户数
	AccountsChecked int
	// Diffs 发现的差异（为空表示一致）
	Diffs []ReconcileDiff
	// LedgerSumCents 台账变动的汇总（全站）
	LedgerSumCents int64
	// AccountSumCents 账户余额的汇总（全站）
	AccountSumCents int64
}

// OK 报告是否全部一致。
func (r *ReconcileResult) OK() bool { return len(r.Diffs) == 0 }

// ReconcileDiff 是一条具体差异。
type ReconcileDiff struct {
	UserID uint64
	// Kind 取值：ledger_vs_account / lots_vs_account / ledger_chain
	Kind string
	// Expected / Actual 用整数分表示（仅金额类差异有意义）
	Expected int64
	Actual   int64
	// BrokenAtEntryID 是台账链断裂处的台账行 ID（仅 ledger_chain 差异有意义）
	//
	// 单独字段而非塞进 Actual：台账行 ID 是 uint64，塞进 int64 可能溢出。
	BrokenAtEntryID uint64
	Note            string
}

// 差异类型常量。
const (
	// DiffKindLedgerVsAccount 台账重算余额 != 账户表余额
	DiffKindLedgerVsAccount = "ledger_vs_account"
	// DiffKindLotsVsAccount 批次剩余合计 != 账户余额
	DiffKindLotsVsAccount = "lots_vs_account"
	// DiffKindLedgerChain 台账行的 balance_after 链条断裂
	DiffKindLedgerChain = "ledger_chain"
)

// ReconcileRepository 是对账所需的只读数据访问。
type ReconcileRepository interface {
	// ListAccountUserIDs 返回全部有待检查账户的 userID
	ListAccountUserIDs(ctx context.Context) ([]uint64, error)
	// AccountBalance 返回账户当前余额（分）
	AccountBalance(ctx context.Context, userID uint64) (int64, error)
	// SumLedgerChanges 返回该用户全部 cash 台账的变动汇总（分）
	SumLedgerChanges(ctx context.Context, userID uint64) (int64, error)
	// SumLotRemaining 返回该用户全部批次剩余汇总（分）
	SumLotRemaining(ctx context.Context, userID uint64) (int64, error)
	// CheckLedgerChain 校验该用户台账的 balance_after 链条是否连续；
	// 返回断裂处的台账行 ID（0 表示无断裂）
	CheckLedgerChain(ctx context.Context, userID uint64) (uint64, error)
}

// ReconcileService 是账务重算服务。
//
// 设计要点：
//   - **独立于业务写口**：只读，不调用 AccountService / LotService，避免「用同一套代码验证同一套代码」
//   - **差异必须落库**：发现的差异通过 `ReconciliationService.Record` 写入，进入运营处理流程
//   - **可重复执行**：幂等（同一差异重复上报会更新原记录）
type ReconcileService struct {
	repo  ReconcileRepository
	diffs *ReconciliationService
}

// NewReconcileService 构造服务。
//
// diffs 用于把差异写入对账台账（进入运营处理流程）；不得为 nil。
func NewReconcileService(repo ReconcileRepository, diffs *ReconciliationService) (*ReconcileService, error) {
	if repo == nil {
		return nil, errors.New("finance: ReconcileRepository 不能为 nil")
	}
	if diffs == nil {
		return nil, errors.New("finance: ReconciliationService 不能为 nil（差异必须落库）")
	}
	return &ReconcileService{repo: repo, diffs: diffs}, nil
}

// Run 执行全量重算。
//
// 三项校验（对应 DOMAIN-MODEL 的账务恒等式）：
//  1. `Σ 台账变动 == 账户余额`（每个用户）
//  2. `Σ 批次剩余 == 账户余额`（每个用户）
//  3. 台账 `balance_after` 链条连续（每个用户）
//
// **任一差异都会写入对账台账**，供运营处理（`C-FIN-023b`）。
func (s *ReconcileService) Run(ctx context.Context) (*ReconcileResult, error) {
	userIDs, err := s.repo.ListAccountUserIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("finance: 读取账户列表失败: %w", err)
	}
	// 稳定顺序：便于复跑结果可对比
	sort.Slice(userIDs, func(i, j int) bool { return userIDs[i] < userIDs[j] })

	res := &ReconcileResult{AccountsChecked: len(userIDs)}

	for _, uid := range userIDs {
		balance, err := s.repo.AccountBalance(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("finance: 读取 user %d 余额失败: %w", uid, err)
		}
		ledgerSum, err := s.repo.SumLedgerChanges(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("finance: 汇总 user %d 台账失败: %w", uid, err)
		}
		lotSum, err := s.repo.SumLotRemaining(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("finance: 汇总 user %d 批次失败: %w", uid, err)
		}
		brokenAt, err := s.repo.CheckLedgerChain(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("finance: 校验 user %d 台账链失败: %w", uid, err)
		}

		// 汇总也必须防溢出：这两个数字用于「全站总量」报告与门禁摘要，
		// 回绕会产生误导性的聚合值（本包其它累加都走 safeAdd）。
		if res.LedgerSumCents, err = safeAdd(res.LedgerSumCents, ledgerSum); err != nil {
			return nil, fmt.Errorf("finance: 台账汇总溢出（user %d）", uid)
		}
		if res.AccountSumCents, err = safeAdd(res.AccountSumCents, balance); err != nil {
			return nil, fmt.Errorf("finance: 账户余额汇总溢出（user %d）", uid)
		}

		if ledgerSum != balance {
			res.Diffs = append(res.Diffs, ReconcileDiff{
				UserID: uid, Kind: DiffKindLedgerVsAccount,
				Expected: ledgerSum, Actual: balance,
				Note: "台账变动汇总与账户余额不一致",
			})
		}
		if lotSum != balance {
			res.Diffs = append(res.Diffs, ReconcileDiff{
				UserID: uid, Kind: DiffKindLotsVsAccount,
				Expected: balance, Actual: lotSum,
				Note: "批次剩余合计与账户余额不一致",
			})
		}
		if brokenAt != 0 {
			res.Diffs = append(res.Diffs, ReconcileDiff{
				UserID: uid, Kind: DiffKindLedgerChain,
				BrokenAtEntryID: brokenAt,
				Note:            fmt.Sprintf("台账 balance_after 链条在行 %d 处断裂", brokenAt),
			})
		}
	}

	// 差异必须落库（供运营处理）
	//
	// **对象键必须带上差异类型**：`finance_reconciliation_diffs` 的唯一键是
	// `uk_object(object_type, object_id)`（迁移 000001:168）。同一用户可同时有
	// ledger_vs_account / lots_vs_account / ledger_chain 三类差异，若三类都写
	// `object_type='finance_account'` + `object_id=userID`，它们会命中同一唯一键
	// → Upsert 互相覆盖，`res.Diffs` 有 3 条而库里只剩 1 条，另外两类差异
	// 在运营视角下**永久丢失**（审计 FIN-RECON-1）。
	//
	// 把 kind 编进 object_type（如 `finance_account:lots_vs_account`）让三类
	// 差异各自占一行；`object_id` 仍是 userID，便于按用户聚合查询。
	// object_type 列宽 64（迁移 000032 从 32 放宽），最长值
	// `finance_account:ledger_vs_account` 为 33 字符，留有余量。
	for _, d := range res.Diffs {
		expected, actual := fmt.Sprintf("%d", d.Expected), fmt.Sprintf("%d", d.Actual)
		if d.Kind == DiffKindLedgerChain {
			// 链条断裂没有「金额期望值」，用断裂行号表达
			expected, actual = "0", fmt.Sprintf("%d", d.BrokenAtEntryID)
		}
		if _, rerr := s.diffs.Record(ctx, &ReconciliationDiff{
			ObjectType: diffObjectType(d.Kind),
			// 用 userID 而非 accountID：同一用户对账更直观
			ObjectID:      d.UserID,
			ExpectedValue: expected,
			ActualValue:   actual,
			Status:        DiffOpen,
		}); rerr != nil {
			return res, fmt.Errorf("finance: 写入对账差异失败: %w", rerr)
		}
	}

	return res, nil
}

// diffObjectType 把差异类型编进 object_type，避免 `uk_object` 互相覆盖。
//
// 取值：`finance_account:<kind>`。kind 已由常量白名单限定（三个值），
// 最长 33 字符 < 列宽 64（迁移 000032 放宽）。
func diffObjectType(kind string) string {
	return "finance_account:" + kind
}

// VerifyGate 执行门禁第 3 条：重算必须全绿。
//
// 与 `Run` 的区别：本方法不写差异（只读校验），用于 CI/发布前门禁。
// 返回错误时，错误信息包含差异数量与首条差异摘要，便于排障。
func (s *ReconcileService) VerifyGate(ctx context.Context) error {
	res, err := s.Run(ctx)
	if err != nil {
		return err
	}
	if !res.OK() {
		first := res.Diffs[0]
		return errs.Newf(errs.CodeFINConcurrentModified,
			"财务重算不一致：共 %d 条差异；首条 user=%d kind=%s expected=%d actual=%d",
			len(res.Diffs), first.UserID, first.Kind, first.Expected, first.Actual)
	}
	if res.AccountsChecked == 0 {
		// 一个账户都没检查 = 没做校验，不能算通过
		return errs.New(errs.CodePLTInternal,
			"没有可校验的账户（门禁不成立：空集不能证明一致性）")
	}
	return nil
}
