// verification_admin.go —— 管理端实名记录（verifications）的领域服务。
//
// # 三个端点与它们的旧实现
//
//	GET  /admin/verifications                      列表（PII 脱敏）
//	GET  /admin/verifications/{user_id}            详情（原始证件号永不返回）
//	POST /admin/verifications/{user_id}/unbindings 解绑（写审计）
//
// 对照 `old_backend/app/Http/Controllers/Admin/V2/VerificationController.php`
// 与 `old_backend/app/Services/Auth/VerificationService::unbind`。
//
// # 为什么与 admin_ops.go 的 `adminListIdentityVerifications` 并存
//
// 那是新契约里 `GET /admin/identity/verifications` 的实现（路径带 `identity`
// 段）；本文件的列表是旧路径 `GET /admin/verifications` 的等价物。两者语义
// 相同、数据源相同（`identity_users`），因此**复用同一个只读投影**
// `VerificationDirectory`，只是本文件在输出前额外做一次姓名脱敏（见
// verification_admin_http.go 的说明）。
//
// # 证件号为什么永远拿不到明文
//
// `identity_users.id_card_encrypted` 是**密文**，平台层没有任何解密设施
// （无 KMS、无 LegacyEncrypted 迁移实现）。有两条看似可行的替代路径，
// 都被明确拒绝：
//
//  1. **回显密文**——密文形似 Base64，前端会当身份证号展示，既不报错也不为空，
//     是最典型的「看起来能用、实际把密文泄给所有人」；
//  2. **从密文推导掩码**——那仍然泄露密文前缀。
//
// 真正可用的脱敏来源是 `identity_verification_sessions.id_number_masked`：
// 会话在提交时就算好了「前 4 后 4」，且明文从未落库。因此详情页的
// `id_card_masked` 取**最近一次会话**的掩码；从未发起过会话的老用户为 null。
//
// # 解绑为什么写入「未认证」而不是「已解绑」
//
// 旧库 `User::VERIFICATION_STATUS_UNBOUND = 5` 表示已解绑，但新库
// `identity_users.verification_status` 的 CHECK 闭集是 **0..3**
// （见 db/migrations/000014_identity.up.sql 的 ck_user_verification_status），
// 没有 5。在数据层「解绑」只能表达为「回到 0 + 写入解绑说明」，
// 解绑原因落在 `verification_message`，管理员据此仍能回溯发生了什么。
//
// 同时必须清空 `verification_certify_id` 与 `verified_at`：
//   - 残留的渠道会话 ID 会让一条迟到的认证回调把状态写回「已认证」；
//   - 残留的 `verified_at` 会让报表把已解绑的用户继续算成已认证。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 解绑原因的字段上下限（对齐 openapi `adminUnbindVerification`
// 请求体的 `minLength: 10 / maxLength: 500`）。
//
// 下限 10 不是形式主义：解绑会清掉用户的实名状态，连带影响提现等能力，
// 「原因」是事后唯一能回答「为什么解绑」的依据；一个字的理由等于没有理由。
// 按 rune 计数——中文原因按字符算，否则 12 个汉字就会被误拒。
const (
	minVerificationUnbindReasonRunes = 10
	maxVerificationUnbindReasonRunes = 500
)

// 解绑相关的领域哨兵。
//
// 两个哨兵都**不**直接对外：服务层把它们包成 `IDN_CONFLICT`(409) 的
// `*errs.Error`（detail 里带当前状态或并发提示），HTTP 层只负责把 errs.Error
// 原样写成 problem+json。哨兵保留是为了让服务层测试能用 errors.Is 精确断言
// 「到底是状态不对，还是 CAS 输了」——这两个原因的动作建议完全不同。
var (
	// ErrVerificationUnbindNotVerified 会员当前不是「已认证」，不能解绑。
	//
	// 与「会员不存在」分开：前者是 409（状态冲突，参数本身没错），
	// 后者是 404。混用会让运营无法区分「ID 写错了」与「这人没实名」。
	ErrVerificationUnbindNotVerified = errors.New("identity: 会员未通过实名认证，无法解绑")
	// ErrVerificationUnbindConflict 解绑时状态已被并发修改（CAS 0 行）。
	ErrVerificationUnbindConflict = errors.New("identity: 实名状态已被并发修改，解绑未生效")
)

