package billing

// 优惠券用例服务：管理端券模板读写 + 客户端持券查询与领取。
//
// # 分层（与 http.go / admin_extra.go 同一口径）
//
//   - 归属校验在 handler（越权 404/403），服务层只回答「这个 ID 是什么」；
//   - 算术、状态机、资格判定在本文件；
//   - SQL、事务、行锁在 `cmd/adapter/billing_coupon.go`；
//   - `http.go` 不写 SQL，也不做业务判断。
//
// # 领取的并发模型（本文件最重要的一段）
//
// 领取 = 「锁券模板行 → 逐条资格判定 → INSERT 持券」三件事，必须在**一个**
// 事务里完成：
//
//  1. `LockByID` 对券模板行 `SELECT ... FOR UPDATE`，把「同一张券的领取」
//     串行化。没有这一步，`total_usage_limit` 的「先查后写」在两个并发
//     请求下会各自读到 N-1 并通过判定，最终多发一张；
//  2. 资格判定逐条对齐旧系统
//     `CouponService::assertCouponCanBeClaimedByUser`（distribution_type、
//     status、时间窗、only_old_client、requires_product_ids、重复领取、
//     总量），**一条都不少**；
//  3. `INSERT` 后由 `uk_coupon_user` 兜底并发重复领取（1062 → 409）。
//
// 事务由注入的 `TxRunner` 提供：`internal/**` 不依赖 `database/sql`，
// 行锁能跨语句持有到提交的前提是适配器在事务内用同一连接（见
// `cmd/adapter/billing_tx.go` 的 `billingConn`）。
//
// # 为什么「领取上限」不读 per_user_limit
//
// `billing_user_coupons` 有 `UNIQUE KEY uk_coupon_user (coupon_id, user_id)`，
// 即**每人每券只能持有一张**。而 `per_user_limit` 的旧系统语义是
// 「同一张券对该用户的**核销次数**上限」（见旧库 CouponService 的注释），
// 不是领取张数。契约 `claim_limit_per_user` 因此恒等价于 1：本服务在
// 创建时把 DTO 传入值钳到 1，并把真实值作为读模型的常量回传。

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 仓储契约（依赖倒置；实现见 cmd/adapter/billing_coupon.go）
// ─────────────────────────────────────────────────────────────

// CouponFilter 是管理端券列表的筛选条件（已归一）。
type CouponFilter struct {
	// Keyword 为空表示不过滤；匹配名称/描述/编码。
	Keyword string
	// Status 为 nil 表示全状态；否则为四态之一。
	Status *CouponStatus
	// Now 是派生状态判定的基准时刻（由服务层从注入的 clock 取）。
	//
	// **必须传**：四态派生（尤其 active/expired 的边界）在 Go 侧与 SQL 侧
	// 必须用同一个时刻，否则会出现「列表里显示 active 但按 active 筛选查不到」。
	// 零值表示「由仓储取当前时刻」（仅测试便利，生产路径永远非零）。
	Now time.Time
}

// OwnedCouponFilter 是客户端「我的优惠券」筛选（已归一）。
type OwnedCouponFilter struct {
	// Status 为 nil 表示全状态。
	Status *UserCouponStatus
	// Now 是派生状态判定的基准时刻（理由同 CouponFilter.Now）。
	Now time.Time
}

// CouponRepository 是券模板的持久化契约。
type CouponRepository interface {
	// Get 按 ID 读券模板；不存在返回 ErrCouponNotFound。
	Get(ctx context.Context, id uint64) (*CouponTemplate, error)
	// List 管理端分页列表 + 总数。
	List(ctx context.Context, f CouponFilter, limit, offset int32) ([]CouponTemplate, int64, error)
	// InsertCoupon 新建；返回自增 ID。券码冲突返回 ErrCouponCodeTaken。
	InsertCoupon(ctx context.Context, d CouponDraft, code, operator, traceID string) (uint64, error)
	// Update 全量更新；不存在返回 ErrCouponNotFound。
	Update(ctx context.Context, id uint64, d CouponDraft, operator, traceID string) error
	// UpdateStatus 启停/置过期；不存在返回 ErrCouponNotFound。
	// expiresAt 为 nil 表示不改有效期（启用/停用时保留原值）。
	UpdateStatus(ctx context.Context, id uint64, status int8, expiresAt *time.Time, operator, traceID string) error
}

