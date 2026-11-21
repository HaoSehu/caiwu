package settings

// 本文件是「系统设置」的用例层：读分组 / 批量更新 / 写敏感项。
//
// # 三个用例的共同点
//
// 三者都以「一个分组」为操作对象，且都必须先回答「这个分组存在吗」：
//
//   - 已知分组（`model.go` 的 knownGroups）→ 直接放行；
//   - 未知分组但库里有行 → 放行（历史分组，比如插件早期写的自定义组）；
//   - 未知分组且库里没有任何行 → `ErrGroupNotFound`（404）。
//
// 第三条是**写入面的收口**：没有它，任何字符串都能成为一个新的设置分组，
// 设置表会变成一张无 schema 的随便表，而读方永远不知道该读哪些键。
//
// # fail-closed 的三条落点
//
//  1. **仓储与加密器都不得为 nil**：读缺了仓储只能伪造空分组（静默显示
//     「什么都没配」），写缺了加密器就只能明文落库凭据——两者都比启动失败危险；
//  2. **敏感项必须加密**：`UpdateSettings` 收到非空敏感值时 422（不允许
//     绕过加密通道），`UpdateSecret` 只有 `Encrypt` 能力可用（无法回显明文）；
//  3. **空敏感值表示保留旧值**：批量更新里敏感键的空串被**丢弃**而不是写空，
//     否则管理端一次「保存」就会把未改动的密码字段清空。
//
// # 审计
//
// 写入（批量更新 / 敏感项）都记一条审计：谁在什么时候改了哪个分组的什么键。
// 审计的 `Detail` **只记键名，不记值**——设置里混着凭据与业务配置，
// 值一旦进审计表就再也删不掉。审计失败不回滚业务（旁路语义），
// 但必须让调用方看见（返回 error 由服务层决定记日志）。
//
// # 事务边界
//
// 批量更新**在一个事务里**完成：一组设置的键之间可能互相约束（比如
// automation 的周期与时间），只写一半会让服务端读到自相矛盾的配置。
// 加密在事务外完成（纯计算，无 IO），事务内只做 upsert。

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Repository 是设置存储契约，由 cmd/adapter 实现（`platform_settings`）。
type Repository interface {
	// ListByGroup 返回某分组的全部行（按 item_key 升序）。
	//
	// 分组不存在时返回**空切片 + nil**，不是错误：调用方要据「有没有行」
	// 判定未知分组是否成立，把「空」报成错误会让那一步多一个分支。
	ListByGroup(ctx context.Context, group string) ([]Row, error)
	// UpsertGroup 在同一事务内写入一组键值（纯 upsert，不做合并）。
	//
	// 调用方负责决定「写哪些键」：被过滤掉的键（空敏感值、插件接管键）
	// **不得**出现在 values 里。
	UpsertGroup(ctx context.Context, group string, values map[string]string) error
	// UpsertOne 写入单个键值（敏感项专用）。
	UpsertOne(ctx context.Context, group, key, value string) error
}

// SecretCipher 是敏感值的加密能力。
//
// **只有 Encrypt**：本域拿不到解密，就造不出「顺手回显明文」的实现。
// 与 `identity.SecretCipher` 的取舍一致（见 identity/apikey_service.go）。
type SecretCipher interface {
	Encrypt(plaintext string) (string, error)
}

// AuditWriter 是审计写入契约（旁路，不参与业务事务）。
type AuditWriter interface {
	// RecordSettingsChange 写一条设置变更审计。
	//
	// changedKeys 是**键名**清单；调用方保证不含值。
	RecordSettingsChange(ctx context.Context, ev *ChangeAudit) error
}

// ChangeAudit 是一条设置变更审计。
type ChangeAudit struct {
	// ActorID 是管理员 ID（来自 claims，必为正）。
	ActorID uint64
	// Group 是分组键。
	Group string
	// ChangedKeys 是本条请求实际写入的键（已排序，便于比对）。
	ChangedKeys []string
	// Action 是 `settings.update` 或 `settings.secret_update`。
	Action string
	// At 是发生时刻（由服务端时钟给出）。
	At time.Time
}

// 审计动作标识（与旧库 operation log 的 module/action 口径对齐）。
const (
	ActionUpdate       = "settings.update"
	ActionSecretUpdate = "settings.secret_update"
)

// Service 是设置域的用例集。
type Service struct {
	repo   Repository
	cipher SecretCipher
	audit  AuditWriter
	clock  func() time.Time
}

// ServiceDeps 是服务构造依赖。
//
// Audit 允许为 nil：审计通道尚未接线的部署仍应能读写设置（否则整个设置页
// 不可用），但**仓储与加密器不允许**（见文件头 fail-closed）。
type ServiceDeps struct {
	Repo   Repository
	Cipher SecretCipher
	Audit  AuditWriter
	Clock  func() time.Time
}

