package catalog

// 发布包写路径（创建 / 发布 / 回滚）——C-CAT-007 的写入侧。
//
// # 为什么与 release.go 分开
//
// `release.go` 是**只读**用例（ListByProduct / GetCurrent），文件头已钉死
// 「发布、审批、回滚这些写路径由发布中心单独实现，不得复用这里的读模型」。
// 本文件就是那个「发布中心」的落点。它不复用只读侧的 `Release` 结构：
// 那个结构刻意不带 manifest 与 checksum（见其注释），而写路径的响应必须
// 回显这两项——运营在点「发布」前要能看到自己发的到底是什么内容。
// 因此这里直接复用管理端明细视图 `ProductReleaseSummary`。
//
// # 三条写路径共同的不变量
//
//  1. **发布包不可变**：本文件没有任何改 manifest 的语句。允许的写只有
//     状态推进（draft → published、published → superseded），那是状态机，
//     不是内容篡改；
//  2. **一个商品最多一个 published**：发布与回滚都在**同一事务**内把其它
//     published 行标 superseded、把目标标 published、并切
//     `catalog_products.active_release_id`。三步必须同事务——只切指针不标
//     旧版本会留下两个 published，读路径 `ReleaseService.GetCurrent` 会因此
//     报 500（那是它的设计意图：把半完成的发布暴露成数据异常，而不是随机挑
//     一个继续服务）；
//  3. **版本号商品维度递增**：由适配器在商品行锁内取 `MAX(version)+1`。
//     先查后加会让并发两次创建撞 `uk_product_version`。
//
// # 状态机的契约投影
//
// 落库状态（draft/reviewing/approved/scheduled/published/offline/superseded）
// 与契约状态（draft/pending_approval/approved/published/rolled_back）的映射
// 只在适配器边界做一次（`ProductReleaseStatusFromDB` / `DBLabels`）。
// 本文件对外**只谈契约状态**，`CanPublish` 是唯一一处「能否发布」的判定。
//
// # 与旧实现的差异（显式记录，不静默改）
//
//   - 旧实现创建草稿的入口是 `ProductReleaseService::snapshotFromProduct`，
//     它从商品当前行**生成** manifest；契约 `adminCreateProductRelease` 收的
//     是调用方给的 `snapshot` 对象。本文件按契约走：manifest 由调用方提供并
//     原样冻结，本域不解析、不改写、不补字段。理由是「不可变快照」的语义要求
//     落库字节与提交字节一致；由服务端重新拼装会让 checksum 失去举证意义。
//   - 旧实现回滚按 `{product}/release-rollbacks` + body `release_id` 寻址；
//     契约是 `{id}/rollback`，`{id}` 即目标发布包本身。本文件按契约走，
//     并保留「目标必须属于一个未删除商品」的校验。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// 发布包写路径的哨兵错误。
//
// 用哨兵而不是直接构造业务码：适配器（`cmd/adapter`）只依赖本包的模型与
// 哨兵就能表达「状态不允许」「目标不存在」，不必 import `platform/errs`；
// 业务码的翻译集中在本文件的 `classifyReleaseWriteError` 一处。
var (
	// ErrReleaseRecordNotFound 表示发布包不存在。
	//
	// 与只读侧的 `ErrReleaseNotFound`（商品没有当前发布包）区分开：
	// 那个是「商品存在但没有生效版本」的正常状态，这个是「按 ID 找不到这一行」，
	// 对外是 404。两个合用一个名字会让调用方在 404 与「引导去发布」之间无法分支。
	ErrReleaseRecordNotFound = errors.New("catalog: 发布包不存在")
	// ErrReleaseProductNotFound 表示发布包指向的商品不存在或已软删。
	ErrReleaseProductNotFound = errors.New("catalog: 发布包所属商品不存在或已删除")
	// ErrReleaseNotPublishable 表示当前状态不允许发布。
	ErrReleaseNotPublishable = errors.New("catalog: 只有已审批的发布包可以发布")
	// ErrReleaseNotRollbackable 表示当前状态不允许回滚。
	//
	// 回滚是**第二条上行通道**：它不要求目标处于 approved，直接把它切成
	// 线上生效版本。若只给 publish 设门禁而不管 rollback，一条 draft
	// 快照就能绕开审批直接上线（见 CanRollback 的说明）。
	ErrReleaseNotRollbackable = errors.New("catalog: 只有曾经生效过的发布包可以回滚")
	// ErrReleaseAlreadyCurrent 表示目标版本已是商品当前生效版本。
	ErrReleaseAlreadyCurrent = errors.New("catalog: 目标版本已是当前生效版本")
	// ErrReleaseVersionConflict 表示同一商品的版本号冲突（并发创建）。
	ErrReleaseVersionConflict = errors.New("catalog: 发布包版本号冲突")
)

