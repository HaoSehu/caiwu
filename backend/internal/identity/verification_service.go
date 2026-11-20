// verification_service.go —— 会员实名认证（verification）的用例层。
//
// 职责：把「当前实名状态 / 收费配置 / 会话生命周期」四个用例编排起来，
// 所有持久化经注入的仓储接口，所有判定在本层或模型层完成。
//
// # 为什么会话是独立实体，而不是写回 users
//
// 旧系统把一次认证直接摊在 `users` 的 `verification_status` /
// `verification_certify_id` 上，并用 `verification_histories` 追加历史。
// 这带来两个问题：同一用户无法保留「多次并发/顺序认证」的独立状态；
// users 是登录热表，每加一列都是全站读放大。Go 侧的 6 个端点显式提供
// `VerificationSession`（七态、跳转地址、费用、账单），因此会话必须独立成行。
//
// # 依赖的方向
//
//	VerificationSessionRepository  会话持久化（cmd/adapter 实现）
//	VerificationUserReader         会员只读快照（复用 identity.UserRepository）
//	VerificationChargeService      认证收费（跨域，cmd/adapter 桥接 finance）
//
// 本层 **不 import finance/billing**：收费经最小接口桥接，金额一律 int64 分。
// 缺任何一个依赖都拒绝构造（fail-closed），而不是运行时降级成「免费」。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// verificationSessionActiveStatuses 是「同一用户同时最多一条」的状态集合。
//
// 进行中的认证只能有一条：两条同时 pending 的会话在渠道回调到达时
// 无法判断该写哪一条，最终会出现「A 会话通过、B 会话却被标记失败」。
var verificationSessionActiveStatuses = []VerificationSessionStatus{
	SessionCreated, SessionRedirecting, SessionPending,
}

// VerificationSessionRepository 是认证会话的持久化契约。
//
// **所有按 ID 的操作都带 userID 条件**：越权与不存在必须同形（0 行 = 不存在），
// 由 HTTP 层映射为 404。实现方不得提供「只按 id 查」的方法。
type VerificationSessionRepository interface {
	// Create 插入一条会话并回填 ID。幂等键冲突（同用户同键）返回 ErrVerificationSessionDuplicateKey。
	Create(ctx context.Context, s *VerificationSession) error
	// GetByUserAndID 读取属于该用户的会话；不存在返回 ErrVerificationSessionNotFound。
	GetByUserAndID(ctx context.Context, userID, sessionID uint64) (*VerificationSession, error)
	// LatestByUser 返回该用户最近创建的一条会话；从未发起过返回 (nil, nil)。
	LatestByUser(ctx context.Context, userID uint64) (*VerificationSession, error)
	// FindActiveByUser 返回该用户进行中的会话（created/redirecting/pending）；
	// 没有返回 (nil, nil)。
	FindActiveByUser(ctx context.Context, userID uint64) (*VerificationSession, error)
	// FindByIdempotencyKey 按 (userID, key) 回读首次创建结果；没有返回 (nil, nil)。
	FindByIdempotencyKey(ctx context.Context, userID uint64, key string) (*VerificationSession, error)
	// UpdateStatus 以**当前状态**为条件原子推进状态（CAS），返回受影响行数。
	UpdateStatus(ctx context.Context, userID, sessionID uint64,
		from, to VerificationSessionStatus, patch VerificationSessionPatch) (int64, error)
	// CountSubmitted 返回该用户累计提交的认证次数（含进行中与失败，不含已关闭）。
	//
	// 免费额度的口径：用户**真正发起过**多少次认证。已关闭的会话不算，
	// 因为关闭是用户主动放弃，不应消耗免费额度（旧系统按历史表行数统计，
	// 会把「打开又关掉」也算一次；Go 侧修正为只算真实提交）。
	CountSubmitted(ctx context.Context, userID uint64) (int64, error)
}

// 会话仓储的哨兵错误。
//
// 用哨兵而不是「返回 nil, nil」：调用方必须能区分「确实没有」与「查询失败」。
// 前者是正常业务状态，后者必须冒泡成 5xx。
var (
	// ErrVerificationSessionNotFound 表示会话不存在**或不属于该用户**。
	//
	// 两种情况共用同一个哨兵是刻意的：分开会诱使调用方写出
	// 「存在但不是你的 → 403」，从而泄露会话存在性。
	ErrVerificationSessionNotFound = errors.New("identity: 认证会话不存在")
	// ErrVerificationSessionDuplicateKey 表示 (user_id, idempotency_key) 撞唯一键。
	ErrVerificationSessionDuplicateKey = errors.New("identity: 认证会话幂等键冲突")
)