// NewService 构造用例集；Repo / Cipher 任一为 nil 即拒绝。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"settings: Repository 不能为 nil（否则读只能伪造空分组）")
	}
	if deps.Cipher == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"settings: SecretCipher 不能为 nil（否则敏感项只能明文落库）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: deps.Repo, cipher: deps.Cipher, audit: deps.Audit, clock: clock}, nil
}

// ─────────────────────────────────────────────────────────────
// 读
// ─────────────────────────────────────────────────────────────

// List 返回一个分组的视图。
//
// group 为空时**返回 422**：契约里 `group` 是可选查询参数，但本实现的
// 存储只能按分组读（不给全表导出，理由见 db/queries/platform/settings.sql
// 的文件头：全表导出会让一次调用拉走所有密钥）。与其静默返回空列表，
// 不如明确要求调用方指定分组——前端的设置页本来就是按分组拉取的。
func (s *Service) List(ctx context.Context, rawGroup string) (GroupView, error) {
	group, err := NormalizeGroup(rawGroup)
	if err != nil {
		return GroupView{}, err
	}
	rows, err := s.repo.ListByGroup(ctx, group)
	if err != nil {
		return GroupView{}, fmt.Errorf("settings: 读取分组 %q 失败: %w", group, err)
	}
	if err := s.ensureGroupExists(group, rows); err != nil {
		return GroupView{}, err
	}
	return BuildGroupView(group, rows), nil
}

// ensureGroupExists 判定分组是否成立（见文件头三条口径）。
func (s *Service) ensureGroupExists(group string, rows []Row) error {
	if IsKnownGroup(group) {
		return nil
	}
	if len(rows) > 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrGroupNotFound, group)
}

// ─────────────────────────────────────────────────────────────
// 批量更新
// ─────────────────────────────────────────────────────────────

// UpdateInput 是一次批量更新的输入。
type UpdateInput struct {
	Group  string
	Values map[string]any
	// ActorID 是操作管理员 ID（来自 claims，必为正）。
	ActorID uint64
}

// Update 按分组批量保存设置，返回更新后的分组视图。
//
// 过滤与校验顺序（顺序本身是规则的一部分）：
//
//  1. 分组可写（插件托管的组 409）；
//  2. 分组存在（未知且无行 404）；
//  3. 逐键归一化值（非标量 422）；
//  4. 丢弃空敏感值（保留旧值）、拒绝非空敏感值（必须走 secrets 端点）；
//  5. 丢弃插件接管的键（它们由插件写，管理端覆盖会被下一次插件同步抹掉）；
//  6. 分组级附加校验（automation / log_archive）；
//  7. 事务内 upsert。
//
// 过滤发生在校验**之前**，是为了让「敏感键传空串」不会先触发
// 「值不能为 null」之类的无关错误；拒绝非空敏感值发生在校验之后，
// 保证错误信息指向真正的字段。
func (s *Service) Update(ctx context.Context, in UpdateInput) (GroupView, error) {
	group, err := NormalizeGroup(in.Group)
	if err != nil {
		return GroupView{}, err
	}
	if IsPluginOwnedGroup(group) {
		return GroupView{}, ErrGroupReadOnly
	}
	rows, err := s.repo.ListByGroup(ctx, group)
	if err != nil {
		return GroupView{}, fmt.Errorf("settings: 读取分组 %q 失败: %w", group, err)
	}
	if existsErr := s.ensureGroupExists(group, rows); existsErr != nil {
		return GroupView{}, existsErr
	}

	normalized := make(map[string]string, len(in.Values))
	for rawKey, rawValue := range in.Values {
		key, kerr := NormalizeKey(rawKey)
		if kerr != nil {
			return GroupView{}, kerr
		}
		if IsPluginSettingKey(group, key) {
			// 插件接管的键：静默跳过（不报错）。管理端表单会回传它读到的
			// 全部字段，其中就可能包含插件键；为此报 422 会让整页保存失败。
			continue
		}
		if IsSensitiveKey(key) {
			value, verr := NormalizeValue(rawValue)
			if verr != nil {
				return GroupView{}, verr
			}
			if IsEmptyValue(value) {
				// 空串 = 保留旧值（管理端把未改动的密码字段回传空串）。
				continue
			}
			return GroupView{}, errInvalid("values."+key,
				"敏感配置必须通过 secrets 端点写入（批量接口不接受明文）")
		}
		value, verr := NormalizeValue(rawValue)
		if verr != nil {
			return GroupView{}, verr
		}
		normalized[key] = value
	}

	if vErr := validateGroupValues(group, normalized, mergeCurrent(group, rows)); vErr != nil {
		return GroupView{}, vErr
	}

	if len(normalized) > 0 {
		if uErr := s.repo.UpsertGroup(ctx, group, normalized); uErr != nil {
			return GroupView{}, fmt.Errorf("settings: 保存分组 %q 失败: %w", group, uErr)
		}
		s.recordAudit(ctx, &ChangeAudit{
			ActorID:     in.ActorID,
			Group:       group,
			ChangedKeys: sortedKeys(normalized),
			Action:      ActionUpdate,
			At:          s.clock().UTC(),
		})
	}

	// 回读而不是用入参拼视图：库里的行可能被触发器/并发请求改动过，
	// 回读让响应与「调用方下一次 GET 看到的内容」一致。
	after, err := s.repo.ListByGroup(ctx, group)
	if err != nil {
		return GroupView{}, fmt.Errorf("settings: 回读分组 %q 失败: %w", group, err)
	}
	return BuildGroupView(group, after), nil
}