// 发布包写路径的长度上限，与列宽一致。
const (
	// releaseNoteMaxLen 是 `catalog_product_releases.reason VARCHAR(255)` 的
	// 应用层上限。契约 `note` 声明 maxLength 500，但列只有 255；
	// 按列宽收紧而不是按契约放宽——放宽会让 256..500 字符的备注在 SQL 层以
	// 1406 变成 500，而运营看到的是「服务器错误」。
	releaseNoteMaxLen = 255
	// releaseRollbackReasonMinLen 是回滚原因的最小长度（契约 minLength 5）。
	//
	// 不放松：回滚是不可逆的线上动作，「改了」「回滚」这类原因在事后审计里
	// 与空备注等价。最小 5 个字符逼调用方写清楚为什么。
	releaseRollbackReasonMinLen = 5
	// releaseSnapshotMaxBytes 是 manifest 体积上限（256 KiB）。
	//
	// 快照是「类型、模板、价格、配置、购买限制、能力」的冻结集合，正常在
	// 数 KB 量级。设上限是为了让畸形请求在进入 JSON 列前失败：MySQL 的
	// JSON 列本身可到 1 GiB，一份超大 manifest 会被完整写进发布包历史，
	// 之后每次列表查询都把它读出来。
	releaseSnapshotMaxBytes = 256 << 10
)

// RolloutStrategy 是灰度策略在 **API 契约**里的取值。
//
// 与落库 `marketing_release_rollouts.scope_type`（all/user/segment/percent）
// 不是一一对应：契约的 percentage 对应 percent、whitelist 对应 user，
// 而 segment（按客户分群）在契约里没有暴露——分群值只能由运营在后台配置，
// 让 API 直接传分群字符串会把营销域的内部编码泄漏成公共参数。
type RolloutStrategy string

const (
	// RolloutAll 全量生效（scope_type=all，percentage=100）。
	RolloutAll RolloutStrategy = "all"
	// RolloutPercentage 按稳定哈希百分比灰度（scope_type=percent）。
	RolloutPercentage RolloutStrategy = "percentage"
	// RolloutWhitelist 白名单用户（scope_type=user）。
	RolloutWhitelist RolloutStrategy = "whitelist"
)

// Valid 报告策略是否落在契约闭集内。
func (s RolloutStrategy) Valid() bool {
	switch s {
	case RolloutAll, RolloutPercentage, RolloutWhitelist:
		return true
	default:
		return false
	}
}

// DBScopeType 返回该策略对应的落库 scope_type。
//
// 未知策略返回空串而不是兜底成 all：兜底成 all 会让一次「想灰度 5%」的
// 发布变成全量，而调用方在响应里看到的仍是「成功」。
func (s RolloutStrategy) DBScopeType() string {
	switch s {
	case RolloutAll:
		return "all"
	case RolloutPercentage:
		return "percent"
	case RolloutWhitelist:
		return "user"
	default:
		return ""
	}
}

// ReleaseRollout 是灰度配置的领域表示（已归一化）。
type ReleaseRollout struct {
	// Strategy 必填，落在 RolloutStrategy 闭集内。
	Strategy RolloutStrategy
	// Percentage 是百分比 0..100。
	//
	// 恒有值：all 与 whitelist 在归一化时被写成 100，落库列
	// `percentage TINYINT UNSIGNED NOT NULL DEFAULT 100` 不接受 NULL。
	Percentage uint8
	// WhitelistUserIDs 仅 Strategy=whitelist 时非空。
	WhitelistUserIDs []uint64
}