// VerificationSessionPatch 是状态推进时可一并写入的字段（nil = 不修改）。
type VerificationSessionPatch struct {
	Provider       *string
	ProviderRef    *string
	RedirectURL    *string
	FeeCents       *int64
	InvoiceID      *uint64
	RejectReason   *string
	IdempotencyKey *string
}

// VerificationUserReader 是会员只读快照（实名状态、客户类型、公司、认证时间）。
//
// 只暴露 read 的最小面：本域不需要口令哈希，也不该拿到它。
type VerificationUserReader interface {
	// Get 读取会员；不存在返回 ErrUserNotFound。
	Get(ctx context.Context, id uint64) (*User, error)
}

// VerificationChargeService 是认证收费能力（跨域桥接，由 cmd/adapter 注入）。
//
// 契约语义：
//   - **必须按 (userID, idempotencyKey) 幂等**：同一键重复调用不得重复扣款。
//     这是本服务「先收费、后落会话」的安全前提——若 Create 失败后客户端用
//     同一键重试，收费会命中首次的账单而不是再扣一次；
//   - 余额不足返回带 CodeFINInsufficientBalance 的 *errs.Error（不得吞成通用错误）；
//   - 返回新账单 ID（必须 > 0）；
//   - 实现必须在**同一事务**里「扣余额 + 写台账 + 建账单」，
//     禁止先扣钱后建账单（中途失败就变成「钱没了、单没有」）。
type VerificationChargeService interface {
	ChargeVerificationFee(ctx context.Context, userID uint64, feeCents int64,
		idempotencyKey, remark string) (invoiceID uint64, err error)
}

// 认证会话不存在时的固定对外文案（detail 不进日志，保持无 PII）。
const errDetailSessionNotFound = "认证会话不存在"

// VerificationService 是实名认证的用例层。
//
// 与 levels.go 的 VerificationService（审核状态机）不同名冲突：那个面向
// 管理端 approve/reject，本类型面向会员端会话生命周期。为避免歧义，
// 本类型命名为 `VerificationFlowService`。
type VerificationFlowService struct {
	sessions VerificationSessionRepository
	users    VerificationUserReader
	// charges **可为 nil**：收费能力未接线时，fee_cents 配置若 > 0
	// 会在创建会话时返回内部错误（**不得**静默降级为免费——那等于白送服务）。
	charges VerificationChargeService
	// feeProvider 返回当前收费配置（可能来自插件配置，见 cmd/adapter）。
	feeProvider VerificationFeeProvider
	// now 可在测试中替换；生产由构造函数设为 time.Now。
	now func() time.Time
}

// VerificationFeeProvider 提供认证收费配置。
type VerificationFeeProvider interface {
	FeeConfig(ctx context.Context) (*VerificationFeeConfig, error)
}

// NewVerificationFlowService 构造会员实名认证用例层。
//
// 依赖校验（全部 fail-closed）：
//   - sessions / users / feeProvider 必须非 nil；
//   - charges 可以为 nil，但此时创建会话遇到 fee_cents > 0 会报错。
func NewVerificationFlowService(sessions VerificationSessionRepository,
	users VerificationUserReader, charges VerificationChargeService,
	feeProvider VerificationFeeProvider) (*VerificationFlowService, error) {
	switch {
	case sessions == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationSessionRepository 不能为 nil（服务装配缺失）")
	case users == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationUserReader 不能为 nil（服务装配缺失）")
	case feeProvider == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: VerificationFeeProvider 不能为 nil（否则无法回收费配置）")
	}
	return &VerificationFlowService{
		sessions:    sessions,
		users:       users,
		charges:     charges,
		feeProvider: feeProvider,
		now:         time.Now,
	}, nil
}

// ready 是零值守卫。
//
// 零值 *VerificationFlowService 必须返回内部错误，而不是空指针 panic：
// 装配期漏调构造函数时，500 比进程崩溃更容易定位，也不会带走其它请求。
func (s *VerificationFlowService) ready() error {
	if s == nil || s.sessions == nil || s.users == nil || s.feeProvider == nil || s.now == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: VerificationFlowService 未初始化（必须用 NewVerificationFlowService 构造）")
	}
	return nil
}

