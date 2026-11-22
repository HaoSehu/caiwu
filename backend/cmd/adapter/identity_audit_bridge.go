// identity.AuditRecorder ← platform/audit.Recorder 的桥接。
//
// # 为什么需要一层
//
// `internal/identity` 不 import `internal/platform/audit`（域层只声明最小契约
// `AuditRecorder`，不绑具体平台类型）；`platform/audit` 也不该知道 identity 的
// 类型。两边各说各的形状，桥接放在 `cmd/adapter`——与其它跨域桥接同一位置。
package adapter

import (
	"context"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/audit"
)

// AuditRecorderBridge 把 audit.Recorder 适配成 identity.AuditRecorder。
type AuditRecorderBridge struct {
	rec *audit.Recorder
}

// NewAuditRecorderBridge 构造。rec 为 nil 时返回 nil 桥（调用方据此跳过注入，
// 让 identity 侧走它的 WARN 分支），而不是造一个「调用即 panic」的桥。
func NewAuditRecorderBridge(rec *audit.Recorder) (*AuditRecorderBridge, error) {
	if rec == nil {
		return nil, errors.New("adapter: audit.Recorder 不能为 nil")
	}
	return &AuditRecorderBridge{rec: rec}, nil
}

var _ identity.AuditRecorder = (*AuditRecorderBridge)(nil)

// Record 把 identity 的审计条目转成 platform/audit 的条目。
//
// 字段逐一对应：identity 侧不需要知道 At（由 Recorder 补时钟）。
func (b *AuditRecorderBridge) Record(ctx context.Context, e identity.AuditEntry) error {
	if b == nil || b.rec == nil {
		return errors.New("adapter: AuditRecorderBridge 未初始化")
	}
	if err := b.rec.Record(ctx, &audit.Entry{
		ActorType:  e.ActorType,
		ActorID:    e.ActorID,
		Action:     e.Action,
		TargetType: e.TargetType,
		TargetID:   e.TargetID,
		Result:     e.Result,
		Detail:     e.Detail,
		RequestID:  e.RequestID,
	}); err != nil {
		return fmt.Errorf("adapter: 写 identity 审计失败: %w", err)
	}
	return nil
}
