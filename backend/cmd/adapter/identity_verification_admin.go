package adapter

// 管理端实名解绑的适配器（`identity.VerificationAdminRepository`）。
//
// # 为什么单独一个文件
//
// `identity_admin_ops.go` 是**只读**投影（列表/详情补充字段），本文件是**写**
// 路径，且它带 CAS 与「清空渠道会话 ID / 认证时间」的副作用。混在一起会让
// 「这个适配器能不能写」需要逐方法确认，而不是看文件名。
//
// # 为什么手写 SQL
//
// 与 identity.go / identity_admin_ops.go 的既有先例一致：`db/queries` 与
// `db/gen` 不在本批次的可改范围内（sqlc 重生成会与动态 DDL 迁移 000002
// 产生既有漂移）。列清单只有三列，风险面远小于「把整张 users 表重新生成」。
//
// 协调者跑 `sqlc generate` 后，可把本文件改成走 `dbgen`，行为不变。
//
// # 解绑的四条不变量
//
//  1. **CAS**：`WHERE verification_status = ?`——先读后无条件 UPDATE 会把一条
//     刚到的「认证通过」回调覆盖掉；
//  2. **清空渠道会话 ID**（`verification_certify_id = NULL`）：残留的渠道 ID
//     会让迟到的回调把状态写回「已认证」；
//  3. **清空认证时间**（`verified_at = NULL`）：残留的通过时间会让报表把
//     已解绑用户继续算进「已认证」；
//  4. **软删行不可解绑**：`deleted_at IS NULL` 与其它 identity 写路径同口径。

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/identity"
)

// identityUnbindVerificationSQL 是解绑的 CAS 写。
//
// 参数顺序（与占位符出现顺序逐字对应）：
// 1. verification_message、2. updated_at、3. id、4. verification_status（CAS 条件）。
// 顺序不可调整——错位会让 CAS 条件落在会员 ID 上，表现为
// 「有时能解绑、有时解绑错人」。
const identityUnbindVerificationSQL = `UPDATE identity_users
SET verification_status    = 0,
    verification_message   = ?,
    verification_certify_id = NULL,
    verified_at            = NULL,
    updated_at             = ?
WHERE id = ? AND verification_status = ? AND deleted_at IS NULL`

// IdentityVerificationAdminRepo 实现 identity.VerificationAdminRepository。
type IdentityVerificationAdminRepo struct {
	identityBase
}

// NewIdentityVerificationAdminRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityVerificationAdminRepo(db *sql.DB) (*IdentityVerificationAdminRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityVerificationAdminRepo{identityBase: base}, nil
}

// 编译期断言：写路径契约必须真的满足。
var _ identity.VerificationAdminRepository = (*IdentityVerificationAdminRepo)(nil)

// UnbindVerification 把实名状态 CAS 推进到「未认证」。
//
// 返回受影响行数：0 表示状态已被并发修改（另一次解绑、或一条渠道回调），
// 由服务层映射成 409。**不得**在这里把它翻译成 nil error——那会让
// 「解绑没生效」看起来像成功。
//
// at 为应用层时钟：与 `IdentityServiceOpsRepo` 的审计写法一致，写入口径统一，
// 便于与审计日志的时间戳对齐（不依赖列上的 ON UPDATE）。
func (r *IdentityVerificationAdminRepo) UnbindVerification(ctx context.Context,
	userID uint64, from identity.VerificationStatus, message string, at time.Time) (int64, error) {
	// 零值守卫必须显式判 r == nil：`r.executor(...)` 会在提升方法里解引用
	// r.identityBase，nil 接收者当场 panic —— 而装配期漏构造应当是一个
	// 可读的装配错误，不是把整个进程带走。
	if r == nil || r.db == nil {
		return 0, errIdentityRepoNil
	}
	if userID == 0 {
		return 0, fmt.Errorf("adapter: 解绑实名的会员 ID 不能为 0")
	}
	if !from.Valid() {
		return 0, fmt.Errorf("adapter: 解绑实名的当前状态非法：%d", int8(from))
	}
	if at.IsZero() {
		return 0, fmt.Errorf("adapter: 解绑实名的完成时间不能为零值")
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return 0, err
	}
	res, err := ex.ExecContext(ctx, identityUnbindVerificationSQL,
		message,
		at.UTC(),
		userID,
		int8(from),
	)
	if err != nil {
		return 0, fmt.Errorf("adapter: 解绑实名失败: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取解绑受影响行数失败: %w", err)
	}
	return affected, nil
}