// ── 1. 当前实名状态 ──────────────────────────────────────────────────────

// Verification 返回会员的实名状态快照（GET /client/verification）。
func (s *VerificationFlowService) Verification(ctx context.Context, userID uint64) (*VerificationProfile, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}

	user, err := s.users.Get(ctx, userID)
	if err != nil {
		if errors.Is(err, ErrUserNotFound) {
			// 已通过鉴权却读不到会员：只能是并发注销或令牌陈旧。
			// 对外 404（不泄露「这个 ID 曾被注册过」），而不是 500。
			return nil, errs.New(errs.CodePLTNotFound, "会员不存在").WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询会员失败: %w", err)
	}
	if user.IsDeleted() {
		return nil, errs.New(errs.CodePLTNotFound, "会员不存在")
	}
	if !user.CustomerType.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"会员 %d 的 customer_type 非法：%q（数据损坏）", userID, user.CustomerType)
	}

	profile := &VerificationProfile{
		Verified:     user.VerificationStatus == VerificationVerified,
		CustomerType: user.CustomerType,
		VerifiedAt:   user.VerifiedAt,
	}
	if strings.TrimSpace(user.Company) != "" {
		company := user.Company
		profile.CompanyName = &company
	}

	// 最近会话：提供「上次提交用的掩码」与 latest_session_id。
	// 读取失败**必须冒泡**：静默返回 nil 会让前端把「查询失败」当成
	// 「从未认证」，用户会重复提交并可能被重复收费。
	latest, err := s.sessions.LatestByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("identity: 查询最近认证会话失败: %w", err)
	}
	if latest != nil {
		sessionID := latest.ID
		profile.LatestSessionID = &sessionID
		if latest.RealNameMasked != "" {
			masked := latest.RealNameMasked
			profile.RealNameMasked = &masked
		}
		if latest.IDNumberMasked != "" {
			masked := latest.IDNumberMasked
			profile.IDNumberMasked = &masked
		}
		if profile.CompanyName == nil && latest.CompanyName != "" {
			company := latest.CompanyName
			profile.CompanyName = &company
		}
	}
	// 已认证但没有 verified_at：可以是数据损坏，也可以是 ETL 未回填的历史数据。
	// 不在这里报错（会让老用户永远打不开实名页），由管理端核对。
	return profile, nil
}

// ── 2. 收费配置 ──────────────────────────────────────────────────────────

