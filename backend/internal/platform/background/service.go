package background

// 后台任务的用例层：创建 / 查询 / 认领 / 进度 / 完成 / 失败。
//
// # 为什么每个状态转移都要「先判后写」
//
// 本包面向的是**多 worker 并发**场景（worker 数 ≥ 1，且进程可多实例部署）。
// 状态转移的 SQL 都带前置状态条件（`WHERE status = 'pending'` 等），但
// `UPDATE` 返回 0 行时无法区分两种原因：行不存在，还是状态不对。若把两种
// 原因混成同一个错误，调用方会得到完全相同的结果——「任务没了」与
// 「别人先领走了」的处置方式恰恰相反（前者要告警查数据，后者是正常竞争）。
// 因此 0 行时回查一次当前状态，把原因说清楚。
//
// 回查与更新之间仍有窗口（回查看到 running，随后任务就完成了），但它只影响
// **错误文案的精确度**，不影响正确性：更新本身是原子的，0 行就是没写成功。
//
// # 不静默吞错误
//
// 所有仓储错误都包一层上下文后返回。`errs` 只用于「入参不合法」，
// 存储故障（`*sql.DB` 报错）保持为普通 error，由上层归一到 500——
// 把「数据库挂了」报成 422 会让客户端反复重试一条永远失败的任务。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/audit"
	"caiwu/reconstruction/internal/platform/errs"
)

// 领域哨兵错误。
//
// 用哨兵而不是业务错误码：它们是**状态机冲突**，HTTP 层要按 404/409
// 分别翻译；而 errs 里没有「任务」专有码（本轮边界不含 errs 改动）。
var (
	// ErrTaskNotFound 表示任务不存在（或不属于当前发起方——对外同形为 404）。
	ErrTaskNotFound = errors.New("background: 后台任务不存在")
	// ErrNotPending 表示任务不在 pending，无法被认领。
	ErrNotPending = errors.New("background: 任务不在待执行状态")
	// ErrNotRunning 表示任务不在 running，无法写进度或终态。
	ErrNotRunning = errors.New("background: 任务不在运行状态")
	// ErrDuplicateDedupe 表示创建时撞上「同 kind + 同去重键」的未完成任务。
	//
	// 适配器把 MySQL 1062 翻译成它；用例层随后复用既有任务（见 Create）。
	ErrDuplicateDedupe = errors.New("background: 同去重键的任务仍在执行")
)

// 输入约束。
const (
	// MaxDedupeKeyLen 是去重键长度上限，与列宽 `dedupe_key VARCHAR(191)`
	// 一致（191 是 utf8mb4 下 767 字节索引前缀时代的通用上限）。
	MaxDedupeKeyLen = 191
	// MaxPayloadBytes 是 payload 序列化后的字节上限（64 KiB）。
	//
	// 任务参数是「备份范围、扫描目标」这类小结构；64 KiB 足够，而更大的
	// 输入通常意味着把文件内容塞进了任务参数——那应落对象存储、参数里只放 key。
	MaxPayloadBytes = 64 << 10
	// MaxResultBytes 是 result 序列化后的字节上限（256 KiB）。
	//
	// 结果的典型形态是「迁移了多少个文件、扫描发现了哪些不一致项」，
	// 比参数宽一些；但同样不允许把日志全文写回去。
	MaxResultBytes = 256 << 10
	// MaxErrorRunes 是失败原因的长度上限，与列宽 `error VARCHAR(500)` 一致。
	//
	// 按**字符**计（不是字节）：MySQL 的 LEFT() 对 VARCHAR 按字符截断，
	// 若这里按字节截断，中文堆栈会被切在半个字符上。
	MaxErrorRunes = 500
)