// CouponSummary 是管理端券列表的头部计数（`GET /admin/coupons/summary`）。
//
// 字段与旧后台 `AdminCouponSummaryResource` 逐字对应。
// 「过期」是**派生**状态（`expires_at < now` 且未禁用），不落库。
type CouponSummary struct {
	Total        int64
	Active       int64
	Expired      int64
	Disabled     int64
	PublicTotal  int64
	PrivateTotal int64
	TotalUsed    int64
}

// CouponSummarizer 是券概览的只读能力。
//
// 独立于 `CouponRepository`：统计要的是全表分组计数，与模板 CRUD 的
// 生命周期无关；塞进同一个接口会让所有替身实现都被迫实现统计。
type CouponSummarizer interface {
	CouponSummary(ctx context.Context, now time.Time) (CouponSummary, error)
}

// CouponCampaignSummary 是管理端活动列表的头部计数。
type CouponCampaignSummary struct {
	Total          int64
	Active         int64
	Disabled       int64
	GeneratedToday int64
}

// CouponCampaignSummarizer 是活动概览的只读能力。
type CouponCampaignSummarizer interface {
	CouponCampaignSummary(ctx context.Context, dayStart time.Time) (CouponCampaignSummary, error)
}

// CouponClaimRepository 是领取链路需要的持久化能力（**必须在事务内调用**）。
type CouponClaimRepository interface {
	// LockByID 行锁读取券模板（`FOR UPDATE`）。仅在 TxRunner 回调内有效。
	LockByID(ctx context.Context, id uint64) (*CouponTemplate, error)
	// CountClaimed 该券的领取总数（含已用/已回收）。
	CountClaimed(ctx context.Context, couponID uint64) (int64, error)
	// CountClaimedByUser 该用户对该券的持券数（0 或 1）。
	CountClaimedByUser(ctx context.Context, couponID, userID uint64) (int64, error)
	// InsertUserCoupon 写持券记录；唯一键冲突返回 ErrCouponAlreadyClaimed。
	InsertUserCoupon(ctx context.Context, couponID, userID uint64, claimedAt time.Time) (uint64, error)
	// UserHasPaidInvoice 用户名下是否有已成交的购买账单（仅老客判定）。
	UserHasPaidInvoice(ctx context.Context, userID uint64) (bool, error)
	// UserHoldsAnyProduct 用户名下是否有任一指定产品的运行中服务。
	UserHoldsAnyProduct(ctx context.Context, userID uint64, productIDs []uint64) (bool, error)
}