// FeeConfig 返回认证收费标准（GET /client/verification/fee_config）。
func (s *VerificationFlowService) FeeConfig(ctx context.Context) (*VerificationFeeConfig, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	cfg, err := s.feeProvider.FeeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取认证收费配置失败: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ── 3. 创建会话 ──────────────────────────────────────────────────────────

// CreateSession 发起一次实名认证（POST /client/verification/sessions）。
//
// 幂等：同用户 + 同 Idempotency-Key 的重放返回**首次创建的会话**，
// 不重复建会话、不重复收费。不同键则视为新提交。
//
// 返回的 created 含「本次是否重放」：重放时本次没有创建资源，HTTP 层应回 200
// 而不是 201（并附 Idempotent-Replay: true），否则客户端会误以为多了一条会话。
//
// 冲突（409 语义，当前平台映射为 422，见 verification_http.go 的说明）：
//   - 已完成实名认证；
//   - 已有进行中的会话（created/redirecting/pending）。
//
// 费用：fee_cents > 0 且已超过免费额度时，经 charges 扣费并记下 invoice_id。
// 收费失败**整个创建失败**（不落会话）：否则用户没付钱却拿到了认证入口。
func (s *VerificationFlowService) CreateSession(ctx context.Context, userID uint64,
	in *CreateVerificationSessionInput) (*VerificationSession, bool, error) {
	if err := s.ready(); err != nil {
		return nil, false, err
	}
	if userID == 0 {
		return nil, false, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if err := in.Validate(); err != nil {
		return nil, false, err
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		// HTTP 层已强制要求；这里再拦一次，防止绕过传输层直接调用服务。
		return nil, false, errs.New(errs.CodePLTIdempotencyKeyInvalid, "创建认证会话必须提供幂等键")
	}

	user, err := s.sessionsUser(ctx, userID)
	if err != nil {
		return nil, false, err
	}
	if user.VerificationStatus == VerificationVerified {
		return nil, false, errs.New(errs.CodePLTValidationFailed, "您已完成实名认证")
	}

	// 幂等重放先于冲突判定：重试同一请求时，「已有进行中的会话」正是
	// 首次请求留下的那条，不能因此把重试判成 409。
	if prev, err := s.sessions.FindByIdempotencyKey(ctx, userID, key); err != nil {
		return nil, false, fmt.Errorf("identity: 查询幂等会话失败: %w", err)
	} else if prev != nil {
		return prev, true, nil
	}

	active, err := s.sessions.FindActiveByUser(ctx, userID)
	if err != nil {
		return nil, false, fmt.Errorf("identity: 查询进行中的认证会话失败: %w", err)
	}
	if active != nil {
		// 并发同键竞态：另一条请求在本次 FindByIdempotencyKey 之后才落库。
		// 此时 active 就是那条会话——按幂等语义回放它，而不是判成 409。
		//
		// 这是**唯一**允许「已有进行中会话」与「重放」共存的情形：
		// 条件是该 active 会话的幂等键与本次相同。不同键则确实是冲突。
		if active.IdempotencyKey != nil && *active.IdempotencyKey == key {
			return active, true, nil
		}
		// 把进行中的会话 ID 写进 detail，前端可直接跳到该会话而不是再点一次。
		return nil, false, errs.Newf(errs.CodePLTValidationFailed,
			"已有进行中的实名认证会话（%d），请先完成或关闭后再发起", active.ID)
	}

	feeCents, invoiceID, err := s.chargeIfNeeded(ctx, userID, func(int64) string { return key })
	if err != nil {
		return nil, false, err
	}

	now := s.now().UTC()
	session := &VerificationSession{
		UserID:         userID,
		CustomerType:   in.CustomerType,
		RealNameMasked: MaskRealName(in.RealName),
		IDNumberMasked: MaskIDNumber(in.IDNumber),
		CompanyName:    strings.TrimSpace(in.CompanyName),
		ContactPhone:   strings.TrimSpace(in.ContactPhone),
		Status:         SessionCreated,
		Provider:       in.ProviderHint(),
		FeeCents:       feeCents,
		InvoiceID:      invoiceID,
		IdempotencyKey: &key,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		if errors.Is(err, ErrVerificationSessionDuplicateKey) {
			// 并发同键提交：另一条请求已建成功，回读它的结果（幂等语义）。
			prev, ferr := s.sessions.FindByIdempotencyKey(ctx, userID, key)
			if ferr != nil {
				return nil, false, fmt.Errorf("identity: 幂等冲突后回读会话失败: %w", ferr)
			}
			if prev == nil {
				// 冲突了却读不到：说明唯一键的实现与回读口径不一致，属于实现缺陷。
				return nil, false, errs.New(errs.CodePLTInternal,
					"认证会话创建冲突但无法回读，请联系管理员")
			}
			return prev, true, nil
		}
		return nil, false, fmt.Errorf("identity: 创建认证会话失败: %w", err)
	}
	return session, false, nil
}

// ProviderHint 返回请求里可选的 provider 提示（当前请求体没有该字段）。
//
// 保持「请求体字段集 = openapi 契约」：服务商由配置决定，不接受客户端指定
// （客户端指定会变成对任意渠道的调用）。
func (in *CreateVerificationSessionInput) ProviderHint() string { return "" }

// chargeIfNeeded 按免费额度判定是否收费。
//
// 返回 (本次费用分, 账单 ID 或 nil, error)。
//
// 口径：
//   - fee_cents <= 0 → 免费；
//   - 累计提交次数 < free_quota → 免费（含本次）；
//   - 否则收费 fee_cents。
//
// keyFor 在「确实要收费」时按当前提交次数生成幂等键：
// 创建路径用请求的 Idempotency-Key；重启路径用「旧会话 ID + 提交次数」
// （见 restartKey）。不提前生成是因为免费路径根本不该产生键。
func (s *VerificationFlowService) chargeIfNeeded(ctx context.Context, userID uint64,
	keyFor func(submitted int64) string) (int64, *uint64, error) {
	cfg, err := s.feeProvider.FeeConfig(ctx)
	if err != nil {
		// 读不到收费配置**不能**当成免费：那会在配置故障时白送认证。
		return 0, nil, fmt.Errorf("identity: 读取认证收费配置失败: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return 0, nil, err
	}
	if cfg.FeeCents == 0 {
		return 0, nil, nil
	}

	submitted, err := s.sessions.CountSubmitted(ctx, userID)
	if err != nil {
		return 0, nil, fmt.Errorf("identity: 统计已提交认证次数失败: %w", err)
	}
	if submitted < int64(cfg.FreeQuota) {
		return 0, nil, nil
	}

	if s.charges == nil {
		// 配置要收费但收费能力没接线：拒绝而不是免费放行。
		return 0, nil, errs.New(errs.CodePLTInternal,
			"实名认证收费未接线，无法发起认证，请联系管理员")
	}
	if keyFor == nil {
		return 0, nil, errs.New(errs.CodePLTInternal, "认证收费缺少幂等键来源（实现缺陷）")
	}
	key := strings.TrimSpace(keyFor(submitted))
	if key == "" {
		return 0, nil, errs.New(errs.CodePLTInternal, "认证收费幂等键为空（实现缺陷）")
	}
	invoiceID, err := s.charges.ChargeVerificationFee(ctx, userID, cfg.FeeCents,
		key, "实名认证费用")
	if err != nil {
		// 收费错误原样冒泡：余额不足必须保留 FIN_INSUFFICIENT_BALANCE（409），
		// 不得被包成通用 500（客户端据此引导充值）。
		return 0, nil, err
	}
	if invoiceID == 0 {
		return 0, nil, errs.New(errs.CodePLTInternal, "认证收费未返回账单 ID（实现缺陷）")
	}
	return cfg.FeeCents, &invoiceID, nil
}

// ── 4. 查询会话 ──────────────────────────────────────────────────────────

// Session 返回当前用户的某条认证会话（GET /client/verification/sessions/{id}）。
//
// 越权与不存在同形：仓储以 (userID, id) 为条件，0 行 → 404。
func (s *VerificationFlowService) Session(ctx context.Context, userID, sessionID uint64) (*VerificationSession, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 || sessionID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 与会话 ID 必须为正整数")
	}
	session, err := s.sessions.GetByUserAndID(ctx, userID, sessionID)
	if err != nil {
		if errors.Is(err, ErrVerificationSessionNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, errDetailSessionNotFound).WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询认证会话失败: %w", err)
	}
	return session, nil
}

// ── 5. 重启会话 ──────────────────────────────────────────────────────────

// RestartSession 重启一次失败的认证（POST /client/verification/sessions/{id}/restart）。
//
// 语义：**新建一条会话**，复用上一条的脱敏快照与客户类型；
// 旧会话的状态保持不变（历史事实不因重试而改写）。
//
// 拒绝：
//   - 会话不存在 / 不属于当前用户 → 404；
//   - 会话仍在进行中 → 409（同一渠道回调无法区分两条 pending）；
//   - 已通过实名认证 → 409。
//
// 收费：与创建同口径（免费额度按累计提交次数判定）。重启不要求
// Idempotency-Key —— 它本身是「重试」语义，重复调用最多多一条 rejected
// 会话，不会重复扣费以外的副作用；扣费仍复用原会话 ID 作为幂等键来源
// （见 restartKey），使「同一会话的重复重启」收敛到同一账单。
func (s *VerificationFlowService) RestartSession(ctx context.Context, userID, sessionID uint64) (*VerificationSession, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 || sessionID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 与会话 ID 必须为正整数")
	}

	old, err := s.sessions.GetByUserAndID(ctx, userID, sessionID)
	if err != nil {
		if errors.Is(err, ErrVerificationSessionNotFound) {
			return nil, errs.New(errs.CodePLTNotFound, errDetailSessionNotFound).WithCause(err)
		}
		return nil, fmt.Errorf("identity: 查询认证会话失败: %w", err)
	}
	if !old.Status.CanRestart() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"认证会话 %d 当前状态为 %q，不允许重启", old.ID, old.Status)
	}

	user, err := s.sessionsUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.VerificationStatus == VerificationVerified {
		return nil, errs.New(errs.CodePLTValidationFailed, "您已完成实名认证")
	}

	// 进行中的其它会话同样阻止重启。只看「非本条」是为了让「重启自己」
	// 在旧会话已终态时不会被自己挡住。
	active, err := s.sessions.FindActiveByUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("identity: 查询进行中的认证会话失败: %w", err)
	}
	if active != nil && active.ID != old.ID {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"已有进行中的实名认证会话（%d），请先完成或关闭后再重启", active.ID)
	}

	feeCents, invoiceID, err := s.chargeIfNeeded(ctx, userID, func(submitted int64) string {
		return restartKey(old.ID, submitted)
	})
	if err != nil {
		return nil, err
	}

	now := s.now().UTC()
	session := &VerificationSession{
		UserID:         userID,
		CustomerType:   old.CustomerType,
		RealNameMasked: old.RealNameMasked,
		IDNumberMasked: old.IDNumberMasked,
		CompanyName:    old.CompanyName,
		ContactPhone:   old.ContactPhone,
		Status:         SessionCreated,
		Provider:       old.Provider,
		FeeCents:       feeCents,
		InvoiceID:      invoiceID,
		// 重启路径不落 idempotency_key：唯一键是 (user_id, key)，
		// 若把 restartKey 写进去，同一会话第二次重启会撞唯一键而误判为「重放」。
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.sessions.Create(ctx, session); err != nil {
		return nil, fmt.Errorf("identity: 创建重启会话失败: %w", err)
	}
	return session, nil
}

