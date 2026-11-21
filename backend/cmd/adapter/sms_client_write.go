package adapter

// sms 域**租户签名/模板 CRUD 的守卫**适配器（第四批）。
//
// # 对应关系
//
//	SmsClientWriteRepo → sms.ClientWriteGuards
//
// 两条守卫方法各自的硬约束都写在 `internal/sms/client_write.go` 与
// `db/queries/sms/client_write.sql` 的文件头；本文件只负责把 SQL 落成 Go。
//
// # 为什么与 `sms_write.go` 分开
//
// `sms_write.go` 是前批交付的 6 个写仓储（签名/模板/通道/路由/包/账户/定价）。
// 本批只补两条**守卫读**，且它们回答的是「能不能写」而不是「怎么写」。
// 分成独立类型后，回滚任何一批都不必动另一批。
//
// # SQL 来源
//
// 逐字对应 `db/queries/sms/client_write.sql`（供协调者统一 `sqlc generate`）。
// 硬约束不允许改 `db/gen/**`、也不允许执行生成，因此这里是**逐字等价的手写
// 参数化 SQL**（先例见 `cmd/adapter/sms_write.go` 与 `sms_message.go`）。
// 生成后可原样替换为生成函数，列集与参数顺序不变。
//
// # 错误翻译
//
//	sql.ErrNoRows → sms.ErrSignatureBindNotFound（→ handler 422，指名字段）
//	其余          → 原样包装（handler 归一为 5xx）
//
// **不要**把无行映射成 `sms.ErrWriteNotFound`：那条哨兵会让 handler 返回
// 404，而模板写端点需要 422 + 字段级错误（契约只声明 422）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/sms"
)

// errSmsClientWriteRepoNotReady 是零值适配器被调用时的错误。
var errSmsClientWriteRepoNotReady = errors.New(
	"adapter: sms 租户 CRUD 守卫仓储未初始化（请用 NewSmsClientWriteRepo 构造）")

// SmsClientWriteRepo 实现 sms.ClientWriteGuards。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewSmsClientWriteRepo 构造。
type SmsClientWriteRepo struct {
	db *sql.DB
}

// NewSmsClientWriteRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewSmsClientWriteRepo(db *sql.DB) (*SmsClientWriteRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsClientWriteRepo）")
	}
	return &SmsClientWriteRepo{db: db}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ sms.ClientWriteGuards = (*SmsClientWriteRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SmsClientWriteRepo) ready() error {
	if r == nil || r.db == nil {
		return errSmsClientWriteRepoNotReady
	}
	return nil
}

// GetBindableSignature 读取可用于模板绑定的签名（`GetSmsSignatureForTemplateBind`）。
//
// 归属与平台豁免**写进 WHERE**：允许「本租户自建」与「平台预留（user_id=0）」，
// 其余一律无行。服务层拿到的行因此天生已通过归属收敛，不存在「判归属的
// if 被后来的改动绕过」这种可能。
//
// `is_platform` 与 `user_id` 成对判定而不是只看 user_id：脏数据里可能出现
// 「user_id 非 0 却标了 is_platform」的行，那种行两边都不该命中。
func (r *SmsClientWriteRepo) GetBindableSignature(
	ctx context.Context, userID, signatureID uint64,
) (*sms.SignatureBindRecord, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: GetBindableSignature 的 userID 不能为 0")
	}
	if signatureID == 0 {
		return nil, errors.New("adapter: GetBindableSignature 的 signatureID 不能为 0")
	}
	const query = `SELECT id, user_id, is_platform, status
FROM sms_signatures
WHERE id = ?
  AND ((is_platform = 1 AND user_id = 0) OR (is_platform = 0 AND user_id = ?))`
	var rec sms.SignatureBindRecord
	var status string
	err := r.db.QueryRowContext(ctx, query, signatureID, userID).
		Scan(&rec.ID, &rec.UserID, &rec.IsPlatform, &status)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 无行 = 不存在 **或** 属于他人，对外同形（422），不区分。
			return nil, sms.ErrSignatureBindNotFound
		}
		return nil, fmt.Errorf("adapter: 读取可绑定签名失败: %w", err)
	}
	rec.Status = sms.SignatureStatus(status)
	return &rec, nil
}

// CountTemplatesBySignature 统计引用该签名的模板数（`CountSmsTemplatesBySignature`）。
//
// **不加租户过滤**：引用计数错报小值会让删除放过一个仍被引用的签名。
// 跨租户引用的存在性由服务层在错误详情里以「N 个模板」表达，不点名归属。
func (r *SmsClientWriteRepo) CountTemplatesBySignature(
	ctx context.Context, signatureID uint64,
) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if signatureID == 0 {
		return 0, errors.New("adapter: CountTemplatesBySignature 的 signatureID 不能为 0")
	}
	const query = `SELECT COUNT(*)
FROM sms_templates
WHERE signature_id = ?`
	var count int64
	if err := r.db.QueryRowContext(ctx, query, signatureID).Scan(&count); err != nil {
		return 0, fmt.Errorf("adapter: 统计模板引用失败: %w", err)
	}
	return count, nil
}