// ─────────────────────────────────────────────────────────────
// 敏感项
// ─────────────────────────────────────────────────────────────

// SecretInput 是一次敏感项写入的输入。
type SecretInput struct {
	Group   string
	Key     string
	Value   string
	ActorID uint64
}

// UpdateSecret 加密并写入一个敏感项。
//
// 只有这里能把明文变成密文落库。校验顺序：
//
//  1. 键必须是敏感项（否则 404：secrets 端点不是任意键的后门）；
//  2. 值不得为空（空值没有「保留旧值」的语义——想保留就别调用这个端点）；
//  3. 长度上限与契约 maxLength 对齐（4096）；
//  4. 分组存在性（同 Update）；
//  5. 加密（失败即 500，绝不回退明文）；
//  6. 落库。
func (s *Service) UpdateSecret(ctx context.Context, in SecretInput) error {
	group, err := NormalizeGroup(in.Group)
	if err != nil {
		return err
	}
	key, err := NormalizeKey(in.Key)
	if err != nil {
		return err
	}
	if !IsSensitiveKey(key) {
		return fmt.Errorf("%w: %s", ErrSecretKeyNotFound, key)
	}
	if IsEmptyValue(in.Value) {
		return errInvalid("value", "敏感配置值不能为空")
	}
	if len([]rune(in.Value)) > MaxSecretLen {
		return errInvalid("value", fmt.Sprintf("敏感配置值长度最多 %d 个字符", MaxSecretLen))
	}
	if IsPluginOwnedGroup(group) {
		return ErrGroupReadOnly
	}
	rows, err := s.repo.ListByGroup(ctx, group)
	if err != nil {
		return fmt.Errorf("settings: 读取分组 %q 失败: %w", group, err)
	}
	if existsErr := s.ensureGroupExists(group, rows); existsErr != nil {
		return existsErr
	}

	ciphertext, err := s.cipher.Encrypt(in.Value)
	if err != nil {
		return errs.New(errs.CodePLTInternal, "敏感配置加密失败").WithCause(err)
	}
	if IsEmptyValue(ciphertext) {
		// 加密器的实现缺陷：返回空串会让「已配置」变成「未配置」，
		// 且下一次写会覆盖掉真实值。显式失败而不是写空。
		return errs.New(errs.CodePLTInternal, "敏感配置加密结果为空（加密器实现异常）")
	}

	if uErr := s.repo.UpsertOne(ctx, group, key, ciphertext); uErr != nil {
		return fmt.Errorf("settings: 写入敏感配置失败: %w", uErr)
	}
	s.recordAudit(ctx, &ChangeAudit{
		ActorID:     in.ActorID,
		Group:       group,
		ChangedKeys: []string{key},
		Action:      ActionSecretUpdate,
		At:          s.clock().UTC(),
	})
	return nil
}

// ─────────────────────────────────────────────────────────────
// 审计
// ─────────────────────────────────────────────────────────────

// recordAudit 写一条审计；未装配审计时静默跳过，写失败只记日志不阻断业务。
//
// 为什么失败不返回给调用方：审计是旁路（platform/audit 包注释的约定），
// 设置保存成功但审计写失败，回滚设置会让运营看到「保存失败」而实际上
// 值已经生效过——那比缺一条审计更难排查。但也不能完全静默：这里落一条
// error 级日志，运维能看见「审计通道坏了」。
func (s *Service) recordAudit(ctx context.Context, ev *ChangeAudit) {
	if s.audit == nil || ev == nil {
		return
	}
	if aErr := s.audit.RecordSettingsChange(ctx, ev); aErr != nil {
		slog.ErrorContext(ctx, "写入设置变更审计失败",
			slog.String("group", ev.Group),
			slog.String("action", ev.Action),
			slog.String("error", aErr.Error()))
	}
}

// sortedKeys 返回排序后的键名（审计里顺序稳定，便于 diff）。
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
