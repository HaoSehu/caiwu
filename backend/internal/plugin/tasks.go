package plugin

// 插件升级与扫描：异步受理（202 + BackgroundTask）与后台执行桩。
//
// # 为什么是异步
//
// 契约把 adminUpgradeIntegrationPlugin / adminScanIntegrationPlugin 的成功码
// 定为 **202**：扫描要遍历插件目录并对每个文件求 sha256，升级要停写、替换文件、
// 复算指纹——两者都可能耗时数秒到数分钟。同步执行会让请求超时、网关重试，
// 而重试又会触发第二轮扫描（对同一批文件重复求哈希）。
// 受理与执行必须解耦：端点只负责「登记一件事要做」，执行由后台完成。
//
// # 为什么执行体是显式桩（绝不伪造成功）
//
// 两个操作的语义真源都是**插件清单**：
//
//   - 扫描 = 重算清单里每个文件的 sha256，与 `manifest_hash` 列比对，
//     不一致即视为篡改；
//   - 升级 = 按目标清单替换文件，升级前后各校验一次指纹。
//
// 而 Go 侧**没有清单真源**（包注释不变量 6、docs/tasks/integration-plugins.md §2.3）：
// 没有插件目录、`config.Config` 没有 PLUGINS_PATH、没有 PHP 运行时，
// 迁移列注释许诺的「编译期注册表」也不存在。没有清单就无法定义
// 「对什么求哈希」「和什么比对」——任何 "completed" 都是编造出来的。
//
// 因此：任务照常受理（202，可轮询），worker 认领后**立即以明确原因失败**，
// 把缺口写进 `error` 列。运维读到的是一句能直接行动的话
// （「清单真源未定义，待架构裁决」），而不是一个虚伪的完成态。
//
// # dedupe
//
// 同一插件已有 pending/running 的同类任务时**复用**既有任务并原样返回
// （仍是 202，任务 ID 相同），不新建：运营连点两次扫描，不该产生两条扫描。
// 去重键见 scanDedupeKey / upgradeDedupeKey。
// 终态（completed/failed）不参与去重，所以「失败后重试」是新建一条任务——
// 这也正是本批桩失败之后，裁决落地重试能正常工作的前提。
//
// # 为什么不给升级/扫描加启停状态前置校验
//
// 扫描停用中的插件是完全合理的（检查文件是否被改动），升级停用中的插件
// 同样合理（先升级，再启用）。旧系统在这两条路径上也没有状态门槛。
// 加一条无真源支撑的限制，只会让运营多做一步「先启用、再扫描、再停用」。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// ErrManifestSourceUndefined 是升级/扫描执行体的固定失败原因。
//
// 措辞要能直接回答「为什么失败、下一步做什么」：运维看到它应当明白
// 不是插件坏了，而是「清单真源」这个架构项还没裁决。
//
// 长度远小于 background.MaxErrorRunes（500），且不含任何 PII / 密钥，
// 可以原样进 `platform_background_tasks.error` 列并被管理端读取。
var ErrManifestSourceUndefined = errors.New(
	"清单真源未定义：Go 侧既无插件目录、也无编译期注册表，" +
		"无法计算或比对 sha256 指纹；需先完成架构裁决（三选一）后实现执行体")

// maxTargetVersionLen 是目标版本号上限，与列 `version VARCHAR(32)` 一致。
const maxTargetVersionLen = 32

// Tasks 是后台任务能力的**消费方接口**（由 platform/background.Service 实现）。
//
// 只声明本域用到的三个方法：创建（含去重复用）、认领、失败。
// 扫描/升级当前没有「完成」路径（执行体是桩），因此**不**引入 Complete——
// 为了接口对称而预留一个永远不会被调用的方法，只会让读者以为本域会产出结果。
// 清单真源落地后连同 Complete 一起补上。
//
// 接口定义在消费方（本域）而不是直接用 *background.Service：
// 单测可以注入内存替身，不必为了验证「202 + 任务形状」去构造一张真表。
type Tasks interface {
	// Create 创建任务；同 kind + 同去重键的未完成任务已存在时返回既有任务。
	Create(ctx context.Context, kind background.TaskKind, payload any, dedupeKey string, actor background.Actor) (*background.Task, error)
	// Claim 认领任务（pending → running）。返回 background.ErrNotPending
	// 表示已被别的执行者领走或已进入终态，调用方必须跳过执行。
	Claim(ctx context.Context, id uint64) error
	// Fail 把任务标记为失败并记录原因（实现方负责脱敏与截断）。
	Fail(ctx context.Context, id uint64, cause error) error
}

// 编译期断言：平台实现漂移必须在这里变红。
var _ Tasks = (*background.Service)(nil)

// Option 是 Service 的可选装配项。
//
// 返回 error 而不是静默忽略，是为了让「传了错误的值」在**构造阶段**失败：
// 装配错误应当在启动时暴露，而不是等第一个请求返回 500。
type Option func(*Service) error

