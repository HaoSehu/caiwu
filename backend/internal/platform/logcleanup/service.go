package logcleanup

// 本文件是「运行日志清理」的用例层：列表 / 受理 / 预览计数 / 容量守卫。
//
// # 两个用例
//
//	Create  —— 校验输入 → 容量守卫 → 建任务 →（dry_run 时同步计数并完成
//	           ／非 dry_run 时桩执行器认领后失败）→ 回读
//	List    —— 按 kind 取 log_cleanup 任务分页（不含 payload 的完整透出）
//
// # 为什么 Create 要同步跑 dry_run
//
// `dry_run=true` 的语义是「告诉我这次清理会删多少行」。把它也做成异步任务，
// 运营拿到 202 之后还得轮询一次才能看到数字——而这条查询只是一条 COUNT，
// 在 `idx_created` / `idx_status_created` 上前缀扫描，远快于一次任务轮询。
// 旧库同样是同步预览、异步（或同步）执行。
//
// 关键点：**dry_run 的结果是真实计数**，不是占位 0。写 0 会让运营误以为
// 「没东西可删」，从而跳过本该执行的清理。
//
// # 非 dry_run 为什么必须拒绝执行而不是「尽力而为」
//
// 真删需要：分批 DELETE（避免长事务）、binlog 限速、容量前置校验、
// 以及失败可续跑。当前没有任何执行器，直接在请求线程里 DELETE 会：
//   - 在 HTTP 超时后留下删到一半的表（无法判断删了多少）；
//   - 没有审计与可恢复点。
//
// 因此创建任务后立即标记失败，原因写明「执行器未接入」。这是**如实反映**
// 而不是功能缺失的掩饰：运营在列表里能看到这条记录与原因。
//
// # 容量守卫的位置
//
// 守卫在**建任务之前**：超阈值直接 409，不留下一条必然失败的 pending 任务。
// 一次被拒绝的清理请求不该在历史里留痕成「清理失败」——那会让运维去查
// 「为什么失败」，而真实原因是「根本不允许开始」。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// 分页约束（与 httpx.MaxPageSize、契约 PageSize 的 maximum 一致）。
const maxPageSize = 100

// ExecutorNotWiredCause 是桩执行器写进任务失败原因里的说明。
const ExecutorNotWiredCause = "执行器未接入：本环境未配置日志清理执行器（分批 DELETE 与 binlog 限速）；" +
	"dry_run=true 的预览计数不受影响"

// Repository 是清理任务的持久化契约，由 `cmd/adapter` 实现。
type Repository interface {
	// List 按 ID 倒序取 log_cleanup 任务（含 payload / result 原始字节）。
	List(ctx context.Context, limit, offset int) ([]Row, error)
	// Count 统计 log_cleanup 任务数。WHERE 必须与 List 逐字一致。
	Count(ctx context.Context) (int, error)
	// Get 按 ID 取一条；不存在返回 ErrTaskNotFound。
	Get(ctx context.Context, id uint64) (*Row, error)
	// CountRowsBefore 统计某通道在 before 之前的行数（dry_run 预览）。
	//
	// channel 必须是**已登记**的通道：实现方自行映射表名与时间列，
	// 绝不拼接调用方给的字符串（本包已保证只传登记值）。
	CountRowsBefore(ctx context.Context, channel Channel, before time.Time) (uint64, error)
	// TableBytes 返回通道对应表的 (数据+索引) 字节数（容量守卫）。
	//
	// 表不存在时返回 (0, nil)：尚未迁移的部署不该因此 500 —— 清理一张
	// 不存在的表本来就是空操作，而容量守卫对它的结论是「不超阈值」。
	TableBytes(ctx context.Context, channel Channel) (uint64, error)
}

// TaskRunner 是后台任务的生命周期能力（`*background.Service` 满足）。
//
// 抽成接口而不是直接依赖 `*background.Service`：本域的测试不需要构造
// 完整的后台任务服务，而生产装配两者是同一个实例。
type TaskRunner interface {
	Create(ctx context.Context, kind background.TaskKind, payload any, dedupeKey string, actor background.Actor) (*background.Task, error)
	Claim(ctx context.Context, id uint64) error
	Complete(ctx context.Context, id uint64, result any) error
	Fail(ctx context.Context, id uint64, cause error) error
}

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 清理任务仓储（必填）。
	Repository Repository
	// Tasks 是后台任务用例集（必填）。
	Tasks TaskRunner
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
}

// Service 是清理域的用例集。
type Service struct {
	repo  Repository
	tasks TaskRunner
	clock func() time.Time
}

// NewService 构造用例集；Repository / Tasks 任一为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	switch {
	case deps.Repository == nil:
		return nil, errs.New(errs.CodePLTInternal, "logcleanup: Repository 不能为 nil")
	case deps.Tasks == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"logcleanup: Tasks（后台任务用例集）不能为 nil（否则无法受理清理任务）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: deps.Repository, tasks: deps.Tasks, clock: clock}, nil
}

