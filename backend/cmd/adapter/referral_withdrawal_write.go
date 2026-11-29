package adapter

// 推荐提现申请的写路径适配器（`referral.WithdrawalWriteRepository`）。
//
// # 与 finance 的 `ReferralWithdrawalActionRepo` 的分工
//
//	本文件（会员侧，建单）          ReferralWithdrawalActionRepo（管理端，审批/打款）
//	CreateWithdrawal                GetForUpdate / CountByPaymentNo / MarkPaid
//	ReceiverSnapshot
//
// 两者操作同一张表但语义相反：这里只**新增**，那里只**推进状态**。
// 合并成一个类型会让「写路径」的职责边界消失——审批逻辑一旦能建单，
// 就很难保证它不会顺手补一张。
//
// # 事务
//
// `InTx` 由 `referral.Service.CreateWithdrawal` 调用，内部同时执行
// 「搬余额（finance 侧，行锁）」与「建单（本文件）」。搬余额的实现
// 也必须走同一个 ctx 上的事务作用域，否则两件事各自提交——
// 那就是「钱动了但单没建」或反之。
//
// # 收款账号快照
//
// `account_name` / `account_no` 是**申请时刻的快照**：会员之后改绑支付宝
// 不应改变历史提现单的收款信息（否则打款打给谁就说不清了）。
// 这是有意冗余，不是规范化缺陷。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/referral"
)

// ReferralWithdrawalWriteRepo 实现 `referral.WithdrawalWriteRepository`。
type ReferralWithdrawalWriteRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewReferralWithdrawalWriteRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewReferralWithdrawalWriteRepo(db *sql.DB) (*ReferralWithdrawalWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ReferralWithdrawalWriteRepo{db: db, q: dbgen.New(db)}, nil
}

var _ referral.WithdrawalWriteRepository = (*ReferralWithdrawalWriteRepo)(nil)

// queries 返回当前应使用的 Queries（事务作用域优先）。
func (r *ReferralWithdrawalWriteRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if r == nil || r.q == nil {
		return nil, errors.New("adapter: 提现写入仓储未初始化")
	}
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errIdentityScopeTxNil
		}
		if s.q == nil {
			return nil, errIdentityScopeQueriesNil
		}
		return s.q, nil
	}
	return r.q, nil
}

// CreateWithdrawal 建单并回填 ID。
//
// 撞 `uk_pending_user`（同一会员已有待审单）翻译成
// `referral.ErrWithdrawalPendingExists`；撞 `uk_trace`（同一幂等键重放）
// 也按「已存在待审单」处理——两种情况对调用方都是 409。
func (r *ReferralWithdrawalWriteRepo) CreateWithdrawal(ctx context.Context, in referral.WithdrawalCreate) (*referral.Withdrawal, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	id, insErr := q.InsertReferralWithdrawal(ctx, dbgen.InsertReferralWithdrawalParams{
		UserID:      in.UserID,
		AmountCents: in.AmountCents,
		Method:      in.Method,
		AccountName: in.AccountName,
		AccountNo:   in.AccountNo,
		TraceID:     in.TraceID,
		Remark:      sql.NullString{String: in.Remark, Valid: in.Remark != ""},
	})
	if insErr != nil {
		if isDuplicateKey(insErr) {
			return nil, referral.ErrWithdrawalPendingExists
		}
		return nil, fmt.Errorf("adapter: 创建提现单失败: %w", insErr)
	}
	// 建单只回填 ID + 入参已知字段：其余（创建时间、状态）由 DB 生成，
	// 展示时以列表查询为准。响应里 needed 的是「刚建了哪张单」。
	return &referral.Withdrawal{
		ID:          uint64(id),
		AmountCents: in.AmountCents,
		Method:      in.Method,
		Status:      "pending",
	}, nil
}

// ReceiverSnapshot 读会员绑定的支付宝收款信息。
//
// 姓名优先取支付宝实名；为空时回填实名认证姓名（`real_name`），
// 仍为空则返回空串由上层 422。未绑定 / 字段为空返回空串（不是错误）。
// 只读 `identity_users` 的列（跨域只读投影）。
func (r *ReferralWithdrawalWriteRepo) ReceiverSnapshot(ctx context.Context, userID uint64) (string, string, error) {
	exec, err := r.executor(ctx)
	if err != nil {
		return "", "", err
	}
	var name, no sql.NullString
	row := exec.QueryRowContext(ctx,
		`SELECT COALESCE(NULLIF(alipay_real_name, ''), real_name), alipay_account
		 FROM identity_users WHERE id = ? AND deleted_at IS NULL`,
		userID)
	if scanErr := row.Scan(&name, &no); scanErr != nil {
		if errors.Is(scanErr, sql.ErrNoRows) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("adapter: 读取支付宝绑定信息失败: %w", scanErr)
	}
	return name.String, no.String, nil
}

// InTx 在一个事务内执行 fn。
func (r *ReferralWithdrawalWriteRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	if scopeFrom(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启提现事务失败: %w", err)
	}
	// 事务内的 Queries 必须基于 tx：否则建单会落到连接池，脱离事务。
	if fnErr := fn(withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})); fnErr != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚提现事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cErr := tx.Commit(); cErr != nil {
		return fmt.Errorf("adapter: 提交提现事务失败: %w", cErr)
	}
	return nil
}

func (r *ReferralWithdrawalWriteRepo) executor(ctx context.Context) (identityExecer, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("adapter: 提现写入仓储未初始化")
	}
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errIdentityScopeTxNil
		}
		return s.tx, nil
	}
	return r.db, nil
}

// 编译期断言：显式使用 mysql 包，避免误删 import（isDuplicateKey 在别处定义）。
var _ = (*mysql.MySQLError)(nil)
