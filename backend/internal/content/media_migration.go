package content

// 媒体库双向迁移的受理层（adminCreateMediaMigration）。
//
// # 为什么迁移只能「受理」，不能同步做
//
// 迁移要逐文件复制对象、改写 `content_media_files` 的 `disk` / `path` /
// `object_key`，并替换引用该 URL 的正文（旧实现由
// `MediaMigrationService` + 队列 Job 完成）。这些动作耗时与文件数成正比，
// 中途失败还会留下「一部分文件已在新存储、一部分还在旧存储」的中间态。
// 因此契约把它声明成异步任务（202 + `BackgroundTask` 扩展），
// 持久化落在 `platform_background_tasks`（`kind = 'media_migration'`）。
//
// # 执行器未接入时为什么让任务「失败」而不是假装完成
//
// Go 侧没有存储适配器注册表：`content_media_files.disk` 只存标识，
// 真正把字节写进 S3/OSS/COS 的驱动不在本仓（旧系统由插件提供
// storage.put/get/delete）。没有驱动就无法定义「把哪个对象复制到哪里」，
// 任何 `completed` 都是编造的。因此任务照常受理（202、可轮询），
// 随后**认领并立即失败**，把缺口写进 `error` 列——运维读到的是一句
// 能直接行动的话，而不是一个虚伪的完成态。
//
// 这与 logcleanup 域的 `failNotWired` 是同一口径：
//   - 不能留 pending：它会被当成「正在执行」，阻塞后续受理；
//   - 不能假装成功：一个文件都没搬却回 completed，运营会以为迁移完了。
//
// # 去重与 409
//
// 迁移是**全库级**操作（会遍历/改写整张媒体表），同一时刻只允许一个未完成
// 任务。去重键固定为 `media/migration`：第二次提交会复用同一条未完成任务
// （schema 的唯一键只在 pending/running 上生效）。复用到的任务若已被
// 别的请求认领（running），本次调用返回 409——「有迁移正在进行」。
//
// 去重键刻意不带 from/to：两个方向的迁移同时跑会互相改写同一批行的
// `disk`，最终状态取决于时序，无法从数据自证。
//
// # 为什么不校验驱动是否 active
//
// `active` 表达的是「本进程装配了该驱动的读写适配器」，与实际提交的迁移
// 请求是两件事：驱动暂时 inactive 时，受理后交给未来的执行器排队（任务
// 会如实失败并说明原因），比在入口处用 409 拦住更容易排查——入口拒绝
// 不会在任务表里留下任何痕迹。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// 媒体迁移相关的哨兵错误与常量。
var (
	// ErrMediaMigrationInProgress 表示已有未完成的迁移任务（对外 409）。
	ErrMediaMigrationInProgress = errors.New("content: 已有媒体迁移任务正在执行")
	// ErrMediaMigrationExecutorNotWired 是桩执行器写进任务失败原因里的说明。
	//
	// 措辞要能直接回答「为什么失败、下一步做什么」：运维看到它应当明白
	// 不是文件坏了，而是「跨存储执行器」还没接入。
	ErrMediaMigrationExecutorNotWired = errors.New(
		"迁移执行器未接入：Go 侧尚无对象存储读写驱动（storage.put/get/delete），" +
			"无法复制文件与改写 disk/path/object_key；任务参数已记录，接入执行器后可按同一 payload 重放")
)

// mediaMigrationDedupeKey 是迁移任务的固定去重键（见文件头）。
const mediaMigrationDedupeKey = "media/migration"

// 请求/响应里的方向字段名（与 payload JSON 的键逐字一致）。
//
// 抽成常量而不是散落字面量：这三个名字同时出现在校验错误、字段级错误
// 与 payload 结构体标签里，拼错一处会让前端「改了 from_driver 却报
// to_driver 错」。
const (
	fieldFromDriver = "from_driver"
	fieldToDriver   = "to_driver"
)

// mediaStorageDriverCodes 是契约枚举的稳定列表（错误文案用）。
//
// 与 `mediaStorageDriverSpecs` 的顺序**刻意不同**：文案按运维最常用
// 的排列（local 在前，远程按 s3→oss→cos 的普及度），而响应按字母序。
// 两者都由测试钉住（`TestMediaDiskConstantsMatchContract` 与
// `TestStorageDriverCodesMentionEveryDriver`），不会悄悄漂移。
const mediaStorageDriverCodes = "local / s3 / oss / cos"

