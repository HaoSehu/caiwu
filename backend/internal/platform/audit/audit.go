// Package audit 提供统一审计。
//
// 设计依据：
//   - docs/ENGINEERING.md §2「统一审计：谁/何时/对哪个对象/做了什么/结果；append-only」
//   - docs/ENGINEERING.md §5「PII 脱敏：日志、错误响应、审计记录中的手机号/身份证/银行卡/邮箱必须脱敏」
//   - docs/SCHEMA-DESIGN.md「platform_audit_logs：append-only；actor_type/actor_id/action/target/result」
//
// 三条硬约束：
//  1. **append-only**：本包只提供 `Record`，不提供 Update/Delete。
//  2. **PII 必须脱敏**：`Detail` 在写入前过 `Redact`，原始明文不得落审计。
//  3. **写入失败不得影响业务**：审计是旁路，不能因为它挂了就回滚业务事务——
//     但**也不能静默吞掉**，必须让调用方能看到并决定（返回 error）。
package audit

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Entry 是一条审计记录。
type Entry struct {
	// ActorType 是操作者类型：admin / client / system
	ActorType string
	// ActorID 是操作者 ID（system 可为 0）
	ActorID string
	// Action 是动作标识，建议 `domain.verb`，如 `invoice.refund`
	Action string
	// TargetType / TargetID 是被操作对象
	TargetType string
	TargetID   string
	// Result 是结果：success / failure
	Result string
	// Detail 是补充说明；写入前会被脱敏
	Detail string
	// RequestID 贯穿全链路，便于与日志关联
	RequestID string
	// At 是发生时刻；为零时由 Writer 填当前时间
	At time.Time
}

// 操作者类型与结果常量（避免散落字符串）。
const (
	ActorAdmin  = "admin"
	ActorClient = "client"
	ActorSystem = "system"

	ResultSuccess = "success"
	ResultFailure = "failure"
)

// Writer 是审计的持久化契约。
//
// **只提供 Append**：append-only 由接口层面保证，实现方不得暴露 Update/Delete。
type Writer interface {
	Append(ctx context.Context, e *Entry) error
}

// Recorder 是审计的对外入口。
type Recorder struct {
	w     Writer
	clock func() time.Time
}

// New 构造 Recorder；w 不得为 nil（静默丢弃审计违反留痕要求）。
func New(w Writer, clock func() time.Time) (*Recorder, error) {
	if w == nil {
		return nil, errors.New("audit: Writer 不能为 nil（审计不得静默丢弃）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Recorder{w: w, clock: clock}, nil
}

// Record 写入一条审计。
//
// 会做三件事：校验必填字段 → 脱敏 Detail → 补时间。
// 校验失败直接返回 error（不写半条记录）。
//
// 用指针接收 Entry（152 字节）：既避免每次记录复制整个结构体，
// 也让「补时间/脱敏」就地生效，调用方可看到实际写入的内容。
func (r *Recorder) Record(ctx context.Context, e *Entry) error {
	if e == nil {
		return errors.New("audit: Entry 不能为 nil")
	}
	if err := validate(e); err != nil {
		return err
	}
	if e.At.IsZero() {
		e.At = r.clock()
	}
	e.Detail = Redact(e.Detail)
	return r.w.Append(ctx, e)
}

// validate 校验必填字段。
//
// Result 与 ActorType 用白名单：审计记录一旦写错类型，
// 后续按类型统计/告警会失真，且 append-only 改不回来。
func validate(e *Entry) error {
	if e.ActorType != ActorAdmin && e.ActorType != ActorClient && e.ActorType != ActorSystem {
		return errors.New("audit: ActorType 必须是 admin/client/system")
	}
	if e.Action == "" {
		return errors.New("audit: Action 不能为空")
	}
	if e.TargetType == "" {
		return errors.New("audit: TargetType 不能为空")
	}
	if e.Result != ResultSuccess && e.Result != ResultFailure {
		return errors.New("audit: Result 必须是 success/failure")
	}
	// system 操作可以没有 ActorID（如定时任务），其余必须有
	if e.ActorType != ActorSystem && e.ActorID == "" {
		return errors.New("audit: 非 system 操作必须带 ActorID")
	}
	return nil
}

var (
	// 手机号：11 位，1 开头。允许中间有分隔符（138-1234-5678）。
	rePhone = regexp.MustCompile(`\b1[3-9]\d[\s-]?\d{4}[\s-]?\d{4}\b`)
	// 邮箱
	reEmail = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// 身份证：18 位（末位可为 X）
	reIDCard = regexp.MustCompile(`\b\d{17}[\dXx]\b`)
	// 银行卡：16-19 位连续数字（避免误伤订单号，要求前后非数字）
	reBankCard = regexp.MustCompile(`\b\d{16,19}\b`)
)

// Redact 脱敏 PII。
//
// 规则（与 ENGINEERING.md §5-4 对齐）：
//   - 手机号 → `138****5678`（保留前 3 后 4）
//   - 邮箱   → `a***@example.com`（保留首字符与域名）
//   - 身份证 → `110***********1234`（保留前 3 后 4）
//   - 银行卡 → `****`（全遮蔽，卡号无展示必要）
//
// **顺序很重要**：先处理长模式（身份证 18 位、银行卡 16-19 位），
// 再处理手机号 11 位——否则 18 位身份证会被 11 位手机号规则切碎。
func Redact(s string) string {
	if s == "" {
		return s
	}
	s = reIDCard.ReplaceAllStringFunc(s, maskKeep(3, 4))
	s = reBankCard.ReplaceAllStringFunc(s, func(string) string { return "****" })
	s = rePhone.ReplaceAllStringFunc(s, maskPhone)
	return reEmail.ReplaceAllStringFunc(s, maskEmail)
}

// maskKeep 保留前 head 位与后 tail 位，中间用 `*`。
func maskKeep(head, tail int) func(string) string {
	return func(s string) string {
		// 先去掉分隔符再掩码，避免 `138-1234-5678` 这种形态漏网
		digits := strings.NewReplacer("-", "", " ", "").Replace(s)
		if len(digits) <= head+tail {
			return strings.Repeat("*", len(digits))
		}
		return digits[:head] + strings.Repeat("*", len(digits)-head-tail) + digits[len(digits)-tail:]
	}
}

// maskPhone 手机号保留前 3 后 4。
func maskPhone(s string) string {
	digits := strings.NewReplacer("-", "", " ", "").Replace(s)
	if len(digits) != 11 {
		return strings.Repeat("*", len(digits))
	}
	return digits[:3] + "****" + digits[7:]
}

// maskEmail 邮箱保留首字符与域名。
func maskEmail(s string) string {
	at := strings.LastIndex(s, "@")
	if at <= 0 {
		return "***"
	}
	local, domain := s[:at], s[at:]
	if len(local) <= 1 {
		return "*" + domain
	}
	return local[:1] + "***" + domain
}