// WithTasks 注入后台任务能力（升级/扫描端点必需）。
//
// 不注入时这两个端点返回 500 `PLT_INTERNAL`（「后台任务能力未装配」），
// 其余五个端点不受影响——它们不需要任务表。
// 这不是「可选功能」，而是装配解耦：没有任务表的环境仍然能读写插件清单与配置。
//
// 传 nil 接口直接拒绝构造：`WithTasks(nil)` 只可能是拼装代码写错了，
// 放行会让服务在运行期以 500 的形式暴露同一个错误。
func WithTasks(t Tasks) Option {
	return func(s *Service) error {
		if t == nil {
			return errs.New(errs.CodePLTInternal,
				"plugin: WithTasks 收到 nil（后台任务能力不能为 nil）")
		}
		s.tasks = t
		return nil
	}
}

// goDispatch 是默认调度器：起一个协程，让请求先拿到 202。
//
// 零值 Service 走 tasksReady → ready 失败，到不了这里；构造器保证
// dispatch 非 nil。scheduleTask 仍显式判 nil，是为了让「有人手工构造
// Service{} 并直接调 RequestScan」这种违约也落到「不执行」而不是 panic——
// 受理本身已经落库，panic 会把已提交的受理变成客户端看到的 500。
func goDispatch(fn func()) { go fn() }

// tasksReady 校验后台任务能力已装配。
func (s *Service) tasksReady() error {
	if err := s.ready(); err != nil {
		return err
	}
	if s.tasks == nil {
		return errs.New(errs.CodePLTInternal,
			"plugin: 后台任务能力未装配（升级/扫描端点需要 platform/background）")
	}
	return nil
}

// ── 受理 ──────────────────────────────────────────────────────────────

// scanTaskPayload 是扫描任务的输入参数。
//
// 只放**标识**（ID / 域 / slug）：payload 原样落库、运维可直接查询，
// 因此不得包含配置值、凭据或任何 PII。域名与 slug 是公开的插件元数据。
type scanTaskPayload struct {
	PluginID uint64 `json:"plugin_id"`
	Domain   string `json:"domain"`
	Slug     string `json:"slug"`
}

// upgradeTaskPayload 是升级任务的输入参数（同上，只放标识与目标版本）。
type upgradeTaskPayload struct {
	PluginID      uint64 `json:"plugin_id"`
	Domain        string `json:"domain"`
	Slug          string `json:"slug"`
	TargetVersion string `json:"target_version"`
}

// RequestScan 受理一次插件扫描，返回后台任务。
//
// 顺序：校验能力装配 → 插件存在（404）→ 创建任务（dedupe）→ 调度执行。
// 创建成功即返回，**不等待**扫描完成：响应是受理凭证，不是扫描结果。
func (s *Service) RequestScan(ctx context.Context, pluginID, actorID uint64) (*background.Task, error) {
	if err := s.tasksReady(); err != nil {
		return nil, err
	}
	plugin, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	if actorErr := requireAdminActor(actorID); actorErr != nil {
		return nil, actorErr
	}

	payload := scanTaskPayload{PluginID: plugin.ID, Domain: plugin.Domain, Slug: plugin.Slug}
	task, err := s.tasks.Create(ctx, background.KindPluginScan, payload,
		scanDedupeKey(plugin.ID), adminActor(actorID))
	if err != nil {
		return nil, fmt.Errorf("plugin: 受理插件 %d 扫描失败: %w", plugin.ID, err)
	}
	s.scheduleTask(ctx, taskID(task))
	return task, nil
}

// RequestUpgrade 受理一次插件升级，返回后台任务。
//
// targetVersion 在这里做**二次**校验（handler 已按 JSON 形状校验过一遍）：
// 服务层可能被非 HTTP 调用方直接调用，而版本号会进入 dedupe key 与 payload。
//
// 目标版本与当前版本相同 → 422：这不是「升级」，受理它只会得到一个必然
// 失败的异步任务，让客户端多轮询一次才看到「版本没变」。
func (s *Service) RequestUpgrade(ctx context.Context, pluginID uint64, targetVersion string, actorID uint64) (*background.Task, error) {
	if err := s.tasksReady(); err != nil {
		return nil, err
	}
	plugin, err := s.getPlugin(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	version, err := normalizeTargetVersion(targetVersion)
	if err != nil {
		return nil, err
	}
	if version == plugin.Version {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"目标版本与当前版本相同（%s），无需升级", version).
			WithFields(errs.FieldError{Field: "target_version", Message: "与当前版本相同"})
	}
	if actorErr := requireAdminActor(actorID); actorErr != nil {
		return nil, actorErr
	}

	payload := upgradeTaskPayload{
		PluginID:      plugin.ID,
		Domain:        plugin.Domain,
		Slug:          plugin.Slug,
		TargetVersion: version,
	}
	task, err := s.tasks.Create(ctx, background.KindPluginUpgrade, payload,
		upgradeDedupeKey(plugin.ID, version), adminActor(actorID))
	if err != nil {
		return nil, fmt.Errorf("plugin: 受理插件 %d 升级失败: %w", plugin.ID, err)
	}
	s.scheduleTask(ctx, taskID(task))
	return task, nil
}