// Repository 是后台任务的持久化契约，由 cmd/adapter 实现。
//
// 返回 `*Task` 而不是值：查不到的语义由 ErrTaskNotFound 表达，
// 「零值 Task」永远不该被当成正常结果返回给调用方。
type Repository interface {
	// Create 插入一条 pending 任务，返回**落库后**的完整任务。
	//
	// 入参按指针传递：CreateInput 已到 80 字节，按值传递会在每个实现与调用点
	// 各拷贝一份，而它只被读取、不被修改（实现方不得改写调用方的入参）。
	//
	// 撞上唯一键 `uk_dedupe_active` 时必须返回 ErrDuplicateDedupe
	// （不得把驱动错误原文带出来：原文里含冲突键值，可能被写进响应）。
	Create(ctx context.Context, in *CreateInput) (*Task, error)

	// FindActiveByDedupe 查找同 kind + 同去重键的未完成任务。
	// 查不到返回 ErrTaskNotFound。
	//
	// 返回的是**投影**（不含 payload/result/发起人）：它只用于「复用既有任务」
	// 与「正在执行中，请稍后」这类场景，调用方不应依赖其余字段。
	FindActiveByDedupe(ctx context.Context, kind TaskKind, dedupeKey string) (*Task, error)

	// Get 按 ID 取任务；不存在返回 ErrTaskNotFound。
	Get(ctx context.Context, id uint64) (*Task, error)

	// ListByCreator 返回某个发起方创建的任务（按 ID 倒序）。
	ListByCreator(ctx context.Context, actor Actor, limit, offset int) ([]Task, error)

	// CountByCreator 返回同一发起方的任务总数。WHERE 必须与 ListByCreator
	// **逐字一致**，否则分页会出现「最后一页为空 / 越界仍有数据」。
	CountByCreator(ctx context.Context, actor Actor) (int64, error)

	// Claim 原子地把 pending 改为 running（`WHERE status = 'pending'`）。
	// 返回 true 表示本次认领成功；false 表示已被别人领走或任务不在 pending。
	Claim(ctx context.Context, id uint64, startedAt time.Time) (bool, error)

	// UpdateProgress 只在 running 时更新进度。
	// 返回 false 表示状态不符或行不存在。
	UpdateProgress(ctx context.Context, id uint64, percent uint8) (bool, error)

	// Complete 把 running 改为 completed，同时写 result 与 finished_at。
	//
	// **两列必须同一条语句写**：表上有 CHECK 约束保证
	// 「终态 ⟺ finished_at 非空」，分两次写会在提交前留下非法中间态。
	Complete(ctx context.Context, id uint64, result json.RawMessage, finishedAt time.Time) (bool, error)

	// Fail 把 running 改为 failed，同时写 error（截断到列宽）与 finished_at。
	Fail(ctx context.Context, id uint64, cause string, finishedAt time.Time) (bool, error)
}

// CreateInput 是创建任务的仓储入参。
type CreateInput struct {
	Kind      TaskKind
	Payload   json.RawMessage
	DedupeKey string
	Actor     Actor
}

// Service 是后台任务的用例集。
type Service struct {
	repo  Repository
	clock func() time.Time
}

// NewService 构造用例集。
//
// **fail-closed**：repo 为 nil 时拒绝构造。缺仓储的服务要么在调用时 panic，
// 要么静默返回「没有任务」——后者会让运维以为任务创建成功了。
func NewService(repo Repository, clock func() time.Time) (*Service, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "background: Repository 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: repo, clock: clock}, nil
}

// Clock 返回服务使用的时钟（测试与上层排障用）。
func (s *Service) Clock() time.Time { return s.clock() }