// mediaMigrationOp 是写进 payload 的 op 值。
//
// 与 logcleanup / database 两个域同口径：一个 kind 将来若被多个子操作共用，
// 没有 op 条件的任务列表会把别的子类型混进来。
const mediaMigrationOp = "media_migration"

// MediaMigrationInput 是一次迁移受理的输入。
type MediaMigrationInput struct {
	// FromDriver 是源存储驱动（必须是契约闭集内的值）。
	FromDriver MediaDisk
	// ToDriver 是目标存储驱动（必须与 FromDriver 不同）。
	ToDriver MediaDisk
	// DryRun 为 true 表示只预演不落盘。
	//
	// 当前执行器未接入，dry_run 不改变结果（两种取值都会失败并写清原因）；
	// 它仍会写进 payload，让将来的执行器无需重新约定参数即可重放。
	DryRun bool
	// ActorID 是发起的管理员 ID（写进任务的 created_by_*，审计必须可追溯）。
	ActorID uint64
}

// MediaMigration 是一次迁移任务的对外视图（契约 `MediaMigration`）。
//
// 显式列出字段而不是内嵌 `background.Task`：域名层不该把平台包的结构体
// 直接透给 HTTP DTO，否则平台包的字段调整会穿透到契约层。
type MediaMigration struct {
	ID              uint64
	Status          background.TaskStatus
	ProgressPercent uint8
	Error           string
	CreatedAt       time.Time
	FinishedAt      *time.Time
	FromDriver      MediaDisk
	ToDriver        MediaDisk
	DryRun          bool
	// MigratedFiles / FailedFiles 来自 result_json。
	//
	// 失败任务没有 result（桩只写 error）：此时它们是 0，含义是「一个文件
	// 都没有搬」——与「未知」不同，本次调用确实什么都没做。
	// 若任务被真实执行器抢先完成，则透出它写入的真实计数（见 decodeMediaMigrationResult）。
	MigratedFiles int64
	FailedFiles   int64
}

// MigrationTaskRunner 是后台任务能力的**消费方接口**（由 `background.Service` 满足）。
//
// 只声明本域用到的四个方法。定义在消费方而不是直接依赖 `*background.Service`：
// 单测可以注入内存替身，不必为了验证「202 + 失败原因」去构造一张真表。
type MigrationTaskRunner interface {
	// Create 创建任务；同 kind + 同去重键的未完成任务已存在时返回既有任务。
	Create(ctx context.Context, kind background.TaskKind, payload any, dedupeKey string, actor background.Actor) (*background.Task, error)
	// Claim 认领任务（pending → running）。返回 background.ErrNotPending
	// 表示已被别的执行者领走或已进入终态。
	Claim(ctx context.Context, id uint64) error
	// Fail 把任务标记为失败并记录原因（实现方负责脱敏与截断）。
	Fail(ctx context.Context, id uint64, cause error) error
	// Get 按 ID 回读任务（受理后返回落库后的真实终态）。
	Get(ctx context.Context, id uint64) (*background.Task, error)
}

// 编译期断言：平台实现漂移必须在这里变红。
var _ MigrationTaskRunner = (*background.Service)(nil)

// MediaMigrationService 是迁移受理的用例层。
type MediaMigrationService struct {
	tasks MigrationTaskRunner
}

// NewMediaMigrationService 构造服务。
//
// **fail-closed**：tasks 为 nil 直接拒绝构造。迁移受理唯一的副作用就是
// 那条任务；没有它，接口只能返回一个「看起来成功了」的空壳。
func NewMediaMigrationService(tasks MigrationTaskRunner) (*MediaMigrationService, error) {
	if tasks == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MigrationTaskRunner 不能为 nil（后台任务能力未注入）")
	}
	return &MediaMigrationService{tasks: tasks}, nil
}

