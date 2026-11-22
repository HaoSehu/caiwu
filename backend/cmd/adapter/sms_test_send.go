package adapter

// 控制台测试发送的持久化适配器（`sms.TestSendStore`）。
//
// # 事务边界
//
// `InsertTestBatch` 一次写两张表（批次 + N 个收件人）。**必须在同一事务**：
// 只写批次会出现「有发送记录但没有收件人」的空批次，列表里点进去看不到号码；
// 只写收件人则是孤儿行（`batch_id` 指向不存在的批次）。
//
// # 幂等
//
// `(user_id, idempotency_key)` 上有唯一键 `uk_user_idem`。本实现先查后插：
//
//	同键同摘要  → 直接返回已有批次 ID（重放，视为成功）
//	同键不同摘要 → `sms.ErrIdempotencyConflict`（调用方 409）
//	无记录      → 插入
//
// 先查后插在并发下会双插，此时唯一键以 1062 兜住——那说明两个**不同内容**的
// 请求同时到达且用了同一个键，翻译成 409 是正确语义。
//
// # 号码的三种形态
//
// 明文只在 `SendTest` 调上游时使用，**不落库**；落库的是
// `recipient`（密文）/ `recipient_masked`（脱敏）/ `recipient_hash`（HMAC）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/sms"
)

// SmsTestSendRepo 实现 `sms.TestSendStore`。
type SmsTestSendRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSmsTestSendRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewSmsTestSendRepo(db *sql.DB) (*SmsTestSendRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SmsTestSendRepo）")
	}
	return &SmsTestSendRepo{db: db, q: dbgen.New(db)}, nil
}

var _ sms.TestSendStore = (*SmsTestSendRepo)(nil)

// LoadSignature 读一条可用于发送的签名。
func (r *SmsTestSendRepo) LoadSignature(ctx context.Context, userID, signatureID uint64) (*sms.Signature, error) {
	row, err := r.q.LoadSignatureForSend(ctx, dbgen.LoadSignatureForSendParams{
		ID:     signatureID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 「不存在」与「不属于你」同形：区分会暴露他人签名 ID 的存在性。
			return nil, sms.ErrSignatureNotFound
		}
		return nil, fmt.Errorf("adapter: 读取签名失败: %w", err)
	}
	// 只认 approved：未审核/已下线的签名发出去会被上游拒，在这里挡住更明确。
	if row.Status != "approved" {
		return nil, fmt.Errorf("%w：当前状态 %q", sms.ErrSignatureNotApproved, row.Status)
	}
	return &sms.Signature{
		ID:             row.ID,
		UserID:         row.UserID,
		Name:           row.Name,
		NormalizedName: row.NormalizedName,
	}, nil
}

// LoadTemplate 读一条可用于发送的模板。
func (r *SmsTestSendRepo) LoadTemplate(ctx context.Context, userID, templateID uint64) (*sms.TemplateView, error) {
	// 归属过滤与签名同口径：只认本租户或平台模板（user_id=0）。
	// 模板 id 与签名 id 是两个独立 ID，签名处的归属校验管不到模板——
	// 不按 userID 过滤会让租户 A 读到并使用租户 B 的模板正文（跨租户越权）。
	row, err := r.q.LoadTemplateForSend(ctx, dbgen.LoadTemplateForSendParams{
		ID:     templateID,
		UserID: userID,
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sms.ErrTemplateNotFound
		}
		return nil, fmt.Errorf("adapter: 读取模板失败: %w", err)
	}
	if row.Status != "approved" {
		return nil, fmt.Errorf("%w：当前状态 %q", sms.ErrTemplateNotApproved, row.Status)
	}
	return &sms.TemplateView{
		ID:      formatIDUint(row.ID),
		Name:    row.Name,
		Content: row.Content,
		Status:  row.Status,
	}, nil
}