// Clock 返回服务使用的时钟（测试用）。
func (s *Service) Clock() time.Time { return s.clock() }

// Page 是一页清理任务。
type Page struct {
	Items []Record
	Total int
}

// List 返回一页清理任务。
func (s *Service) List(ctx context.Context, limit, offset int) (Page, error) {
	if limit < 1 || limit > maxPageSize {
		return Page{}, invalidf("page_size 必须在 1..%d 之间（收到 %d）", maxPageSize, limit).
			WithFields(fieldError("page_size", "超出允许范围"))
	}
	if offset < 0 {
		return Page{}, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}
	rows, err := s.repo.List(ctx, limit, offset)
	if err != nil {
		return Page{}, fmt.Errorf("logcleanup: 查询清理任务失败: %w", err)
	}
	total, err := s.repo.Count(ctx)
	if err != nil {
		return Page{}, fmt.Errorf("logcleanup: 统计清理任务失败: %w", err)
	}
	// 非 nil 切片：序列化成 [] 而不是 null。
	items := make([]Record, 0, len(rows))
	for i := range rows {
		items = append(items, rows[i].Record())
	}
	return Page{Items: items, Total: total}, nil
}

// CreateInput 是一次清理受理的输入。
type CreateInput struct {
	// Channel 是清理通道（必须是登记值）。
	Channel Channel
	// Before 是截止时刻（早于它的行会被清理）。
	Before time.Time
	// DryRun 为 true 时只统计待删行数。
	DryRun bool
	// Actor 是发起的管理员（写进任务的 created_by_*）。
	Actor background.Actor
}

// Create 受理一次日志清理。
//
// 顺序（顺序本身是规则）：
//
//  1. 入参校验（通道闭集、before 非零且不晚于现在）；
//  2. 容量守卫（超阈值 409，**不建任务**）；
//  3. 建任务；
//  4. dry_run → 同步计数并完成；非 dry_run → 桩执行器认领后失败；
//  5. 回读终态。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Record, error) {
	if !in.Channel.Valid() {
		return nil, errInvalid("channel", "不支持的清理通道")
	}
	now := s.clock().UTC()
	before, err := validateBefore(in.Before, now)
	if err != nil {
		return nil, err
	}
	if err := in.Actor.Validate(); err != nil {
		return nil, err
	}

	// 容量守卫：目标表过大时拒绝执行（要求先归档）。
	bytes, berr := s.repo.TableBytes(ctx, in.Channel)
	if berr != nil {
		return nil, fmt.Errorf("logcleanup: 读取目标表容量失败: %w", berr)
	}
	if bytes >= CapacityGuardBytes {
		return nil, fmt.Errorf("%w: 通道 %s 当前约 %.2f GiB（阈值 %.0f GiB），请先归档",
			ErrCapacityGuard, in.Channel.Label(),
			float64(bytes)/(1<<30), float64(CapacityGuardBytes)/(1<<30))
	}

	raw, merr := encodePayload(in.Channel, before, in.DryRun)
	if merr != nil {
		return nil, merr
	}
	task, terr := s.tasks.Create(ctx, background.KindLogCleanup, rawPayload{raw}, "", in.Actor)
	if terr != nil {
		return nil, fmt.Errorf("logcleanup: 创建清理任务失败: %w", terr)
	}
	if task == nil || task.ID == 0 {
		return nil, errors.New("logcleanup: 后台任务用例集返回了空任务（违约）")
	}

	if in.DryRun {
		if derr := s.runDryRun(ctx, task.ID, in.Channel, before); derr != nil {
			return nil, derr
		}
	}
	// 真删路径：任务保持 pending，由 worker 进程认领执行
	// （internal/platform/logcleanup/task_handler.go）。
	//
	// 此前这里是 `failNotWired`——认领后立即标失败。那是因为当时没有 worker，
	// 任务会永远停在 pending。现在有了执行器，保持 pending 才是正确语义：
	// 受理即返回 202（异步），执行进度与结果由任务列表回读。

	rec, rerr := s.repo.Get(ctx, task.ID)
	if rerr != nil {
		return nil, fmt.Errorf("logcleanup: 回读任务 %d 失败: %w", task.ID, rerr)
	}
	if rec == nil {
		return nil, fmt.Errorf("logcleanup: 回读任务 %d 得到空记录（违约）", task.ID)
	}
	out := rec.Record()
	return &out, nil
}

// rawPayload 让 payload 以原始 JSON 落库（而不是被再序列化一次成字符串）。
//
// `background.Create` 对 payload 做 `json.Marshal`：若直接传 json.RawMessage，
// 它会变成 base64 字符串；若传 []byte 同样。传一个实现了 MarshalJSON 的
// 包装类型，才能让落库的是原对象。
type rawPayload struct{ raw []byte }

// MarshalJSON 返回原始字节。
func (p rawPayload) MarshalJSON() ([]byte, error) {
	if len(p.raw) == 0 {
		return []byte("null"), nil
	}
	return p.raw, nil
}