// Start 受理一次媒体迁移，返回落库后的任务（可能是 failed 的终态）。
//
// 顺序（顺序本身是规则）：
//
//  1. 校验驱动与操作人（422 / 500，不建任务）；
//  2. 创建任务（dedupe：同 key 未完成任务复用）；
//  3. 认领：认领不到 → 409（已有迁移在执行）；
//  4. 认领成功 → 桩执行器立即失败并写明原因；
//  5. 回读终态并返回。
func (s *MediaMigrationService) Start(ctx context.Context, in MediaMigrationInput) (*MediaMigration, error) {
	if s == nil || s.tasks == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaMigrationService 未初始化（必须用 NewMediaMigrationService 构造）")
	}
	from, err := normalizeMediaDriver(in.FromDriver, fieldFromDriver)
	if err != nil {
		return nil, err
	}
	to, err := normalizeMediaDriver(in.ToDriver, fieldToDriver)
	if err != nil {
		return nil, err
	}
	if from == to {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"源存储与目标存储相同（%s），无需迁移", string(from)).
			WithFields(errs.FieldError{Field: fieldToDriver, Message: "不能与 from_driver 相同"})
	}
	if in.ActorID == 0 {
		// 走到这里说明装配层漏了身份解析：报 500 而不是 422——422 会让
		// 调用方去改请求参数，而真正要改的是装配代码。
		return nil, errs.New(errs.CodePLTInternal,
			"content: 媒体迁移的发起人 ID 为 0（后台任务的发起方必须可审计）")
	}

	payload := mediaMigrationPayload{
		Op:         mediaMigrationOp,
		FromDriver: string(from),
		ToDriver:   string(to),
		DryRun:     in.DryRun,
	}
	task, err := s.tasks.Create(ctx, background.KindMediaMigration, payload, mediaMigrationDedupeKey,
		background.Actor{Type: background.ActorAdmin, ID: in.ActorID})
	if err != nil {
		return nil, fmt.Errorf("content: 受理媒体迁移失败: %w", err)
	}
	if task == nil || task.ID == 0 {
		return nil, errs.New(errs.CodePLTInternal,
			"content: 后台任务用例集返回了空任务（违约）")
	}

	if claimErr := s.tasks.Claim(ctx, task.ID); claimErr != nil {
		if errors.Is(claimErr, background.ErrNotPending) {
			// 两个 %w：errlint 要求 error 值必须用 %w 而不是 %v。
			// 两个哨兵都用 %w 包住是**刻意的**——HTTP 层按本域哨兵映射 409，
			// 而 ErrNotPending 的语义（「当前不是待执行状态」）对上层同样有用
			// （测试里用它断言状态机分支；将来若有别的消费者想知道
			// 「是别人抢走了还是任务已终态」，也依赖这个链）。
			return nil, fmt.Errorf("%w（任务 %d）: %w", ErrMediaMigrationInProgress, task.ID, claimErr)
		}
		if errors.Is(claimErr, background.ErrTaskNotFound) {
			// 保留哨兵（%w）：HTTP 层据此翻译成 404，与 logcleanup 同口径。
			return nil, fmt.Errorf("content: 媒体迁移任务 %d 在受理后消失: %w", task.ID, claimErr)
		}
		return nil, fmt.Errorf("content: 认领媒体迁移任务 %d 失败: %w", task.ID, claimErr)
	}

	if failErr := s.tasks.Fail(ctx, task.ID, ErrMediaMigrationExecutorNotWired); failErr != nil {
		if !errors.Is(failErr, background.ErrNotRunning) && !errors.Is(failErr, background.ErrTaskNotFound) {
			return nil, fmt.Errorf("content: 把媒体迁移任务 %d 标记为「执行器未接入」失败: %w", task.ID, failErr)
		}
		// 状态已被别的执行者推进：不覆盖，下面回读到的就是真实终态。
	}

	final, err := s.tasks.Get(ctx, task.ID)
	if err != nil {
		if errors.Is(err, background.ErrTaskNotFound) {
			// 同样保留哨兵：受理后任务消失是 404 而不是 500——
			// 「资源不存在」与「服务故障」对客户端的处置完全不同。
			return nil, fmt.Errorf("content: 回读媒体迁移任务 %d 失败（受理后消失）: %w", task.ID, err)
		}
		return nil, fmt.Errorf("content: 回读媒体迁移任务 %d 失败: %w", task.ID, err)
	}
	if final == nil || final.ID == 0 {
		return nil, errs.Newf(errs.CodePLTInternal,
			"content: 回读媒体迁移任务 %d 得到空记录（违约）", task.ID)
	}

	// 结果只在**别的执行器抢先完成**时才存在（本域的桩只会写 failed）。
	// 读到就如实透出：那条任务的迁移数是真实发生的，回 0 等于谎报。
	migrated, failed := decodeMediaMigrationResult(final.Result)
	return newMediaMigration(final, from, to, in.DryRun, migrated, failed), nil
}

