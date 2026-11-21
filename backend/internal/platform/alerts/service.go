package alerts

// 本文件是告警域的用例层：列表 / 确认 / 关闭。
//
// # 三个用例的共同前提
//
// 告警是**管理端全局资源**：没有租户维度，因此不存在「存在但无权读」的分支。
// 「不存在」与「不可见」对外同形（都是 404），不制造第二个错误分支。
//
// # 确认与关闭的状态前置
//
//	open         ──Acknowledge──▶ acknowledged ──Resolve──▶ resolved
//	  └──────────────────── Resolve ───────────────────────▶ resolved
//
// - 重复确认（已 acknowledged / resolved）→ 409：把「已经有人处理了」如实
//   告诉调用方，而不是静默成功。静默成功会让两个管理员都以为自己处理了。
// - 重复关闭（已 resolved）→ 409：同上。**不**把 resolution 覆盖成后一次
//   的说明——闭环结论只能有一份。
//
// # 判定 404 与 409 的顺序（一次多余的查询，换一个准确的答案）
//
// 状态转移用条件 UPDATE 实现（`WHERE id=? AND status=...`），影响 0 行时
// 有两种可能：记录不存在，或状态不符。两者对外必须区分（404 / 409），
// 所以 CAS 失败后**再读一次**：
//
//	CAS 成功              → 正常返回
//	CAS 0 行 → Get 不存在 → ErrAlertNotFound（404）
//	CAS 0 行 → Get 命中   → ErrAlertConflict（409）
//
// 顺序不能反过来（先 Get 再 CAS）：那会在**成功**路径上多一次查询，
// 而失败路径本来就是低频的。也不能只返回 409——那会让「ID 打错」
// 看起来像「告警已被处理」，运营会去刷列表找一个不存在的 ID。
//
// # 审计留痕
//
// 确认与关闭都必须记录**操作人**（`acknowledged_by` / `resolved_by`）。
// 平台审计（`platform_activity_logs`）的 Writer 至今未实现，本包不伪造
// 审计记录：改用 `slog` 记一条带操作人、告警 id 与结论的 INFO 日志，
// 并在回执的 coordinatorTodo 里登记「审计接入后需补 Append 调用」。
//
// 身份为 0 一律拒绝（403）：0 在台账里表示「无人操作」，会让「谁关的」
// 永久无法追溯。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 分页约束（与 httpx.MaxPageSize、契约 PageSize 的 maximum 一致）。
const (
	// maxPageSize 是单页上限。
	//
	// 与 `errs` 的校验分两处做：HTTP 层用 `httpx.ParsePage` 拦一遍，
	// 这里再拦一遍是给「将来有非 HTTP 调用方」用的（例如运维脚本）。
	maxPageSize = 100
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 告警台账仓储（必填）。
	Repository Repository
	// Clock 可为 nil（回落 time.Now）。
	//
	// 注入时钟而不是让仓储自己取 now：确认与关闭都要把**同一个**时刻写进
	// `acknowledged_at` / `resolved_at`，两处各自 now() 会差几毫秒，
	// 排障时看「确认时刻早于关闭时刻」的先后关系就不可靠了。
	Clock func() time.Time
}

// Service 是告警域的用例集。
type Service struct {
	repo  Repository
	clock func() time.Time
}

// NewService 构造用例集；nil 仓储直接拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Repository == nil {
		return nil, errs.New(errs.CodePLTInternal, "alerts: Repository 不能为 nil")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: deps.Repository, clock: clock}, nil
}

// Page 是一页告警。
type Page struct {
	Items []Record
	Total int
}