// OwnedCouponRepository 是客户端持券读取的持久化契约。
type OwnedCouponRepository interface {
	// ListOwned 用户持券分页 + 总数。
	ListOwned(ctx context.Context, userID uint64, f OwnedCouponFilter, limit, offset int32) ([]UserCoupon, int64, error)
	// GetOwned 单条持券（必须带 userID，越权行在 SQL 层不可见）。
	GetOwned(ctx context.Context, id, userID uint64) (*UserCoupon, error)
	// ListPublicClaimable 公开可领券（已排除该用户已领过的券）。
	//
	// now 是时间窗判定的基准时刻（理由同 CouponFilter.Now）。
	ListPublicClaimable(ctx context.Context, userID uint64, now time.Time, limit int32) ([]CouponTemplate, error)
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// CouponService 是券模板与领取的用例服务。
type CouponService struct {
	repo   CouponRepository
	claims CouponClaimRepository
	owned  OwnedCouponRepository
	tx     TxRunner
	// auditor 为 nil 时高价值券操作**拒绝执行**（fail-closed，见 Create/Update）。
	auditor Auditor
	clock   func() time.Time
	// codeGen 是券码生成器；测试可替换（生产为 CPN + 10 位大写字母数字）。
	codeGen func() (string, error)
	// codeRetries 是券码撞键后的重试次数上限。
	codeRetries int
}

// CouponServiceDeps 是构造参数。
type CouponServiceDeps struct {
	Repo    CouponRepository
	Claims  CouponClaimRepository
	Owned   OwnedCouponRepository
	Tx      TxRunner
	Auditor Auditor
	Clock   func() time.Time
	CodeGen func() (string, error)
	// CodeRetries 为 0 时取默认 5。
	CodeRetries int
}

// NewCouponService 构造；依赖缺失即拒绝（fail-closed）。
//
// Tx 与 Claims 必须同时存在：领取的「锁 → 判 → 写」只有经事务才成立，
// 缺 TxRunner 时行锁在语句结束即释放，总量上限保护形同虚设。
func NewCouponService(deps CouponServiceDeps) (*CouponService, error) {
	switch {
	case deps.Repo == nil:
		return nil, errors.New("billing: CouponRepository 不能为 nil")
	case deps.Claims == nil:
		return nil, errors.New("billing: CouponClaimRepository 不能为 nil")
	case deps.Owned == nil:
		return nil, errors.New("billing: OwnedCouponRepository 不能为 nil")
	case deps.Tx == nil:
		return nil, errors.New("billing: TxRunner 不能为 nil（领取必须「锁 → 判 → 写」同事务）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	codeGen := deps.CodeGen
	if codeGen == nil {
		codeGen = newCouponCode
	}
	retries := deps.CodeRetries
	if retries <= 0 {
		retries = 5
	}
	return &CouponService{
		repo:        deps.Repo,
		claims:      deps.Claims,
		owned:       deps.Owned,
		tx:          deps.Tx,
		auditor:     deps.Auditor,
		clock:       clock,
		codeGen:     codeGen,
		codeRetries: retries,
	}, nil
}

// ─────────────────────────────────────────────────────────────
// 管理端
// ─────────────────────────────────────────────────────────────

// Get 读单券（不存在 → ErrCouponNotFound）。
func (s *CouponService) Get(ctx context.Context, id uint64) (*CouponTemplate, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券 ID 必须为正整数")
	}
	return s.repo.Get(ctx, id)
}

// List 管理端分页列表。
//
// `draft` 是**派生筛**而不是「不可查询」：库里没有 draft 列，但
// 「status=1 且 starts_at 在将来」就是草稿态（见 `DeriveCouponStatus`）。
// SQL 的 `mode='draft'` 分支与此逐条一致，因此这里不做短路——
// 短路会让运营看不到自己刚排期到未来的券。
func (s *CouponService) List(ctx context.Context, f CouponFilter, page, size int32) (*Page[CouponTemplate], error) {
	page, size = normalizePaging(page, size)
	// 派生筛选与 DTO 派生共用同一时刻（见 CouponFilter.Now 的注释）。
	f.Now = s.clock().UTC()
	// 一次调用同时取行与总数：仓储的 `List` 成对返回，
	// 拆成「先计数再取行」会多一次往返，而且两次查询之间数据可能已变。
	items, total, err := s.repo.List(ctx, f, size, (page-1)*size)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询优惠券列表失败: %w", err)
	}
	if items == nil {
		items = []CouponTemplate{}
	}
	return &Page[CouponTemplate]{Data: items, Meta: metaFor(page, size, total)}, nil
}

// CouponAdminContext 是管理端写操作的上下文（操作人 + 链路号）。
//
// 取自 claims（见 http 层的 subjectID）与请求头 `X-Request-Id`；
// 不在这里做鉴权判定，只做留痕。
type CouponAdminContext struct {
	// Operator 是操作人显示名（写入 operator_name）。
	Operator string
	// TraceID 是链路追踪号（写入 trace_id）。
	TraceID string
	// ActorID 是操作人 ID（审计用）。
	ActorID uint64
}

// Create 新建券模板。
//
// 券码为服务端生成（契约没有编码字段），撞 `uk_code` 时重试到上限；
// 生成器连续失败是**系统熵源问题**，返回 500 而不是「换一个可预测的码」。
//
// 高价值券必须留审计：`Auditor` 为 nil 时**拒绝创建高价值券**
// （fail-closed；与 admin_extra 对退款的处置一致）。
func (s *CouponService) Create(ctx context.Context, d CouponDraft, ac CouponAdminContext) (*CouponTemplate, error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	highValue := draftHighValue(d)
	// **先判审计通道再写库**：`InsertCoupon` 之后才判会留下「券已创建但返回
	// 500」的半成功状态——调用方重试会多建一张券。前置判定让拒绝发生在
	// 任何写入之前。
	if highValue && s.auditor == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"高价值优惠券需要审计通道，但审计未装配，已拒绝该操作")
	}

	var lastErr error
	for attempt := 0; attempt < s.codeRetries; attempt++ {
		code, err := s.codeGen()
		if err != nil {
			return nil, errs.New(errs.CodePLTInternal, "生成优惠券编码失败").
				WithCause(err)
		}
		id, ierr := s.repo.InsertCoupon(ctx, d, code, ac.Operator, ac.TraceID)
		if ierr == nil {
			created, gerr := s.repo.Get(ctx, id)
			if gerr != nil {
				return nil, fmt.Errorf("billing: 读取新建的优惠券失败: %w", gerr)
			}
			if highValue {
				if aerr := s.recordHighValue(ctx, created, ac, "create"); aerr != nil {
					return nil, aerr
				}
			}
			return created, nil
		}
		if !errors.Is(ierr, ErrCouponCodeTaken) {
			return nil, fmt.Errorf("billing: 创建优惠券失败: %w", ierr)
		}
		lastErr = ierr
	}
	return nil, errs.New(errs.CodePLTInternal,
		"优惠券编码连续冲突，请重试").
		WithCause(lastErr)
}

