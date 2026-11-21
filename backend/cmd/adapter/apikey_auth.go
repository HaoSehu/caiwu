package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/apauth"
)

// OpenAPIKeyRepo 实现 apauth.KeyLookup 与 apauth.UsageRecorder。
//
// # 与 IdentityAPIKeyRepo 的分工
//
// `IdentityAPIKeyRepo` 是**控制台视图**：列出用户自己的密钥，SELECT 里
// **刻意不含** `secret_ciphertext`。本适配器是**鉴权视图**：必须取密文才能
// 验签，但只投影判定所需的最小字段集。
//
// # 密文的生命周期
//
// 密文只在 `LookupByAPIID` 的返回值里出现一次，随即被 apauth 的解密器消费。
// 本适配器**不缓存**——缓存密文会让「禁用/轮换密钥」的生效延迟变成不确定。
type OpenAPIKeyRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewOpenAPIKeyRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewOpenAPIKeyRepo(db *sql.DB) (*OpenAPIKeyRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &OpenAPIKeyRepo{db: db, q: dbgen.New(db)}, nil
}

var (
	_ apauth.KeyLookup     = (*OpenAPIKeyRepo)(nil)
	_ apauth.UsageRecorder = (*OpenAPIKeyRepo)(nil)
)

// LookupByAPIID 按 api_id 查密钥；不存在返回 (nil, nil)。
//
// **不存在不返回 error**：那是正常的鉴权失败（401），不是系统故障。
// 用 error 区分两者会让调用方把 401 写成 500。
func (r *OpenAPIKeyRepo) LookupByAPIID(ctx context.Context, apiID string) (*apauth.APIKey, error) {
	row, err := r.q.LookupAPIKeyByApiID(ctx, apiID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 查询开放 API 密钥失败: %w", err)
	}

	scopes, err := decodeScopes(row.Scopes)
	if err != nil {
		// scope 列损坏：密钥不可用。返回错误而不是空 scope，
		// 空 scope 会让所有带 scope 要求的端点返回 403——看起来像权限问题。
		return nil, fmt.Errorf("adapter: 密钥 %d 的 scopes 列损坏: %w", row.ID, err)
	}

	return &apauth.APIKey{
		ID:                 row.ID,
		UserID:             row.UserID,
		SecretCiphertext:   row.SecretCiphertext,
		Scopes:             scopes,
		AllowedIPs:         splitIPList(row.AllowedIps),
		RateLimitPerMinute: int(row.RateLimitPerMinute),
		ExpiresAt:          nullTimePtr(row.ExpiresAt),
		DisabledAt:         nullTimePtr(row.DisabledAt),
		UserActive:         row.UserActive == 1,
	}, nil
}

// TouchUsage 更新最近使用时间与 IP。
//
// **失败不应阻塞请求**：这是审计信息，不是鉴权条件。
// 调用方（中间件）只记日志。
func (r *OpenAPIKeyRepo) TouchUsage(ctx context.Context, keyID uint64, ip string) error {
	if err := r.q.TouchAPIKeyUsage(ctx, dbgen.TouchAPIKeyUsageParams{
		LastUsedIp: sql.NullString{String: ip, Valid: ip != ""},
		ID:         keyID,
	}); err != nil {
		return fmt.Errorf("adapter: 更新密钥用量失败: %w", err)
	}
	return nil
}

// decodeScopes 把 JSON 数组解析成字符串切片。
//
// 兼容两种历史格式：`["a","b"]` 与 `"a,b"`（旧实现可能存过字符串）。
// 空值返回空切片而不是 nil——nil 与空切片在 `HasScopes` 里语义相同，
// 但空切片让日志更可读。
func decodeScopes(raw json.RawMessage) ([]string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return []string{}, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var out []string
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	// 字符串形态：`"a,b,c"`
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return splitScopes(s), nil
}

// splitScopes 按逗号切分并去掉空白项。
func splitScopes(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// splitIPList 把 `allowed_ips` 拆成切片。
//
// 列注释写的是「换行或逗号分隔」，两种都接受——
// 旧实现允许管理员用换行粘贴一整列 IP，只认逗号会让这些密钥突然全部拒绝。
func splitIPList(v sql.NullString) []string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	fields := strings.FieldsFunc(v.String, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ';' || r == ' '
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if t := strings.TrimSpace(f); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