// restartKey 构造重启收费的幂等键。
//
// 组成：旧会话 ID + **当前提交次数**。
//
// 为什么必须带上提交次数：只按会话 ID 生成键时，「重启 → 关闭新会话 →
// 再重启同一旧会话」会命中同一个幂等记录，第二次重启**不扣费**却拿到了
// 新的认证入口——一个可以无限循环的免费额度漏洞。
// 提交次数在每次成功重启后都会 +1（重启也新建会话），因此键自然唯一。
//
// 长度与字符集满足 platform/idempotency 的 `^[A-Za-z0-9_-]{16,128}$`：
// 前缀固定 30 字符，加两个十进制数仍在 128 以内，且只含 `-` 与数字。
func restartKey(sessionID uint64, submitted int64) string {
	return fmt.Sprintf("verification-restart-%d-%d", sessionID, submitted)
}

// ── 6. 关闭会话 ──────────────────────────────────────────────────────────

// CloseSession 关闭当前用户的进行中会话（POST /client/verification/sessions/{id}/close）。
//
// 语义：把会话推进到 closed 终态并记录完成时间；**已收费的不自动退款**
// （费用对应已发生的渠道调用，退款需走财务流程，不在本端点内隐式发生）。
//
// 拒绝：
//   - 会话不存在 / 不属于当前用户 → 404；
//   - 已是终态（含重复关闭）→ 409。
func (s *VerificationFlowService) CloseSession(ctx context.Context, userID, sessionID uint64) error {
	if err := s.ready(); err != nil {
		return err
	}
	if userID == 0 || sessionID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "会员 ID 与会话 ID 必须为正整数")
	}

	current, err := s.sessions.GetByUserAndID(ctx, userID, sessionID)
	if err != nil {
		if errors.Is(err, ErrVerificationSessionNotFound) {
			return errs.New(errs.CodePLTNotFound, errDetailSessionNotFound).WithCause(err)
		}
		return fmt.Errorf("identity: 查询认证会话失败: %w", err)
	}
	if !current.Status.CanClose() {
		return errs.Newf(errs.CodePLTValidationFailed,
			"认证会话 %d 当前状态为 %q，不能关闭", current.ID, current.Status)
	}

	rows, err := s.sessions.UpdateStatus(ctx, userID, sessionID,
		current.Status, SessionClosed, VerificationSessionPatch{})
	if err != nil {
		return fmt.Errorf("identity: 关闭认证会话失败: %w", err)
	}
	if rows == 0 {
		// CAS 失败 = 期间被回调推进（例如刚通过）。这是正常的并发结果，
		// 客户端应重新查询，而不是把「关闭没生效」当成系统故障。
		return errs.New(errs.CodePLTValidationFailed,
			"认证会话状态已被并发修改，请刷新后重试")
	}
	return nil
}

// ── 内部 ────────────────────────────────────────────────────────────────

// sessionsUser 读取会员并做「存在 / 未软删」检查。
func (s *VerificationFlowService) sessionsUser(ctx context.Context, userID uint64) (*User, error) {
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