// ReleaseCreateInput 是创建发布包的输入。
type ReleaseCreateInput struct {
	// ProductID 必填，必须是未软删商品。
	ProductID uint64
	// Snapshot 必填，是**非空 JSON 对象**的原文。
	//
	// 本域不解析其内部形状（形状归购买页与开通流程所有），只保证：
	//   - 是合法 JSON；
	//   - 顶层是对象（数组/标量无法表达「配置快照」）；
	//   - 至少有一个键（`{}` 等于一份没有内容的版本，发布出去等于把商品
	//     清空，而运营在界面上只会看到「发布成功」）。
	Snapshot json.RawMessage
	// Note 是可选的变更说明，落库到 `reason` 列。
	Note string
}

// ReleasePublishInput 是发布请求的输入。
type ReleasePublishInput struct {
	// Rollout 可选；nil 表示不配置灰度（契约里 requestBody 整体可选）。
	Rollout *ReleaseRollout
}

// ReleaseWriter 是发布包写路径的持久化契约。
//
// 每个方法都是**一个事务**，语义要求写进接口而不是留给调用方记住：
//   - 发布包不存在返回 `ErrReleaseRecordNotFound`；
//   - 发布包指向的商品不存在/已软删返回 `ErrReleaseProductNotFound`；
//   - 状态不允许发布返回 `ErrReleaseNotPublishable`；
//   - 目标已是当前生效版本返回 `ErrReleaseAlreadyCurrent`；
//   - 并发创建撞唯一键返回 `ErrReleaseVersionConflict`；
//   - 其余失败原样返回（带内部原因），由 HTTP 层归一成 500。
type ReleaseWriter interface {
	// CreateDraft 追加一条 draft 发布包并回读完整行。
	CreateDraft(ctx context.Context, actorID uint64, in ReleaseCreateInput) (*ProductReleaseSummary, error)
	// Publish 把已审批的发布包切为生效版本。
	//
	// 事务内完成：行锁读发布包 → 行锁读商品 → 目标标 published →
	// 其它 published 标 superseded → 切 active_release_id →
	// 替换灰度规则 → 追加发布事件。
	Publish(ctx context.Context, actorID uint64, releaseID uint64, in ReleasePublishInput) (*ProductReleaseSummary, error)
	// Rollback 把指定历史版本重新切为生效版本。
	//
	// 事务步骤与 Publish 相同，但不要求目标当前处于 approved：
	// 回滚的目的就是复活一个已 superseded/offline 的版本。**仍然要求
	// 它曾经生效过**（`CanRollback`），否则 draft 会经此绕过审批上线。
	// 状态不允许时返回 `ErrReleaseNotRollbackable`。
	Rollback(ctx context.Context, actorID uint64, releaseID uint64, reason string) (*ProductReleaseSummary, error)
}

// ReleaseWriteService 是发布包写路径的用例层。
type ReleaseWriteService struct {
	repo ReleaseWriter
}

// NewReleaseWriteService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造，而不是等第一次调用才 panic。
// 漏注入属于装配错误，必须在 `cmd/` 启动阶段暴露。
func NewReleaseWriteService(repo ReleaseWriter) (*ReleaseWriteService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: ReleaseWriter 不能为 nil（服务装配缺失）")
	}
	return &ReleaseWriteService{repo: repo}, nil
}

// CanPublish 报告发布包在当前状态下能否发布。
//
// 契约口径：`approved` 覆盖落库的 approved + scheduled（见 `DBLabels`），
// draft / pending_approval / published / rolled_back 都不能再发布：
//   - draft 从未进入审批队列；
//   - pending_approval 尚未决策；
//   - published 已经是生效版本（重复发布会把 published_at 刷新成「今天」，
//     让审计分不清它到底是什么时候上线的）；
//   - rolled_back 已经被替代或下线，重新激活应走回滚而不是发布。
func CanPublish(status ProductReleaseStatus) bool {
	return status == ReleaseStatusApproved
}