// VerificationAdminRepository 是管理端解绑的持久化契约。
//
// 只有一个方法，且**必须是 CAS**：以 `verification_status = from` 为条件。
// 「先读后无条件 UPDATE」会在并发下把一条刚通过的回调结果覆盖掉，
// 表现为「用户明明刚认证成功，却被解绑」——而这在日志里完全看不出来。
type VerificationAdminRepository interface {
	// UnbindVerification 把实名状态 CAS 推进到「未认证」，并清空渠道会话 ID
	// 与认证时间。返回受影响行数（0 = 状态已变）。
	UnbindVerification(ctx context.Context, userID uint64, from VerificationStatus,
		message string, at time.Time) (int64, error)
}

// VerificationAdminService 是管理端实名记录的用例层。
//
// 依赖全部非 nil（fail-closed）：缺 users 无法判断会员是否存在，
// 缺 sessions 无法给出证件号掩码（会静默退化成「从未认证」），
// 缺 repo 则解绑根本没有写路径。
type VerificationAdminService struct {
	users    VerificationUserReader
	sessions VerificationSessionRepository
	repo     VerificationAdminRepository
	// now 可在测试中替换；生产由构造函数设为 time.Now。
	now func() time.Time
}

// VerificationAdminDetail 是「某会员实名详情」的领域视图。
//
// Session 为 nil 表示从未发起过认证会话（老用户 / ETL 未回填），
// 此时掩码字段全部为空——**不是错误**，而是数据事实。
type VerificationAdminDetail struct {
	User    *User
	Session *VerificationSession
}

// VerificationUnbindResult 是一次解绑的结果（供审计与日志使用）。
type VerificationUnbindResult struct {
	UserID uint64
	// RealNameMasked 是脱敏姓名，用于审计说明；**不含明文**。
	RealNameMasked string
	UnboundAt      time.Time
	Reason         string
}

// NewVerificationAdminService 构造管理端实名服务；任一依赖为 nil 即拒绝。
func NewVerificationAdminService(users VerificationUserReader,
	sessions VerificationSessionRepository,
	repo VerificationAdminRepository) (*VerificationAdminService, error) {
	switch {
	case users == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationUserReader 不能为 nil（否则无法判断会员是否存在）")
	case sessions == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationSessionRepository 不能为 nil（否则详情缺少证件掩码）")
	case repo == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminRepository 不能为 nil（否则解绑无写路径）")
	}
	return &VerificationAdminService{users: users, sessions: sessions, repo: repo, now: time.Now}, nil
}

// ready 是零值守卫：漏调构造函数时返回内部错误而不是空指针 panic。
func (s *VerificationAdminService) ready() error {
	if s == nil || s.users == nil || s.sessions == nil || s.repo == nil || s.now == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: VerificationAdminService 未初始化（必须用 NewVerificationAdminService 构造）")
	}
	return nil
}

// Detail 返回某会员的实名详情。
//
// 读取顺序固定为「会员 → 最近会话」：
//   - 会员不存在 / 已软删 → 404（`PLT_NOT_FOUND`）；
//   - 会话查询失败**必须冒泡**成 5xx——静默当成「没有会话」会让管理员
//     以为这个用户从未实名，从而做出错误的处置判断（例如误判为恶意注册）。
func (s *VerificationAdminService) Detail(ctx context.Context, userID uint64) (*VerificationAdminDetail, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	user, err := s.loadUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	latest, err := s.sessions.LatestByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("identity: 查询最近认证会话失败: %w", err)
	}
	return &VerificationAdminDetail{User: user, Session: latest}, nil
}