// Create 创建一个 pending 任务。
//
// 去重语义（与表的生成列一致，见包注释）：
//   - 同 `kind + dedupe_key` 已有 pending/running 任务时**复用**它并返回，
//     不报错——「正在扫描中，请稍后再点」不应该让用户看到一次失败；
//   - 去重键为空时生成列是 `:kind`，因此同一 kind 同时只能有一个未完成任务。
//     **这是 schema 的现状，不是本函数的额外限制**；
//   - 已完成的同 key 任务不参与去重（生成列在终态折叠成 NULL），可以重新创建。
//
// 竞态处理：插入撞键后回查未完成任务，若恰好在这两步之间它完成了（回查
// 落空），重试一次插入。重试上限 2 次——连续两次「撞键后又查不到」只可能
// 是短时间内反复完成/创建同一 key，继续循环会放大数据库压力。
func (s *Service) Create(ctx context.Context, kind TaskKind, payload any, dedupeKey string, actor Actor) (*Task, error) {
	if err := validateKind(kind); err != nil {
		return nil, err
	}
	if err := actor.Validate(); err != nil {
		return nil, err
	}
	key, err := normalizeDedupeKey(dedupeKey)
	if err != nil {
		return nil, err
	}
	raw, err := marshalPayload(payload)
	if err != nil {
		return nil, err
	}

	in := CreateInput{Kind: kind, Payload: raw, DedupeKey: key, Actor: actor}

	const maxAttempts = 2
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		task, cerr := s.repo.Create(ctx, &in)
		if cerr == nil {
			return task, nil
		}
		if !errors.Is(cerr, ErrDuplicateDedupe) {
			return nil, fmt.Errorf("background: 创建后台任务失败: %w", cerr)
		}
		// 撞键：复用既有未完成任务。
		existing, ferr := s.repo.FindActiveByDedupe(ctx, kind, key)
		if ferr == nil {
			return s.enrichReused(ctx, existing, key)
		}
		if !errors.Is(ferr, ErrTaskNotFound) {
			return nil, fmt.Errorf("background: 查询同去重键的未完成任务失败: %w", ferr)
		}
		// 回查落空：冲突行在两步之间结束了，重试插入。
		if attempt == maxAttempts {
			return nil, fmt.Errorf(
				"background: 去重键 %q（kind=%s）在创建与回查之间反复变更，请稍后重试: %w",
				key, string(kind), cerr)
		}
	}
	return nil, errors.New("background: 创建后台任务失败（未预期的重试耗尽）")
}

// enrichReused 把「去重复用」的投影补成完整任务。
//
// 为什么必须回读：FindActiveByDedupe 返回的是轻量投影（不含发起人），
// 而上层要拿 Create 的返回值做「这个任务是不是我的」判断（越权一律 404）。
// 投影里 CreatedByType/ID 是零值，`OwnedBy(actor)` 恒为 false——若直接返回，
// 发起人自己发起的任务在第二次点击时会被判成「他人任务」，表现为
// 「第一次点有反应，第二次点 404」。
//
// 回读失败的处理：投影本身仍是可用的（ID/kind/status 齐全），但缺发起人
// 就无法安全地做归属判断。这里选择**报错而不是返回残缺任务**——
// 让调用方看到一次明确的失败，好过让他在错误的前提下继续。
// 例外：回读发现任务已不存在（回查与回读之间被清理），返回 ErrTaskNotFound，
// 由调用方重试 Create（终态行不参与去重，重试会真正插入）。
func (s *Service) enrichReused(ctx context.Context, projection *Task, key string) (*Task, error) {
	if projection == nil || projection.ID == 0 {
		return nil, ErrTaskNotFound
	}
	full, err := s.repo.Get(ctx, projection.ID)
	if err != nil {
		if errors.Is(err, ErrTaskNotFound) {
			return nil, ErrTaskNotFound
		}
		return nil, fmt.Errorf("background: 回读去重复用的任务 %d 失败: %w", projection.ID, err)
	}
	if full == nil || full.ID == 0 {
		return nil, ErrTaskNotFound
	}
	// 投影里明确知道的值优先补齐（Get 不选 dedupe_key 列）。
	if full.DedupeKey == "" {
		full.DedupeKey = key
	}
	if len(full.Payload) == 0 {
		full.Payload = projection.Payload
	}
	return full, nil
}

// Get 按 ID 取任务。
func (s *Service) Get(ctx context.Context, id uint64) (*Task, error) {
	if id == 0 {
		return nil, ErrTaskNotFound
	}
	task, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrTaskNotFound) {
			return nil, ErrTaskNotFound
		}
		return nil, fmt.Errorf("background: 查询后台任务失败: %w", err)
	}
	if task == nil || task.ID == 0 {
		// 仓储契约要求查不到返回 ErrTaskNotFound；返回零值是违约。
		// 把违约当成「不存在」比把空 ID 交给上层更安全。
		return nil, ErrTaskNotFound
	}
	return task, nil
}