// Update 全量更新券模板（契约 adminUpdateCoupon 的请求体是完整 CouponInput）。
//
// 与旧系统 D5B-01 的「未提交字段保持原值」**不同**：契约把 name /
// discount_type / value / scope 标成 required，省略即 422，因此这里按
// 全量替换处理。两套语义不能混用——那会让「提交了 value 却没提交 scope」
// 变成部分更新，运营无法预测结果。
func (s *CouponService) Update(ctx context.Context, id uint64, d CouponDraft, ac CouponAdminContext) (*CouponTemplate, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券 ID 必须为正整数")
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	// 前置判定审计通道（理由同 Create）：更新后才发现缺审计会留下半成功状态。
	if draftHighValue(d) && s.auditor == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"高价值优惠券需要审计通道，但审计未装配，已拒绝该操作")
	}
	if err := s.repo.Update(ctx, id, d, ac.Operator, ac.TraceID); err != nil {
		return nil, err
	}
	updated, err := s.repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// 更新后按**实际落库结果**再判一次：草稿不是高价值但原券是高价值时
	// （例如把 20 万元券改成 100 元券），这次改动本身也是高价值券的变更，
	// 同样要留痕。
	if draftHighValue(d) || updated.HighValue() {
		if aerr := s.recordHighValue(ctx, updated, ac, "update"); aerr != nil {
			return nil, aerr
		}
	}
	return updated, nil
}