// Unbind 解绑某会员的实名认证。
//
// 语义（与旧库 `VerificationService::unbind` 对齐）：
//   - 只有「已认证」可以解绑，其余状态返回 409（旧库是 422 业务异常）；
//   - 解绑原因**必填且至少 10 字**；
//   - 解绑后状态回落到「未认证」，原因写进 `verification_message`；
//   - 已收费的认证**不自动退款**：费用对应已发生的渠道调用，退款走财务流程。
//
// 并发：以 `verification_status = verified` 为 CAS 条件。0 行有两种可能——
// 另一次解绑抢先，或一条渠道回调把状态改了——两者都应让调用方刷新后重试，
// 因此统一返回 409。
func (s *VerificationAdminService) Unbind(ctx context.Context, userID uint64,
	reason string) (*VerificationUnbindResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	msg, err := normalizeUnbindReason(reason)
	if err != nil {
		return nil, err
	}

	user, err := s.loadUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.VerificationStatus != VerificationVerified {
		return nil, errs.Newf(errs.CodeIDNConflict,
			"该会员未通过实名认证（当前状态 %q），无法解绑", verificationStatusParam(user.VerificationStatus)).
			WithCause(ErrVerificationUnbindNotVerified)
	}

	at := s.now().UTC()
	// 入库口径与契约口径不同：契约允许 10..500 字，而
	// `identity_users.verification_message` 是 VARCHAR(255)。直接把 300 字的
	// 原因写进去，MySQL 严格模式抛 1406，一次合法的解绑变成 500。
	// 因此存储侧收敛到列宽（末位用 `…` 标记被截断），**审计保留完整原因**。
	rows, err := s.repo.UnbindVerification(ctx, userID, VerificationVerified,
		verificationMessageForStorage(msg), at)
	if err != nil {
		return nil, fmt.Errorf("identity: 解绑实名失败: %w", err)
	}
	if rows == 0 {
		// CAS 失败是**正常并发结果**，不是系统故障：客户端刷新后重新判断即可。
		return nil, errs.New(errs.CodeIDNConflict,
			"实名状态已被并发修改，请刷新后重试").WithCause(ErrVerificationUnbindConflict)
	}
	return &VerificationUnbindResult{
		UserID:         userID,
		RealNameMasked: MaskRealName(user.RealName),
		UnboundAt:      at,
		Reason:         msg,
	}, nil
}

// loadUser 读取会员并做「存在 / 未软删」检查。
func (s *VerificationAdminService) loadUser(ctx context.Context, userID uint64) (*User, error) {
	user, err := s.users.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if user.IsDeleted() {
		return nil, errs.New(errs.CodePLTNotFound, "会员不存在")
	}
	return user, nil
}

// normalizeUnbindReason 去空白并校验长度（rune 计数）。
//
// 不在这里做「内容审核」：原因是一段自由文本，只约束长度与「非空」。
// 长度用 rune：中文原因按字符计，否则 12 个汉字就会被误拒。
func normalizeUnbindReason(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	if n := utf8.RuneCountInString(reason); n < minVerificationUnbindReasonRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"解绑原因至少 %d 个字符（当前 %d）", minVerificationUnbindReasonRunes, n).
			WithFields(errs.FieldError{Field: "reason", Message: "长度不足"})
	} else if n > maxVerificationUnbindReasonRunes {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"解绑原因超长（上限 %d）", maxVerificationUnbindReasonRunes).
			WithFields(errs.FieldError{Field: "reason", Message: "长度超出上限"})
	}
	return reason, nil
}