// InsertTestBatch 落库批次与收件人（同一事务），返回批次 ID。
func (r *SmsTestSendRepo) InsertTestBatch(ctx context.Context, in sms.TestBatchInsert) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	// 幂等预检：同键同摘要直接返回已有批次。
	if in.IdempotencyKey != "" {
		existing, err := r.q.FindTestBatchByIdempotency(ctx,
			dbgen.FindTestBatchByIdempotencyParams{
				UserID:         in.UserID,
				IdempotencyKey: in.IdempotencyKey,
			})
		if err == nil {
			if existing.RequestHash != in.RequestHash {
				return 0, sms.ErrIdempotencyConflict
			}
			return existing.ID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("adapter: 查询幂等批次失败: %w", err)
		}
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("adapter: 开启测试发送事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	qtx := r.q.WithTx(tx)

	batchID, err := qtx.InsertTestMessageBatch(ctx, dbgen.InsertTestMessageBatchParams{
		MessageID:             in.MessageID,
		UserID:                in.UserID,
		IdempotencyKey:        in.IdempotencyKey,
		RequestHash:           in.RequestHash,
		SignatureID:           sql.NullInt64{Int64: int64(in.SignatureID), Valid: in.SignatureID > 0},
		SignatureNameSnapshot: in.SignatureName,
		TemplateID:            sql.NullInt64{Int64: int64(in.TemplateID), Valid: in.TemplateID > 0},
		TemplateCode:          in.TemplateCode,
		ContentRendered:       in.Content,
		TotalCount:            uint32(len(in.Recipients)),
		TraceID:               in.MessageID,
	})
	if err != nil {
		if isDuplicateKey(err) {
			// 并发双插：唯一键兜住。回查一次判断是否为同一请求。
			if existing, qerr := r.q.FindTestBatchByIdempotency(ctx,
				dbgen.FindTestBatchByIdempotencyParams{
					UserID:         in.UserID,
					IdempotencyKey: in.IdempotencyKey,
				}); qerr == nil {
				if existing.RequestHash == in.RequestHash {
					return existing.ID, nil
				}
				return 0, sms.ErrIdempotencyConflict
			}
			return 0, sms.ErrIdempotencyConflict
		}
		return 0, fmt.Errorf("adapter: 创建测试批次失败: %w", err)
	}

	for _, rec := range in.Recipients {
		if ierr := qtx.InsertTestMessageRecipient(ctx, dbgen.InsertTestMessageRecipientParams{
			BatchID:         uint64(batchID),
			MessageID:       in.MessageID,
			Seq:             uint32(rec.Seq),
			Recipient:       rec.Encrypted,
			RecipientMasked: rec.Masked,
			RecipientHash:   rec.Hash,
		}); ierr != nil {
			return 0, fmt.Errorf("adapter: 写入收件人失败: %w", ierr)
		}
	}

	if cerr := tx.Commit(); cerr != nil {
		return 0, fmt.Errorf("adapter: 提交测试发送事务失败: %w", cerr)
	}
	return uint64(batchID), nil
}

// MarkBatchResult 回填发送结果。
func (r *SmsTestSendRepo) MarkBatchResult(ctx context.Context, batchID uint64, res *sms.TestSendResult, status string) error {
	if err := r.ready(); err != nil {
		return err
	}
	if res == nil {
		res = &sms.TestSendResult{}
	}
	if err := r.q.MarkTestMessageResult(ctx, dbgen.MarkTestMessageResultParams{
		Status:            status,
		ProviderMessageID: res.ProviderBatchID,
		SuccessCount:      uint32(res.Accepted),
		FailedCount:       uint32(res.Rejected),
		FinishedAt:        sql.NullTime{Time: time.Now().UTC(), Valid: true},
		ID:                batchID,
	}); err != nil {
		return fmt.Errorf("adapter: 回填测试发送结果失败: %w", err)
	}
	return nil
}

// ready 校验适配器已装配。
func (r *SmsTestSendRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errors.New("adapter: 短信测试发送仓储未初始化")
	}
	return nil
}