// UpdateStatus 启停/置为过期。
//
// 契约只接受 active/paused/expired：
//   - active  → status=1，**不改** expires_at（已过期的券启用后仍是 expired，
//     这是刻意的：运营必须先改有效期才能真的重新上架）；
//   - paused  → status=0；
//   - expired → status=1 + expires_at 压到当前时刻（否则派生会回到 active）；
//   - draft 无列承载 → 422。
func (s *CouponService) UpdateStatus(ctx context.Context, id uint64, want CouponStatus, ac CouponAdminContext) (*CouponTemplate, error) {
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券 ID 必须为正整数")
	}
	var (
		dbStatus int8
		expires  *time.Time
	)
	switch want {
	case CouponStatusActive:
		dbStatus = 1
	case CouponStatusPaused:
		dbStatus = 0
	case CouponStatusExpired:
		dbStatus = 1
		now := s.clock().UTC()
		expires = &now
	case CouponStatusDraft:
		return nil, fieldError("status", "当前版本不支持把优惠券置为 draft（没有对应状态列）")
	default:
		return nil, fieldError("status", "状态必须是 active、paused 或 expired")
	}
	if err := s.repo.UpdateStatus(ctx, id, dbStatus, expires, ac.Operator, ac.TraceID); err != nil {
		return nil, err
	}
	return s.repo.Get(ctx, id)
}

// recordHighValue 为高价值券写审计。
//
// auditor 为 nil 时**返回错误**（fail-closed）：高价值券的发放是资金风险点，
// 没有审计通道时宁可拒绝，也不要在日志缺失的情况下静默放行。
func (s *CouponService) recordHighValue(ctx context.Context, c *CouponTemplate, ac CouponAdminContext, verb string) error {
	if s.auditor == nil {
		return errs.New(errs.CodePLTInternal,
			"高价值优惠券需要审计通道，但审计未装配，已拒绝该操作")
	}
	detail := fmt.Sprintf("verb=%s code=%s discount_type=%s value_cents=%d percent_bp=%s",
		verb, c.Code, c.DiscountType, c.DiscountValueCents, formatBp(c.DiscountPercentBp))
	if err := s.auditor.Record(ctx, "billing.coupon.high_value", "coupon", c.ID, detail); err != nil {
		return errs.New(errs.CodePLTInternal, "高价值优惠券的审计写入失败，已拒绝该操作").
			WithCause(err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 客户端
// ─────────────────────────────────────────────────────────────

// ListOwned 我的优惠券（分页）。
func (s *CouponService) ListOwned(ctx context.Context, userID uint64, f OwnedCouponFilter, page, size int32) (*Page[UserCoupon], error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	page, size = normalizePaging(page, size)
	// 派生筛选与 DTO 派生共用同一时刻。
	f.Now = s.clock().UTC()
	// 一次调用同时取行与总数：空列表时也会给出 total=0，无需额外短路。
	items, total, err := s.owned.ListOwned(ctx, userID, f, size, (page-1)*size)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询我的优惠券失败: %w", err)
	}
	if items == nil {
		items = []UserCoupon{}
	}
	return &Page[UserCoupon]{Data: items, Meta: metaFor(page, size, total)}, nil
}

// publicClaimLimit 是公开可领列表的条数上限。
//
// 契约 `clientListPublicCoupons` **没有分页参数**，但全量返回在券量增长后
// 会失控；封顶 200 是「远大于任何真实运营场景、又不至于打出全表」的折中。
// 需要浏览更多时应先扩契约（加分页），而不是在这里悄悄放大上限。
const publicClaimLimit int32 = 200

// ListPublicClaimable 可领取的公开券（已排除本人已领）。
func (s *CouponService) ListPublicClaimable(ctx context.Context, userID uint64) ([]CouponTemplate, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	items, err := s.owned.ListPublicClaimable(ctx, userID, s.clock().UTC(), publicClaimLimit)
	if err != nil {
		return nil, fmt.Errorf("billing: 查询可领取优惠券失败: %w", err)
	}
	if items == nil {
		return []CouponTemplate{}, nil
	}
	return items, nil
}

// Claim 领取一张公开券。
//
// 整个「锁 → 判 → 写」在一个事务里（见文件头）。失败原因经 ClaimError
// 携带具体文案，由 handler 映射为 409（重复/领完/停用/过期/非公开）或
// 403（资格不足）。
func (s *CouponService) Claim(ctx context.Context, userID, couponID uint64) (*UserCoupon, error) {
	if err := validateUserID(userID); err != nil {
		return nil, err
	}
	if couponID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "优惠券 ID 必须为正整数")
	}

	now := s.clock().UTC()
	var (
		userCouponID uint64
		locked       *CouponTemplate
	)
	err := s.tx.RunInTx(ctx, func(txCtx context.Context) error {
		tpl, lerr := s.claims.LockByID(txCtx, couponID)
		if lerr != nil {
			return lerr
		}
		locked = tpl
		if aerr := s.assertClaimable(txCtx, tpl, userID, now); aerr != nil {
			return aerr
		}
		id, ierr := s.claims.InsertUserCoupon(txCtx, couponID, userID, now)
		if ierr != nil {
			return ierr
		}
		userCouponID = id
		return nil
	})
	if err != nil {
		// **并发重复领取**：`uk_coupon_user` 撞键时仓储返回裸哨兵
		// `ErrCouponAlreadyClaimed`（不带 ClaimError 的用户文案）。这里补成
		// ClaimError，否则 handler 的 `claimProblem` 认不出它，会兜成 500
		// ——「你已经领过这张券」被报成服务端错误，且重试仍是 500。
		//
		// **只翻译这一个哨兵**：其它错误（DB 故障、已带业务码的参数错误）
		// 必须原样上抛，不能在这里被误吞成 409。
		if errors.Is(err, ErrCouponAlreadyClaimed) {
			return nil, newClaimError(ErrCouponAlreadyClaimed, "你已经领取过这张优惠券")
		}
		return nil, err
	}

	// **用事务内已加锁读到的模板拼响应**，而不是提交后再读一次：
	// 提交后的回读若失败，用户已经领到券却看到 500，重试又会得到 409
	// ——一次「实际上成功」的操作被报成失败，是最难向用户解释的状态。
	claimedAt := now
	return &UserCoupon{
		ID:                 userCouponID,
		CouponID:           couponID,
		UserID:             userID,
		DBStatus:           userCouponOwned,
		Name:               locked.Name,
		DiscountType:       locked.DiscountType,
		DiscountValueCents: locked.DiscountValueCents,
		DiscountPercentBp:  locked.DiscountPercentBp,
		CouponDBStatus:     locked.DBStatus,
		StartsAt:           locked.StartsAt,
		ExpiresAt:          locked.ExpiresAt,
		ClaimedAt:          &claimedAt,
	}, nil
}