// taskID 安全取任务 ID（Create 违约返回 nil 时按 0 处理，不 panic）。
func taskID(task *background.Task) uint64 {
	if task == nil {
		return 0
	}
	return task.ID
}

// requireAdminActor 校验操作人 ID 可用。
//
// 走到这里时 handler 已经拒绝过非数字与 0 的主体，因此 0 只可能来自
// 非 HTTP 调用方的拼装错误——报 500 而不是 422：422 会让调用方去改请求参数，
// 而真正要改的是装配代码。
func requireAdminActor(actorID uint64) error {
	if actorID == 0 {
		return errs.New(errs.CodePLTInternal,
			"plugin: 操作人 ID 为 0（后台任务的发起方必须可审计）")
	}
	return nil
}

// adminActor 把管理员 ID 包装成后台任务发起方。
func adminActor(actorID uint64) background.Actor {
	return background.Actor{Type: background.ActorAdmin, ID: actorID}
}

// normalizeTargetVersion 规范化并校验目标版本号。
//
// 拒绝控制字符：版本号会原样进入 dedupe key 与 payload，换行/制表符会让
// 「看起来相同」的两个版本产生不同键，也会让后续按版本检索出现不可见差异。
func normalizeTargetVersion(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "target_version 不能为空").
			WithFields(errs.FieldError{Field: "target_version", Message: "不能为空"})
	}
	if utf8.RuneCountInString(v) > maxTargetVersionLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"target_version 长度为 %d，超过上限 %d", utf8.RuneCountInString(v), maxTargetVersionLen).
			WithFields(errs.FieldError{Field: "target_version", Message: "过长"})
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return "", errs.New(errs.CodePLTValidationFailed,
				"target_version 不能包含控制字符").
				WithFields(errs.FieldError{Field: "target_version", Message: "包含控制字符"})
		}
	}
	return v, nil
}

// scanDedupeKey / upgradeDedupeKey 构造去重键。
//
// 表上的唯一键是 `dedupe_key + ':' + kind`（生成列 `dedupe_active`），
// kind 已经区分了操作类型，所以这里**不**再重复写 kind 前缀：
// 重复只会让键变长，并让读 SQL 的人以为两层都有意义。
//
// 升级把目标版本纳入键：升级到 1.2 与升级到 1.3 是两件事，
// 不该因为「都在升级同一个插件」而互相吞掉（吞掉会让第二次点击
// 拿到一个指向别的版本的任务，客户端却以为自己的请求被受理了）。
//
// 长度上限：`plugin/` + 20 位 ID + `/` + 32 位版本 = 60 字符，
// 远小于 background.MaxDedupeKeyLen（191）。
func scanDedupeKey(pluginID uint64) string {
	return "plugin/" + strconv.FormatUint(pluginID, 10)
}

func upgradeDedupeKey(pluginID uint64, targetVersion string) string {
	return "plugin/" + strconv.FormatUint(pluginID, 10) + "/" + targetVersion
}

// ── 执行 ──────────────────────────────────────────────────────────────

// scheduleTask 把任务执行排到请求生命周期之外。
//
// 用 `context.WithoutCancel`：handler 返回后 net/http 会取消请求 ctx，
// 但那不代表「这次扫描没被受理」——受理是已经提交的事实，执行必须继续。
// 代价是失去请求级 deadline；后台任务自身的超时应由执行体负责
// （本批执行体只有一次 Claim + 一次 Fail，不涉及长耗时 IO）。
func (s *Service) scheduleTask(ctx context.Context, id uint64) {
	if id == 0 || s.tasks == nil || s.dispatch == nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	s.dispatch(func() { s.executeTask(detached, id) })
}

// executeTask 是升级/扫描的执行体（当前为**显式桩**，见文件头）。
//
// 先认领再失败：未认领就写 failed 会与真实 worker 抢写，而 Claim 的
// 前置状态条件是「同一条任务只有一个执行者」的唯一保证。
//
// 所有错误只记日志、不上抛：这个函数跑在后台协程里，没有调用方可以接收
// error；任务本身的状态机已经由 Claim/Fail 落库，日志是唯一的排障入口。
func (s *Service) executeTask(ctx context.Context, id uint64) {
	if s.tasks == nil {
		return
	}
	if err := s.tasks.Claim(ctx, id); err != nil {
		if errors.Is(err, background.ErrNotPending) {
			// 已被别的执行者领走，或任务已进入终态：跳过，不重复执行。
			return
		}
		slog.ErrorContext(ctx, "plugin.task_claim_failed",
			slog.String("action", "plugin.task_claim_failed"),
			slog.Uint64("task_id", id),
			slog.String("error", err.Error()),
			slog.String("request_id", errs.RequestIDFromContext(ctx)),
		)
		return
	}
	if err := s.tasks.Fail(ctx, id, ErrManifestSourceUndefined); err != nil {
		slog.ErrorContext(ctx, "plugin.task_fail_failed",
			slog.String("action", "plugin.task_fail_failed"),
			slog.Uint64("task_id", id),
			slog.String("error", err.Error()),
			slog.String("request_id", errs.RequestIDFromContext(ctx)),
		)
	}
}
