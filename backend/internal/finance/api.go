package finance

// 本文件是 **finance 域的唯一导出面**（《重构任务文档》第一节域隔离硬规则第 6 条）。
//
// 规则：
//   - 其它域只能 import `internal/finance`（本包根），不得 import 其子目录
//   - 对外符号一律在此显式列出，便于审计「这个域暴露了什么」
//   - 子包若将来拆分，必须在此重新导出
//
// 当前导出：
//   - 类型：Account / Currency / AccountRepository / AccountReader
//   - 构造：NewAccountService
//   - 用例：AccountService.Get / ApplyDelta / ApplyDeltaWithLock / OpenAccount
//   - 出账批次编排：NewDebitLotRecorder / DebitLotRecorder.RecordDebit / RecordCredit
//   - 错误：ErrAccountNotFound

import "context"

// ErrAccountNotFound 表示账户不存在。
//
// 用哨兵错误而非业务码：调用方（如 billing 的支付流程）需要区分
// 「账户还没创建（应自动创建）」与「查询失败（应重试）」。
var ErrAccountNotFound = errorAccountNotFound{}

type errorAccountNotFound struct{}

func (errorAccountNotFound) Error() string { return "finance: 账户不存在" }

// AccountReader 是**只读**账户能力，供其它域通过依赖倒置使用。
//
// 消费方（如 `billing` 校验余额）在自己的包里定义等价接口，
// 由 `cmd/` 把 `*AccountService` 注入；本域不得反向 import 消费方。
type AccountReader interface {
	Get(ctx context.Context, userID uint64, currency Currency) (*Account, error)
}

// 编译期断言：AccountService 满足 AccountReader。
var _ AccountReader = (*AccountService)(nil)
