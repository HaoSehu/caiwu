package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// IdentityAPIKeyRepo 实现 identity.APIKeyRepository。
//
// # 为什么只读 + 状态切换
//
// 创建密钥需要「生成密钥对 + 加密落库」，依赖 platform/secrets 的 cw1 信封，
// 尚未在 Go 侧实现。本适配器只做读取与禁用/启用，**不碰密文列**：
// `ListByUser` 的 SELECT 里就没有 `secret_ciphertext`，从查询层面杜绝泄露。
type IdentityAPIKeyRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewIdentityAPIKeyRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewIdentityAPIKeyRepo(db *sql.DB) (*IdentityAPIKeyRepo, error) {
	if db == nil {
		return nil, fmt.Errorf("adapter: *sql.DB 不能为 nil")
	}
	return &IdentityAPIKeyRepo{db: db, q: dbgen.New(db)}, nil
}

var _ identity.APIKeyRepository = (*IdentityAPIKeyRepo)(nil)

// ListByUser 分页列出某用户的密钥（不含密文），并返回同条件的总数。
func (r *IdentityAPIKeyRepo) ListByUser(ctx context.Context, userID uint64, limit, offset int32) ([]identity.APIKey, int64, error) {
	rows, err := r.q.ListAPIKeysByUser(ctx, dbgen.ListAPIKeysByUserParams{
		UserID: userID,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询 API 密钥失败: %w", err)
	}
	total, err := r.q.CountAPIKeysByUser(ctx, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计 API 密钥失败: %w", err)
	}

	out := make([]identity.APIKey, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		out = append(out, identity.APIKey{
			ID:                 row.ID,
			UserID:             row.UserID,
			Name:               row.Name,
			ApiID:              row.ApiID,
			SecretHint:         row.SecretHint,
			Scopes:             json.RawMessage(row.Scopes),
			AllowedIPs:         nullStringToPtr(row.AllowedIps),
			RateLimitPerMinute: row.RateLimitPerMinute,
			ExpiresAt:          nullTimePtr(row.ExpiresAt),
			LastUsedAt:         nullTimePtr(row.LastUsedAt),
			DisabledAt:         nullTimePtr(row.DisabledAt),
			CreatedAt:          nullTimePtr(row.CreatedAt),
		})
	}
	return out, total, nil
}

// SetDisabled 切换禁用状态。
//
// **必须带 user_id 条件**：只按 id 更新会让一次 ID 猜测就禁用他人密钥。
// 返回 0 行表示「该用户下没有这把密钥」，由 handler 映射为 404。
func (r *IdentityAPIKeyRepo) SetDisabled(ctx context.Context, userID, keyID uint64, disabled bool) (int64, error) {
	var disabledAt sql.NullTime
	if disabled {
		disabledAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	}
	res, err := r.db.ExecContext(ctx,
		`UPDATE identity_api_keys SET disabled_at = ? WHERE id = ? AND user_id = ?`,
		disabledAt, keyID, userID)
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新 API 密钥状态失败: %w", err)
	}
	return res.RowsAffected()
}

// nullStringToPtr 把可空字符串转成指针；NULL 保持 nil。
//
// 与 content.go 的 nullStringPtr 同义，但那个吃 *string，这里吃 sql.NullString。
func nullStringToPtr(v sql.NullString) string {
	if !v.Valid {
		return ""
	}
	return v.String
}
