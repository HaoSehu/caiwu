// 开放 API 调用记录的写入适配器。
//
// 只做一件事：把 `apauth.CallLogEntry` 落到 `identity_api_call_logs`。
// 业务判断（截断、业务码解析、request_id 取值）全在中间件里完成，
// 这里不重复一遍——两处各截一次迟早会漂移。
package adapter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/apauth"
)

// APICallLogRepo 实现 apauth.CallLogWriter。
type APICallLogRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewAPICallLogRepo 构造。
//
// nil DB 直接拒绝：静默接受等于「所有调用记录都写不进去」，而调用方
// （装配层）本该看到这个缺口。
func NewAPICallLogRepo(db *sql.DB) (*APICallLogRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（APICallLogRepo）")
	}
	return &APICallLogRepo{db: db, q: dbgen.New(db)}, nil
}

var _ apauth.CallLogWriter = (*APICallLogRepo)(nil)

// WriteCallLog 写入一条记录。
func (r *APICallLogRepo) WriteCallLog(ctx context.Context, e apauth.CallLogEntry) error {
	if r == nil || r.q == nil {
		return errors.New("adapter: APICallLogRepo 未初始化")
	}
	if err := r.q.InsertAPICallLog(ctx, dbgen.InsertAPICallLogParams{
		ApiKeyID:     e.APIKeyID,
		UserID:       e.UserID,
		Method:       e.Method,
		Path:         e.Path,
		Status:       int16(e.Status),
		BusinessCode: int32(e.BusinessCode),
		IpAddress:    e.IPAddress,
		DurationMs:   e.DurationMS,
		RequestID:    e.RequestID,
	}); err != nil {
		return fmt.Errorf("adapter: 写入开放 API 调用记录失败: %w", err)
	}
	return nil
}