// ListByCreator 返回发起方的任务分页。
//
// page 从 1 开始，size 为 1..100（与契约的 Page / PageSize 参数一致）。
// 越界一律 422：静默夹取会让「我要第 3 页」悄悄变成第 1 页。
func (s *Service) ListByCreator(ctx context.Context, actor Actor, page, size int) ([]Task, int64, error) {
	if err := actor.Validate(); err != nil {
		return nil, 0, err
	}
	if page < 1 {
		return nil, 0, invalidf("page 必须从 1 开始（收到 %d）", page).
			WithFields(fieldError("page", "必须从 1 开始"))
	}
	if size < 1 || size > 100 {
		return nil, 0, invalidf("page_size 必须在 1..100 之间（收到 %d）", size).
			WithFields(fieldError("page_size", "必须在 1..100 之间"))
	}
	// **先判溢出再算偏移**：page 由调用方给出，可能非常大。溢出后 offset 变成
	// 负数，`LIMIT ? OFFSET ?` 收到负偏移在 MySQL 上会报语法错（表现为 500），
	// 而根因是纯入参问题，应当在编造出错误偏移之前就拒绝。
	if page-1 > int(^uint(0)>>1)/size {
		return nil, 0, invalidf("page 过大（%d）", page).
			WithFields(fieldError("page", "超出允许范围"))
	}
	offset := (page - 1) * size
	items, err := s.repo.ListByCreator(ctx, actor, size, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("background: 查询后台任务列表失败: %w", err)
	}
	total, err := s.repo.CountByCreator(ctx, actor)
	if err != nil {
		return nil, 0, fmt.Errorf("background: 统计后台任务失败: %w", err)
	}
	if items == nil {
		items = []Task{} // 序列化成 [] 而不是 null
	}
	return items, total, nil
}

// Claim 让 worker 认领一个待执行任务（pending → running）。
//
// 幂等性由 SQL 的 `WHERE status = 'pending'` 保证：两个并发 Claim 中
// 只有一个返回 nil，另一个得到 ErrNotPending。**调用方必须检查该错误并跳过
// 执行**——忽略它会导致同一个任务被两个 worker 各跑一遍（重复备份、重复清理）。
func (s *Service) Claim(ctx context.Context, id uint64) error {
	if id == 0 {
		return ErrTaskNotFound
	}
	ok, err := s.repo.Claim(ctx, id, s.clock().UTC())
	if err != nil {
		return fmt.Errorf("background: 认领后台任务失败: %w", err)
	}
	if ok {
		return nil
	}
	return s.explainNotTransferable(ctx, id, ErrNotPending)
}

// Progress 更新任务进度（仅 running）。
//
// percent 超过 100 直接 422：表上有 `CHECK (progress_percent <= 100)`，
// 交给数据库会得到一条 500 级别的驱动错误，而根因是调用方的入参。
func (s *Service) Progress(ctx context.Context, id uint64, percent uint8) error {
	if id == 0 {
		return ErrTaskNotFound
	}
	if percent > 100 {
		return invalidf("进度必须在 0..100 之间（收到 %d）", percent).
			WithFields(fieldError("progress_percent", "必须在 0..100 之间"))
	}
	ok, err := s.repo.UpdateProgress(ctx, id, percent)
	if err != nil {
		return fmt.Errorf("background: 更新后台任务进度失败: %w", err)
	}
	if ok {
		return nil
	}
	return s.explainNotTransferable(ctx, id, ErrNotRunning)
}

// Complete 把任务标记为完成并写入结果。
//
// result 为 nil 时 result_json 写 NULL（契约不要求结果体）。
// 载荷序列化失败返回 422：序列化错误几乎必然是调用方传了不可编码的值
// （channel / func / NaN），而这是**调用方**的代码问题，原样报 500 会让
// worker 侧误以为是数据库故障。
func (s *Service) Complete(ctx context.Context, id uint64, result any) error {
	if id == 0 {
		return ErrTaskNotFound
	}
	raw, err := marshalResult(result)
	if err != nil {
		return err
	}
	ok, cerr := s.repo.Complete(ctx, id, raw, s.clock().UTC())
	if cerr != nil {
		return fmt.Errorf("background: 标记后台任务完成失败: %w", cerr)
	}
	if ok {
		return nil
	}
	return s.explainNotTransferable(ctx, id, ErrNotRunning)
}