// CanRollback 报告发布包在当前状态下能否作为回滚目标。
//
// 为什么回滚也要门禁：`Publish` 要求目标处于 approved，而 `Rollback` 刻意
// 不要求——它的用途是「复活一个已下线/被替代的历史版本」。这条豁免一旦
// 不加限制，就成了绕过审批的第二条上行通道：把一条**从未审批过的 draft**
// 交给 `POST .../rollback`，它会被直接标 published 并切成
// `catalog_products.active_release_id`，线上立刻按一份没过审的配置售卖。
//
// 判定口径：「曾经生效过」= 契约状态为 published（当前生效）或
// rolled_back（落库 superseded/offline，即曾经生效后被取代/下线）。
//
//   - draft / pending_approval：从未生效，不得回滚（应走审批 → 发布）；
//   - approved：是「待发布的新版本」，正确路径是 publish——那条路径能配灰度，
//     且会写 published 事件。用回滚把它推上线会得到一条
//     `rolled_back` 事件，让审计误以为这是次事故恢复；
//   - published：当前生效版本，允许进入（重复切同一版本由
//     `ErrReleaseAlreadyCurrent` 拦在 UPDATE 之前，不刷新 published_at）；
//   - rolled_back：回滚的唯一正当目标。
func CanRollback(status ProductReleaseStatus) bool {
	return status == ReleaseStatusPublished || status == ReleaseStatusRolledBack
}

// Create 创建草稿发布包。
func (s *ReleaseWriteService) Create(ctx context.Context, actorID uint64, in ReleaseCreateInput) (*ProductReleaseSummary, error) {
	normalized, err := normalizeReleaseCreateInput(in)
	if err != nil {
		return nil, err
	}
	rel, err := s.repo.CreateDraft(ctx, actorID, normalized)
	if err != nil {
		return nil, classifyReleaseWriteError(err)
	}
	if rel == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 创建发布包后未返回发布包行（适配器实现缺陷）")
	}
	return rel, nil
}

// Publish 发布一个已审批的版本。
func (s *ReleaseWriteService) Publish(ctx context.Context, actorID, releaseID uint64, in ReleasePublishInput) (*ProductReleaseSummary, error) {
	if err := validateReleaseID(releaseID); err != nil {
		return nil, err
	}
	rollout, err := normalizeReleaseRollout(in.Rollout)
	if err != nil {
		return nil, err
	}
	rel, err := s.repo.Publish(ctx, actorID, releaseID, ReleasePublishInput{Rollout: rollout})
	if err != nil {
		return nil, classifyReleaseWriteError(err)
	}
	if rel == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 发布后未返回发布包行（适配器实现缺陷）")
	}
	return rel, nil
}

// Rollback 把指定版本重新切为生效版本。
func (s *ReleaseWriteService) Rollback(ctx context.Context, actorID, releaseID uint64, reason string) (*ProductReleaseSummary, error) {
	if err := validateReleaseID(releaseID); err != nil {
		return nil, err
	}
	normalizedReason, err := normalizeRollbackReason(reason)
	if err != nil {
		return nil, err
	}
	rel, err := s.repo.Rollback(ctx, actorID, releaseID, normalizedReason)
	if err != nil {
		return nil, classifyReleaseWriteError(err)
	}
	if rel == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: 回滚后未返回发布包行（适配器实现缺陷）")
	}
	return rel, nil
}

// validateReleaseID 校验发布包 ID。
func validateReleaseID(id uint64) error {
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "发布包 ID 不能为 0").
			WithFields(errs.FieldError{Field: pathParamID, Message: "必须是正整数"})
	}
	return nil
}

// normalizeReleaseCreateInput 归一并校验创建输入。
//
// 归一化只做无损的事（去首尾空白）；其余一律显式拒绝，不猜。
func normalizeReleaseCreateInput(in ReleaseCreateInput) (ReleaseCreateInput, error) {
	if err := validateProductID(in.ProductID); err != nil {
		return in, err
	}
	snapshot, err := normalizeReleaseSnapshot(in.Snapshot)
	if err != nil {
		return in, err
	}
	in.Snapshot = snapshot

	note := strings.TrimSpace(in.Note)
	if len([]rune(note)) > releaseNoteMaxLen {
		return in, errs.Newf(errs.CodePLTValidationFailed,
			"note 不得超过 %d 个字符（当前 %d）", releaseNoteMaxLen, len([]rune(note))).
			WithFields(errs.FieldError{Field: "note", Message: "超过长度上限"})
	}
	in.Note = note
	return in, nil
}