// decodeMediaMigrationResult 从 result_json 里取出两个计数字段。
//
// 解析失败一律返回 0/0（**不报错**）：result 是执行器的自由字段，
// 一条历史任务的结果损坏不该让整个受理请求变成 500——任务本身
// （ID/状态/时间）仍然可用，而「未知」在这里与「零」没有可区分的对外形状
// （契约字段是 integer，不是可空）。
func decodeMediaMigrationResult(raw json.RawMessage) (migrated, failed int64) {
	if len(raw) == 0 {
		return 0, 0
	}
	var res struct {
		MigratedFiles int64 `json:"migrated_files"`
		FailedFiles   int64 `json:"failed_files"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return 0, 0
	}
	// 负数只可能来自执行器写错或数据损坏：夹到 0 而不是把它透出成
	// 「负迁移数」——契约的 minimum 是 0，透出负数会让前端渲染出负进度。
	if res.MigratedFiles < 0 {
		res.MigratedFiles = 0
	}
	if res.FailedFiles < 0 {
		res.FailedFiles = 0
	}
	return res.MigratedFiles, res.FailedFiles
}

// newMediaMigration 把任务映射为对外视图。
//
// 源/目标驱动以**本次请求**为准而不是从 payload 反解：复用去重任务时，
// payload 属于第一次提交（可能来自另一个方向的请求），以它为准会让
// 客户端看到「我提交的是 A→B，返回的却是 B→A」。
func newMediaMigration(task *background.Task, from, to MediaDisk, dryRun bool,
	migrated, failed int64) *MediaMigration {
	return &MediaMigration{
		ID:              task.ID,
		Status:          task.Status,
		ProgressPercent: task.ProgressPercent,
		Error:           task.Error,
		CreatedAt:       task.CreatedAt,
		FinishedAt:      task.FinishedAt,
		FromDriver:      from,
		ToDriver:        to,
		DryRun:          dryRun,
		MigratedFiles:   migrated,
		FailedFiles:     failed,
	}
}

// mediaMigrationPayload 是写进 `payload_json` 的结构。
//
// 只放驱动标识与开关：payload 原样落库、运维可直接查询，因此不得包含
// 凭据、桶名之外的连接串或任何 PII。
type mediaMigrationPayload struct {
	Op         string `json:"op"`
	FromDriver string `json:"from_driver"`
	ToDriver   string `json:"to_driver"`
	DryRun     bool   `json:"dry_run"`
}

// normalizeMediaDriver 校验并归一迁移方向里的驱动标识。
//
// 只接受契约枚举内的四个值（local/s3/oss/cos）：`content_media_files.disk`
// 本身允许插件自定义 slug，但**迁移入口**不接受枚举外的值——迁移会改写
// 整库的 disk 列，一个拼错的 slug 会造出一批「指向不存在驱动」的行。
func normalizeMediaDriver(raw MediaDisk, field string) (MediaDisk, error) {
	value := MediaDisk(strings.ToLower(strings.TrimSpace(string(raw))))
	if value == "" {
		return "", errs.Newf(errs.CodePLTValidationFailed, "%s 不能为空", field).
			WithFields(errs.FieldError{Field: field, Message: "不能为空"})
	}
	for i := range mediaStorageDriverSpecs {
		if mediaStorageDriverSpecs[i].Code == value {
			return value, nil
		}
	}
	return "", errs.Newf(errs.CodePLTValidationFailed,
		"%s 不受支持：%q（只允许 %s）", field, string(value), mediaStorageDriverCodes).
		WithFields(errs.FieldError{Field: field, Message: "不支持的存储驱动"})
}