// Fail 把任务标记为失败并记录原因。
//
// 原因会做两件事再落库：
//
//  1. **脱敏**（`audit.Redact`）：失败原因常包含「哪个用户的哪个字段」，
//     手机号/邮箱/证件号不得随任务状态外泄（契约要求响应不含 PII）；
//  2. **按字符截断到 500**：与列宽一致，避免驱动报「Data too long」——
//     那种错误会把「任务失败原因」变成「写入失败原因」，真正的原因反而丢了。
func (s *Service) Fail(ctx context.Context, id uint64, cause error) error {
	if id == 0 {
		return ErrTaskNotFound
	}
	if cause == nil {
		// 没有原因的失败无法处置：运维只能看到「失败了」。
		return errors.New("background: Fail 的 cause 不能为 nil（否则任务失败后无从排查）")
	}
	msg := truncateRunes(audit.Redact(cause.Error()), MaxErrorRunes)
	ok, err := s.repo.Fail(ctx, id, msg, s.clock().UTC())
	if err != nil {
		return fmt.Errorf("background: 标记后台任务失败失败: %w", err)
	}
	if ok {
		return nil
	}
	return s.explainNotTransferable(ctx, id, ErrNotRunning)
}

// explainNotTransferable 在 UPDATE 影响 0 行后回查任务，给出准确原因。
//
// 返回的错误信息里**只带状态名，不带 payload**：任务参数可能含内部标识。
func (s *Service) explainNotTransferable(ctx context.Context, id uint64, conflict error) error {
	task, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrTaskNotFound) {
			return ErrTaskNotFound
		}
		// 回查失败时不能假装是状态冲突：把回查错误一并返回，
		// 否则「数据库挂了」会被误报成「任务已被别人领走」。
		return errors.Join(conflict, fmt.Errorf("background: 回查任务状态失败: %w", err))
	}
	if task == nil || task.ID == 0 {
		return ErrTaskNotFound
	}
	return fmt.Errorf("%w（任务当前状态 %s）", conflict, string(task.Status))
}

// ─────────────────────────────────────────────────────────────
// 校验与序列化
// ─────────────────────────────────────────────────────────────

// validateKind 校验任务类型。
func validateKind(kind TaskKind) error {
	if kind.Valid() {
		return nil
	}
	return invalidf("未知的任务类型 %q", string(kind)).
		WithFields(fieldError("kind", "未知的任务类型"))
}

// normalizeDedupeKey 规范化去重键：去首尾空白、限长。
//
// 不做大小写归一：库排序规则 utf8mb4_unicode_ci 本身大小写不敏感，
// 应用层再转一次小写会让「返回给调用方的 key」与「它传进来的 key」不一致。
func normalizeDedupeKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	if utf8.RuneCountInString(key) > MaxDedupeKeyLen {
		return "", invalidf("去重键长度为 %d，超过上限 %d（列宽 dedupe_key VARCHAR(191)）",
			utf8.RuneCountInString(key), MaxDedupeKeyLen).
			WithFields(fieldError("dedupe_key", "过长"))
	}
	return key, nil
}

// marshalPayload 把任意载荷序列化成 JSON（nil → SQL NULL）。
func marshalPayload(payload any) (json.RawMessage, error) {
	if payload == nil {
		return nil, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, invalidf("任务参数无法序列化为 JSON: %v", err).
			WithFields(fieldError("payload", "无法序列化"))
	}
	if len(raw) > MaxPayloadBytes {
		return nil, invalidf("任务参数序列化后 %d 字节，超过上限 %d",
			len(raw), MaxPayloadBytes).
			WithFields(fieldError("payload", "过大"))
	}
	return json.RawMessage(raw), nil
}

// marshalResult 把任务结果序列化成 JSON（nil → SQL NULL）。
func marshalResult(result any) (json.RawMessage, error) {
	if result == nil {
		return nil, nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, invalidf("任务结果无法序列化为 JSON: %v", err).
			WithFields(fieldError("result", "无法序列化"))
	}
	if len(raw) > MaxResultBytes {
		return nil, invalidf("任务结果序列化后 %d 字节，超过上限 %d",
			len(raw), MaxResultBytes).
			WithFields(fieldError("result", "过大"))
	}
	return json.RawMessage(raw), nil
}

// truncateRunes 按字符截断字符串（MySQL LEFT() 对 VARCHAR 同样按字符计）。
//
// 参数名用 limit 而不是 max：max 是 Go 1.21 的内建函数，遮蔽它会让
// 「本函数内不能再用 max()」成为一条隐性规则。
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit])
}

// invalidf 构造 422 业务错误。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}