// normalizeReleaseSnapshot 校验 manifest 原文。
//
// 三个条件缺一不可，理由见 `ReleaseCreateInput.Snapshot` 的注释。
// 返回的字节序列**原样保留**（不重新编码）：checksum 必须覆盖调用方提交的
// 那一串字节，重编码会改变键序与数字格式，让「审批时校验过的内容」与
// 「实际落库的内容」无法比对。
func normalizeReleaseSnapshot(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "snapshot 必填（不可变配置快照）").
			WithFields(errs.FieldError{Field: "snapshot", Message: "必填"})
	}
	if len(raw) > releaseSnapshotMaxBytes {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"snapshot 体积超过上限（%d 字节）", releaseSnapshotMaxBytes).
			WithFields(errs.FieldError{Field: "snapshot", Message: "体积超过上限"})
	}
	if !json.Valid(raw) {
		return nil, errs.New(errs.CodePLTValidationFailed, "snapshot 不是合法 JSON").
			WithFields(errs.FieldError{Field: "snapshot", Message: "必须是合法 JSON"})
	}
	// 顶层必须是**非空对象**：`[]` / `"x"` / `null` 无法表达配置快照，
	// `{}` 等于一份空版本（发布出去就是把商品清空）。
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"snapshot 必须是 JSON 对象（不接受数组、标量或 null）").
			WithFields(errs.FieldError{Field: "snapshot", Message: "必须是 JSON 对象"}).
			WithCause(err)
	}
	if len(fields) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"snapshot 不能是空对象：没有内容的发布包会把商品配置冻结成空").
			WithFields(errs.FieldError{Field: "snapshot", Message: "不能为空对象"})
	}
	// 原样返回**调用方提交的字节**（不是 json.Marshal(fields) 的结果）。
	return raw, nil
}

// normalizeReleaseRollout 归一化并校验灰度配置。
//
// nil 输入返回 nil（不配置灰度 = 落库时全量 all/100）。
func normalizeReleaseRollout(in *ReleaseRollout) (*ReleaseRollout, error) {
	if in == nil {
		return nil, nil
	}
	strategy := RolloutStrategy(strings.TrimSpace(string(in.Strategy)))
	if strategy == "" {
		// 空串按 all 处理：契约里 strategy 可选，缺省语义就是「全量」。
		strategy = RolloutAll
	}
	if !strategy.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"rollout.strategy 非法：%q（只允许 all / percentage / whitelist）", string(in.Strategy)).
			WithFields(errs.FieldError{Field: "rollout.strategy", Message: "只允许 all / percentage / whitelist"})
	}

	switch strategy {
	case RolloutPercentage:
		if in.Percentage > 100 {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"rollout.percentage 必须在 0..100 之间（当前 %d）", in.Percentage).
				WithFields(errs.FieldError{Field: "rollout.percentage", Message: "必须在 0..100 之间"})
		}
		if len(in.WhitelistUserIDs) > 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"rollout.strategy=percentage 时不得同时给出 whitelist_user_ids（会被静默忽略）").
				WithFields(errs.FieldError{Field: "rollout.whitelist_user_ids", Message: "与 percentage 互斥"})
		}
		return &ReleaseRollout{Strategy: strategy, Percentage: in.Percentage}, nil

	case RolloutWhitelist:
		ids, err := normalizeWhitelist(in.WhitelistUserIDs)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"rollout.strategy=whitelist 时 whitelist_user_ids 不能为空").
				WithFields(errs.FieldError{Field: "rollout.whitelist_user_ids", Message: "不能为空"})
		}
		return &ReleaseRollout{Strategy: strategy, Percentage: 100, WhitelistUserIDs: ids}, nil

	default: // RolloutAll
		if len(in.WhitelistUserIDs) > 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"rollout.strategy=all 时不得同时给出 whitelist_user_ids（会被静默忽略）").
				WithFields(errs.FieldError{Field: "rollout.whitelist_user_ids", Message: "与 all 互斥"})
		}
		return &ReleaseRollout{Strategy: RolloutAll, Percentage: 100}, nil
	}
}

