// Package idempotency 提供统一幂等。
//
// 设计依据：
//   - docs/API-DESIGN.md §1.5（键格式、同键语义、保留期 ≥24h）
//   - docs/DECISIONS.md ADR-006（资金类写操作强制 Idempotency-Key）
//   - docs/DOMAIN-MODEL.md §2.1.3（旧 `FinanceIdempotencyService` 的语义）
//
// 语义（必须与旧系统对齐，见 §2.1.3 表）：
//
//	| 场景                      | 行为                                  |
//	|--------------------------|---------------------------------------|
//	| 同键 + 同 payload 摘要     | 重放：返回首次结果，不重复执行           |
//	| 同键 + 不同 payload 摘要   | 冲突：409，**既不执行也不覆盖**          |
//	| 首次请求（键不存在）        | 执行并记录结果                         |
//	| 同键仍在执行中（未完成）    | 冲突：409，避免并发重复执行              |
//
// **硬约束：幂等记录必须在业务事务之外。**
// 若包在业务事务里，业务回滚会把幂等事实一起带走，退化成没有幂等
// （DOMAIN-MODEL.md §2.1.3 末段，证据 `FinanceIdempotencyService.php:22-24`）。
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// KeyHeader 是幂等键的请求头（API-DESIGN.md §1.5）。
const KeyHeader = "Idempotency-Key"

// ReplayHeader 标记「本次是重放首次结果」。
const ReplayHeader = "Idempotent-Replay"

// MinTTL 是幂等记录的最小保留期（§1.5：≥24h）。
const MinTTL = 24 * time.Hour

// keyPattern 是键格式：`^[A-Za-z0-9_-]{16,128}$`（§1.5）。
//
// 为什么限制字符集：键会参与存储 key 拼接，放开会让注入面变大；
// 长度下限 16 是为了让客户端有足够熵，避免不同意图撞键。
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// ValidateKey 校验幂等键格式。格式非法返回 422。
func ValidateKey(key string) error {
	if key == "" {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid, "缺少 Idempotency-Key")
	}
	if !keyPattern.MatchString(key) {
		return errs.New(errs.CodePLTIdempotencyKeyInvalid,
			"Idempotency-Key 必须是 16..128 位字母、数字、下划线或连字符")
	}
	return nil
}

// Fingerprint 计算请求体摘要，用于区分「同键同 payload」与「同键异 payload」。
//
// 用 sha256 而非原始 payload：摘要定长、不含业务数据（PII 不进存储）。
func Fingerprint(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// Record 是一次幂等操作的持久化形态。
type Record struct {
	Key         string
	Fingerprint string
	// Status 取值：processing / succeeded / failed
	Status string
	// Result 是首次执行的结果（JSON 字节），重放时原样返回
	Result []byte
}

// 记录状态。
const (
	StatusProcessing = "processing"
	StatusSucceeded  = "succeeded"
	StatusFailed     = "failed"
)

// Store 是幂等记录的存储契约。
//
// **必须原子**：Begin 的语义是
//
//	若 key 不存在            → 写入 processing，acquired=true
//	若 key 存在且状态 failed  → 改写为 processing，acquired=true（允许同键重试）
//	否则（processing/succeeded）→ 返回现有记录，acquired=false
//
// 为什么「failed 可重新占用」必须在这一步原子完成：
// 若拆成「读 → 判断 → 删除 → 写入」四步，两个重试请求可能同时通过判断、
// 都执行 fn —— 幂等就失效了。Redis 适配层用 Lua 脚本实现这个复合语义。
type Store interface {
	// Begin 尝试占用键（failed 状态可被重新占用，见上）。
	Begin(ctx context.Context, key, fingerprint string, ttl time.Duration) (rec Record, acquired bool, err error)
	// Finish 写入终态结果。
	Finish(ctx context.Context, key string, status string, result []byte, ttl time.Duration) error
	// Release 删除记录（用于「执行失败且不应留下痕迹」的场景）。
	Release(ctx context.Context, key string) error
}

// Manager 是幂等的对外入口。
type Manager struct {
	store Store
	ttl   time.Duration
}

// New 构造 Manager；ttl 小于 MinTTL 时按 MinTTL 处理（不得低于契约）。
func New(store Store, ttl time.Duration) (*Manager, error) {
	if store == nil {
		return nil, errors.New("idempotency: store 不能为 nil")
	}
	if ttl < MinTTL {
		ttl = MinTTL
	}
	return &Manager{store: store, ttl: ttl}, nil
}

// Replay 是重放时返回的结果。
type Replay struct {
	Result []byte
	// Hit 为 true 表示这是重放（客户端应收到 Idempotent-Replay: true）
	Hit bool
}

// Do 执行一次幂等操作。
//
// fn 只在「首次占用成功」时被调用；重放与冲突都不会执行 fn。
//
// 错误语义：
//   - 键格式非法 → 422 PLT_IDEMPOTENCY_KEY_INVALID
//   - 同键异摘要 / 同键仍在执行中 → 409 IDN? 不，见下
//   - fn 失败 → 记录 failed 并向上返回 fn 的错误
func (m *Manager) Do(ctx context.Context, key string, payload []byte, fn func(context.Context) ([]byte, error)) (Replay, error) {
	if err := ValidateKey(key); err != nil {
		return Replay{}, err
	}
	fp := Fingerprint(payload)

	rec, acquired, err := m.store.Begin(ctx, key, fp, m.ttl)
	if err != nil {
		return Replay{}, fmt.Errorf("idempotency: 占用键失败: %w", err)
	}

	// **摘要比对必须在任何分支之前**。
	//
	// 曾经的 bug（与 finance 的 `OperationService.Begin` 同构）：
	// `acquired == true` 时直接执行 fn，而 Store.Begin 对 **failed** 记录
	// 会「重新占用并返回 acquired=true」——于是「首次失败 → 同 key 提交不同内容」
	// 可以绕过 409 并执行一笔完全不同的操作。
	//
	// 用 `rec.Fingerprint` 判定：Store 实现必须在重新占用时回传**原始指纹**
	// （不得用新指纹覆盖），否则这里无法区分。
	if acquired && rec.Fingerprint != "" && rec.Fingerprint != fp {
		return Replay{}, errs.New(errs.CodeFINIdempotencyConflict,
			"同一 Idempotency-Key 被用于不同请求内容")
	}

	if !acquired {
		// 已存在记录：先比对摘要，再决定是重放还是冲突。
		if rec.Fingerprint != fp {
			return Replay{}, errs.New(errs.CodeFINIdempotencyConflict,
				"同一 Idempotency-Key 被用于不同请求内容")
		}
		switch rec.Status {
		case StatusSucceeded:
			return Replay{Result: rec.Result, Hit: true}, nil
		default:
			// processing：另一个请求正在执行。不重复执行，也不返回半成品。
			return Replay{}, errs.New(errs.CodeFINIdempotencyConflict,
				"同一 Idempotency-Key 的请求正在处理中，请稍后重试")
		}
	}

	result, ferr := fn(ctx)
	if ferr != nil {
		// 记录失败，便于同键重试；不吞掉原始错误
		if serr := m.store.Finish(ctx, key, StatusFailed, nil, m.ttl); serr != nil {
			return Replay{}, fmt.Errorf("idempotency: 记录失败状态出错（原始错误: %w）: %w", ferr, serr)
		}
		return Replay{}, ferr
	}

	if serr := m.store.Finish(ctx, key, StatusSucceeded, result, m.ttl); serr != nil {
		return Replay{}, fmt.Errorf("idempotency: 记录结果失败: %w", serr)
	}
	return Replay{Result: result, Hit: false}, nil
}