// assertClaimable 是领取资格判定（逐条对齐旧系统 assertCouponCanBeClaimedByUser）。
//
// **调用前必须已持有券模板行锁**：这里的「查领取总数 → 比较上限」只有在
// 行锁保护下才不会被并发击穿。
func (s *CouponService) assertClaimable(ctx context.Context, tpl *CouponTemplate, userID uint64, now time.Time) error {
	// 1. 公开领取类型
	if tpl.DistributionType != "public" {
		return newClaimError(ErrCouponNotClaimable, "该优惠券不是公开领取类型")
	}
	// 2. 启用
	if tpl.DBStatus != 1 {
		return newClaimError(ErrCouponNotClaimable, "优惠券已停用")
	}
	// 3. 时间窗（未开始 / 已过期）
	if tpl.StartsAt != nil && tpl.StartsAt.After(now) {
		return newClaimError(ErrCouponNotClaimable, "优惠券尚未开始领取")
	}
	if tpl.ExpiresAt != nil && tpl.ExpiresAt.Before(now) {
		return newClaimError(ErrCouponNotClaimable, "优惠券已过期")
	}
	// 4. 仅老客：需已有成交订单
	if tpl.OnlyOldClient {
		placed, err := s.claims.UserHasPaidInvoice(ctx, userID)
		if err != nil {
			return fmt.Errorf("billing: 校验老客户资格失败: %w", err)
		}
		if !placed {
			return newClaimError(ErrCouponClaimForbidden, "该优惠券仅限老客户领取")
		}
	}
	// 5. 前置持有条件：需持有指定产品的运行中服务
	if len(tpl.RequiresProductIDs) > 0 {
		holds, err := s.claims.UserHoldsAnyProduct(ctx, userID, tpl.RequiresProductIDs)
		if err != nil {
			return fmt.Errorf("billing: 校验持有产品资格失败: %w", err)
		}
		if !holds {
			return newClaimError(ErrCouponClaimForbidden, "需持有指定产品后才能领取该优惠券")
		}
	}
	// 6. 一人一张（uk_coupon_user 的语义，先查再让唯一键兜底）
	owned, err := s.claims.CountClaimedByUser(ctx, tpl.ID, userID)
	if err != nil {
		return fmt.Errorf("billing: 校验重复领取失败: %w", err)
	}
	if owned > 0 {
		return newClaimError(ErrCouponAlreadyClaimed, "你已经领取过这张优惠券")
	}
	// 7. 总量（nil 与 0 都表示不限量；与 SQL 的口径一致）
	if tpl.TotalUsageLimit != nil && *tpl.TotalUsageLimit > 0 {
		claimed, cerr := s.claims.CountClaimed(ctx, tpl.ID)
		if cerr != nil {
			return fmt.Errorf("billing: 统计领取数量失败: %w", cerr)
		}
		if claimed >= int64(*tpl.TotalUsageLimit) {
			return newClaimError(ErrCouponNotClaimable, "优惠券已被领完")
		}
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 券码生成
// ─────────────────────────────────────────────────────────────

// couponCodeAlphabet 是券码随机段的可选字符（去掉易混的 0/O/1/I）。
const couponCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// couponCodeRandomLen 是随机段长度（沿用旧系统 CPN + 10 位）。
const couponCodeRandomLen = 10

// newCouponCode 生成 `CPN` + 10 位大写字母数字的券码。
//
// **熵不足时不降级成可预测值**：`crypto/rand` 失败直接返回错误，
// 由调用方转 500。券码可预测等于券可被批量盗领。
//
// 碰撞由 `uk_code` 兜底（32^10 ≈ 1.1e15 空间，实际不会撞），
// 服务层仍做有限次重试以覆盖「熵源抖动」这类极端情形。
func newCouponCode() (string, error) {
	buf := make([]byte, couponCodeRandomLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("billing: 券码熵源不可用: %w", err)
	}
	var sb strings.Builder
	sb.Grow(3 + couponCodeRandomLen)
	sb.WriteString("CPN")
	for _, b := range buf {
		sb.WriteByte(couponCodeAlphabet[int(b)%len(couponCodeAlphabet)])
	}
	return sb.String(), nil
}

// draftHighValue 报告「将要写入的草稿」是否达到高价值阈值。
//
// 与 `CouponTemplate.HighValue()` 同口径，但作用于草稿（创建时还没有行）。
func draftHighValue(d CouponDraft) bool {
	switch d.DiscountType {
	case "fixed":
		return d.ValueCents > couponHighValueThresholdCents
	default:
		return false
	}
}

// formatBp 把可能的折扣率渲染成审计用文本（nil → "-"）。
func formatBp(bp *int32) string {
	if bp == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *bp)
}

// ─────────────────────────────────────────────────────────────
// 兼容导出
// ─────────────────────────────────────────────────────────────

// CouponActorFromClaims 从 claims 取管理端写操作的上下文。
//
// 操作人显示名用 claims.Subject（稳定标识），TraceID 由 handler 从
// `X-Request-Id` 补。**不读路径/查询里的 operator**：那可由调用方伪造。
func CouponActorFromClaims(c *authz.Claims, traceID string) CouponAdminContext {
	if c == nil {
		return CouponAdminContext{TraceID: traceID}
	}
	id, err := parseUintString(c.Subject)
	ctx := CouponAdminContext{Operator: c.Subject, TraceID: traceID}
	if err == nil {
		ctx.ActorID = id
	}
	return ctx
}