// List 返回一页告警。
//
// `kind` 不在契约闭集内时**原样透出**并记一条 warn：表上对 kind 没有
// CHECK 约束，读侧归一成某个合法值会掩盖写入侧的 bug。前端拿到的
// 未知 kind 会走默认渲染，运营仍然看得见「有这么一条告警」。
func (s *Service) List(ctx context.Context, f Filter, limit, offset int) (Page, error) {
	if limit < 1 || limit > maxPageSize {
		return Page{}, invalidf("page_size 必须在 1..%d 之间（收到 %d）", maxPageSize, limit).
			WithFields(fieldError("page_size", "超出允许范围"))
	}
	if offset < 0 {
		return Page{}, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}
	if f.Status != "" && !f.Status.Valid() {
		return Page{}, invalidf("不支持的状态值: %s", string(f.Status)).
			WithFields(fieldError("status", "不支持的状态值"))
	}
	if f.Severity != "" && !f.Severity.Valid() {
		return Page{}, invalidf("不支持的严重度: %s", string(f.Severity)).
			WithFields(fieldError("severity", "不支持的严重度"))
	}

	rows, err := s.repo.List(ctx, f, limit, offset)
	if err != nil {
		return Page{}, fmt.Errorf("alerts: 查询告警列表失败: %w", err)
	}
	total, err := s.repo.Count(ctx, f)
	if err != nil {
		return Page{}, fmt.Errorf("alerts: 统计告警条数失败: %w", err)
	}
	for i := range rows {
		if k := Kind(rows[i].Kind); !k.Valid() {
			slog.WarnContext(ctx, "alert has out-of-contract kind",
				slog.Uint64("alert_id", rows[i].ID),
				slog.String("kind", rows[i].Kind),
				slog.String("note", "kind 不在契约闭集内（表上无 CHECK 约束），原样返回"))
		}
	}
	return Page{Items: rows, Total: total}, nil
}

// Acknowledge 确认一条未处理的告警。
//
// 幂等性：**不幂等**——重复确认返回 409（见文件头「确认与关闭的状态前置」）。
func (s *Service) Acknowledge(ctx context.Context, id, adminID uint64) error {
	if adminID == 0 {
		return errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	if id == 0 {
		return ErrAlertNotFound
	}
	now := s.clock().UTC()
	ok, err := s.repo.Acknowledge(ctx, id, adminID, now)
	if err != nil {
		return fmt.Errorf("alerts: 确认告警 %d 失败: %w", id, err)
	}
	if !ok {
		return s.explainCASMiss(ctx, id, "确认")
	}
	slog.InfoContext(ctx, "alert acknowledged",
		slog.Uint64("alert_id", id),
		slog.Uint64("admin_id", adminID))
	return nil
}

// Resolve 关闭一条未闭环的告警。
//
// resolution 由调用方保证已过 `ValidateResolution`？不——**这里再校验一遍**：
// HTTP 层与用例层各校验一次不是冗余，而是把「入库前必须合法」这条不变量
// 放在唯一能保证它的地方。仓储层不校验业务文本。
func (s *Service) Resolve(ctx context.Context, id, adminID uint64, resolution string) error {
	if adminID == 0 {
		return errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	if id == 0 {
		return ErrAlertNotFound
	}
	note, err := ValidateResolution(resolution)
	if err != nil {
		return err
	}
	now := s.clock().UTC()
	ok, err := s.repo.Resolve(ctx, id, adminID, note, now)
	if err != nil {
		return fmt.Errorf("alerts: 关闭告警 %d 失败: %w", id, err)
	}
	if !ok {
		return s.explainCASMiss(ctx, id, "关闭")
	}
	slog.InfoContext(ctx, "alert resolved",
		slog.Uint64("alert_id", id),
		slog.Uint64("admin_id", adminID),
		slog.String("resolution", note))
	return nil
}

// explainCASMiss 在条件更新影响 0 行时区分「不存在」（404）与「状态不符」（409）。
//
// 这个二次读取只在失败路径发生（见文件头）。Get 自身出错时原样上抛——
// 那是 DB 故障，不能因为它在错误路径上就降级成 404/409。
func (s *Service) explainCASMiss(ctx context.Context, id uint64, verb string) error {
	rec, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, ErrAlertNotFound) {
			return ErrAlertNotFound
		}
		return fmt.Errorf("alerts: 回读告警 %d 状态失败: %w", id, err)
	}
	return fmt.Errorf("%w: 告警 #%d 当前状态为 %s，无法%s",
		ErrAlertConflict, id, rec.StatusEnum(), verb)
}

// invalidf 构造 422 业务错误。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}