// runDryRun 同步统计待删行数并完成任务。
//
// 计数失败**不**把任务标记失败：运营仍然需要看到这条清理请求存在过，
// 而失败原因会写进任务。返回错误会让「列表里没有这条记录、也没人知道
// 失败过」——那比一条 failed 记录更难排查。
func (s *Service) runDryRun(ctx context.Context, id uint64, channel Channel, before time.Time) error {
	if err := s.tasks.Claim(ctx, id); err != nil {
		if errors.Is(err, background.ErrNotPending) {
			// 已被真实 worker 认领（或已终态）：保持原样，由执行器接手。
			return nil
		}
		if errors.Is(err, background.ErrTaskNotFound) {
			return fmt.Errorf("%w: 任务 %d 在受理后消失", ErrTaskNotFound, id)
		}
		return fmt.Errorf("logcleanup: 认领任务 %d 失败: %w", id, err)
	}
	rows, err := s.repo.CountRowsBefore(ctx, channel, before)
	if err != nil {
		// 计数失败：用 Fail 收尾（带真实原因），而不是让任务停在 running。
		// 停在 running 会被卡死检测当成「执行中」，而后端没有任何人在跑它。
		cause := fmt.Errorf("统计待删行数失败: %w", err)
		if ferr := s.tasks.Fail(ctx, id, cause); ferr != nil {
			return fmt.Errorf("logcleanup: 统计失败后收尾任务 %d 也失败: %w", id, ferr)
		}
		return nil
	}
	raw, merr := encodeResult(rows, true)
	if merr != nil {
		return merr
	}
	if cerr := s.tasks.Complete(ctx, id, rawPayload{raw}); cerr != nil {
		// 任务已被别的执行者推进（CAS 落空）或已不存在：两者都不该让
		// 本次请求失败——计数已完成，结果已在响应里（调用方随后回读）。
		if errors.Is(cerr, background.ErrNotRunning) || errors.Is(cerr, background.ErrTaskNotFound) {
			return nil
		}
		return fmt.Errorf("logcleanup: 完成任务 %d 失败: %w", id, cerr)
	}
	return nil
}

// failNotWired 让桩执行器「认领后立即失败」（非 dry_run 的真删路径）。
//
// 与 database 域的 failNotWired 同一口径：
//   - 不能留 pending：它会被容量守卫之外的单飞检查（若有）当成「正在执行」；
//   - 不能假装成功：没删任何行却回 completed，运营会以为日志已经清干净；
//   - 已被真实 worker 抢走时不改写状态，桩会自然让位。
func (s *Service) failNotWired(ctx context.Context, id uint64) error {
	if err := s.tasks.Claim(ctx, id); err != nil {
		switch {
		case errors.Is(err, background.ErrNotPending):
			return nil
		case errors.Is(err, background.ErrTaskNotFound):
			return fmt.Errorf("%w: 任务 %d 在受理后消失", ErrTaskNotFound, id)
		default:
			return fmt.Errorf("logcleanup: 认领任务 %d 失败: %w", id, err)
		}
	}
	if err := s.tasks.Fail(ctx, id, errors.New(ExecutorNotWiredCause)); err != nil {
		if errors.Is(err, background.ErrNotRunning) || errors.Is(err, background.ErrTaskNotFound) {
			return nil
		}
		return fmt.Errorf("logcleanup: 把任务 %d 标记为「执行器未接入」失败: %w", id, err)
	}
	return nil
}

// validateBefore 校验截止时刻。
//
// 三条规则：
//  1. 零值 → 422（缺字段与「1970 年」在 JSON 解析后无法区分，必须显式拒绝）；
//  2. 晚于现在 → 422：清理未来的日志是无意义且危险的（一旦有人传
//     2100-01-01，等价于清空整张表）；
//  3. 允许任意早的时刻：真正的「全部清空」由运维显式传一个很早的
//     时间点，语义清楚且留痕。
func validateBefore(raw, now time.Time) (time.Time, error) {
	if raw.IsZero() {
		return time.Time{}, errInvalid("before", "必须指定截止时间（早于该时刻的日志将被清理）")
	}
	before := raw.UTC()
	// 允许 1 分钟时钟偏差：调用方与本服务的时钟未必同源。
	if before.After(now.Add(time.Minute)) {
		return time.Time{}, errInvalid("before", "截止时间不能晚于当前时间")
	}
	return before, nil
}

// invalidf 构造 422 业务错误。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}

// ChannelSummary 是通道登记表的只读投影（供 handler 的 422 提示用）。
type ChannelSummary struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// Channels 返回登记通道（顺序稳定，供错误文案与前端下拉使用）。
func Channels() []ChannelSummary {
	order := []Channel{
		ChannelActivity, ChannelAdminLogin, ChannelAPI,
		ChannelSMS, ChannelEmail, ChannelScheduleRun,
	}
	out := make([]ChannelSummary, 0, len(order))
	for _, c := range order {
		out = append(out, ChannelSummary{Code: string(c), Label: c.Label()})
	}
	return out
}