// verificationMessageForStorage 把解绑原因收敛到
// `identity_users.verification_message` 的列宽（VARCHAR(255)）。
//
// 为什么不在校验层直接拒到 255：openapi `adminUnbindVerification` 的
// `reason` 上限是 500，拒收 256..500 字会让契约合法请求得到 422。
// 超长时保留前 254 字并追加 `…`，明确告诉读库的人「这里被截断过」，
// 而不是悄悄少一截；完整原因仍进审计（description 是 TEXT）。
func verificationMessageForStorage(reason string) string {
	if utf8.RuneCountInString(reason) <= maxVerificationMessage {
		return reason
	}
	return truncRunes(reason, maxVerificationMessage-1) + "…"
}

// maskAdminDisplayName 按旧库 `AdminPrivacy::displayName` 的口径脱敏展示名。
//
// 展示名是会员自填字段，实际大量用户直接填真实姓名、邮箱或手机号。旧库在
// 管理端列表/详情里对「展示名 == 实名 / 邮箱 / 手机号」的情况套用对应字段的
// 掩码；不套用等于让列表页比实名详情页更宽松——本文件声明的 PII 口径就形同虚设。
//
// # 为什么还要做「形态识别」
//
// 列表投影只取 `phone_masked`，拿不到邮箱/手机号原值（`VerificationSummary`
// 有意不含这两列）。只靠「等值比较」会让「展示名本身就是手机号」的会员在
// 列表页原样漏出。因此这里再做一层**形态**判定：整串是手机号 / 邮箱就按对应
// 掩码处理，与等值判定共用同一套掩码函数，不会出现两种泄露强度。
//
// email / phone 为 nil 表示调用侧没有该列（列表），此时仅依赖形态判定。
func maskAdminDisplayName(displayName string, realName string, email, phone *string) string {
	name := strings.TrimSpace(displayName)
	if name == "" {
		return displayName
	}
	if realName != "" && name == strings.TrimSpace(realName) {
		return MaskRealName(name)
	}
	if email != nil && *email != "" && name == strings.TrimSpace(*email) {
		return maskEmailLocalPart(name)
	}
	if phone != nil && *phone != "" && name == strings.TrimSpace(*phone) {
		return maskPhoneDigits(name)
	}
	// 形态兜底：整串看起来就是邮箱 / 手机号。
	if strings.Contains(name, "@") {
		return maskEmailLocalPart(name)
	}
	if isAllDigits(name) && len([]rune(name)) == 11 {
		return maskPhoneDigits(name)
	}
	return displayName
}

// isAllDigits 报告整串是否只含 ASCII 数字（手机号形态判定）。
//
// 不用正则：这里只有一处用途，正则的编译与转义不带来任何可读性收益。
func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// maskEmailLocalPart 保留本地部分首字符与域名（旧库口径 `a***@example.com`）。
func maskEmailLocalPart(email string) string {
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		// 不含 @ 的「邮箱」只能是脏数据，整体打码，不泄露任何字符。
		return strings.Repeat("*", utf8.RuneCountInString(email))
	}
	local, domain := []rune(email[:at]), email[at:]
	return string(local[:1]) + "***" + domain
}

// maskPhoneDigits 手机号保留前 3 后 4（旧库口径 `138****5678`）。
//
// 长度不是 11 位时整体打码：残缺号码按「前 3 后 4」切会出现
// 「重叠覆盖」或「一个字都没遮住」两种坏结果。
func maskPhoneDigits(phone string) string {
	runes := []rune(phone)
	if len(runes) != 11 {
		return strings.Repeat("*", len(runes))
	}
	return string(runes[:3]) + "****" + string(runes[7:])
}

// verificationStatusParam 把库内实名状态映射为契约里的字符串枚举。
//
// 与 `adminVerificationLabel` 同口径（pending / approved / rejected），
// 但这里用于**错误详情**，因此 `none` 也要能表达出来。
func verificationStatusParam(s VerificationStatus) string {
	switch s {
	case VerificationNone:
		return labelNone
	case VerificationPending:
		return verificationParamPending
	case VerificationVerified:
		return verificationParamApproved
	case VerificationFailed:
		return verificationParamRejected
	default:
		return labelUnknown
	}
}