// normalizeWhitelist 去重并校验白名单用户 ID。
//
// 去重是必要的：名单最终落进 JSON 数组并参与 `in_array` 判定，重复 ID
// 不会改变命中结果，但会让「白名单里到底有几个人」这类统计失真。
func normalizeWhitelist(ids []uint64) ([]uint64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	seen := make(map[uint64]struct{}, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"rollout.whitelist_user_ids 含非法值 0").
				WithFields(errs.FieldError{Field: "rollout.whitelist_user_ids", Message: "含非法值 0"})
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// normalizeRollbackReason 校验回滚原因。
func normalizeRollbackReason(reason string) (string, error) {
	trimmed := strings.TrimSpace(reason)
	length := len([]rune(trimmed))
	if length < releaseRollbackReasonMinLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"reason 至少 %d 个字符（回滚是不可逆的线上动作，必须留下可审计的原因）",
			releaseRollbackReasonMinLen).
			WithFields(errs.FieldError{Field: "reason", Message: "长度不足"})
	}
	if length > releaseNoteMaxLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"reason 不得超过 %d 个字符（当前 %d）", releaseNoteMaxLen, length).
			WithFields(errs.FieldError{Field: "reason", Message: "超过长度上限"})
	}
	return trimmed, nil
}

// classifyReleaseWriteError 把哨兵错误翻译成对外业务码。
//
// # 关于 409 复用 IDN_CONFLICT
//
// 「当前状态不允许发布」「目标已是当前版本」在语义上是 409 Conflict，
// 而本批的文件边界不允许改 `internal/platform/errs`（没有 CAT 域的冲突码）。
// 复用 `CodeIDNConflict`（标题「当前状态不允许该操作」）而不是退回 422：
// 422 会让客户端以为是自己参数错、改一改就能成功，而实际需要的是运营先
// 把版本提交审批或换一个目标版本。与 `internal/services/model.go` 的
// `errStateConflict` 同一先例；协调者补 `CAT_RELEASE_STATE_CONFLICT` 后
// 只需改这一处。已登记进 coordinatorTodo。
func classifyReleaseWriteError(err error) error {
	switch {
	case errors.Is(err, ErrReleaseRecordNotFound):
		return errs.New(errs.CodePLTNotFound, "发布包不存在")
	case errors.Is(err, ErrReleaseProductNotFound):
		return errs.New(errs.CodeCATProductNotFound, "发布包所属商品不存在或已删除")
	case errors.Is(err, ErrReleaseNotPublishable):
		return errs.New(errs.CodeIDNConflict,
			"只有已审批的发布包可以发布；请先把该版本提交审批并等待通过")
	case errors.Is(err, ErrReleaseNotRollbackable):
		return errs.New(errs.CodeIDNConflict,
			"只有曾经生效过的发布包可以回滚；草稿与待审版本请先走审批与发布")
	case errors.Is(err, ErrReleaseAlreadyCurrent):
		return errs.New(errs.CodeIDNConflict,
			"目标版本已是商品当前生效版本，无需重复操作")
	case errors.Is(err, ErrReleaseVersionConflict):
		return errs.New(errs.CodeIDNConflict,
			"同一商品已存在相同版本号（并发创建），请重试")
	case errors.Is(err, ErrProductNotFound):
		return errs.New(errs.CodeCATProductNotFound, "商品不存在或已删除")
	default:
		// 未识别的错误一律 500：连接断开/死锁/磁盘满若被翻成 4xx，
		// 客户端会以为是参数错而无脑重试，监控也看不到 5xx。
		return errs.Newf(errs.CodePLTInternal, "发布包写路径失败（内部错误，已记录原因）").
			WithCause(err)
	}
}
