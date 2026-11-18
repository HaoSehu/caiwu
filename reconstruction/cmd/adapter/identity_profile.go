package adapter

// identity 域会员自助改资料 + 管理端会员列表的适配器。
//
// # 为什么单独一个文件
//
// `internal/identity/http.go` 为两条缺口声明了消费方接口（同一先例见 catalog
// 的 AdminProductLister）：`identity.ProfileUpdater` 与 `identity.UserDirectory`。
// 它们与 `identity.go` 里的四个仓储契约（UserRepository / Verification / Admin /
// Level）职责不同——前者是「HTTP 层需要什么」，后者是「域服务需要什么」。
// 混在一起会让「这个 ListUsers 到底带不带脱敏」必须回读实现才知道。
//
// # 乐观锁落在哪一列
//
// 任务要求 UpdateUserProfile「带 version CAS」。但 `identity_users` **没有
// version 列**（000014 迁移只在 `identity_user_accounts` 上定义 version），
// 而迁移文件本批次是只读的。因此 CAS 落在「本次要改的列 + 可能被并发改动的
// PII 列」上：调用方先读到当前行，再把旧值全部作为 WHERE 条件，一次 UPDATE
// 同时完成「比对 + 写入」。这与 UpdateUserPassword 以旧哈希为 CAS 条件是同一
// 思路，副作用更小（不新增迁移）。
//
// # 可写列白名单
//
// `identity.ProfilePatch` 只提供 DisplayName / Company 两个可落库字段。
// Timezone 在库里没有对应列：本适配器**明确返回 422**，而不是假装成功——
// 「保存成功但刷新后又变回去」是最难排查的一类缺陷。
//
// # 脱敏
//
// 列表只读 `phone_masked`，不读 phone / email / id_card_encrypted /
// password_hash。`identity_users` 没有 email_masked 列，因此 EmailMasked
// 一律返回 nil（响应里是 null），而不是把明文邮箱塞进列表。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/errs"
)

// errIdentityProfileNotReady 表示零值适配器调用任何方法。
var errIdentityProfileNotReady = errors.New(
	"adapter: identity 会员资料/列表适配器未初始化（请用 NewIdentityProfileRepo 构造）")

// identityLikeEscapeChar 是 LIKE 的显式转义符（理由见 content_admin.go 的同名常量）。
const identityLikeEscapeChar = "!"

// IdentityProfileRepo 同时实现 `identity.ProfileUpdater` 与 `identity.UserDirectory`。
type IdentityProfileRepo struct {
	db *sql.DB
	q  *dbgen.Queries
	// clock 决定 updated_at 的写入值；生产由构造函数设为 time.Now。
	// 可替换是为了让「写入时间来自调用方时钟」这条口径能在测试里被断言，
	// 而不是只能对着真实系统时间做模糊匹配。
	clock func() time.Time
}

// NewIdentityProfileRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityProfileRepo(db *sql.DB) (*IdentityProfileRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &IdentityProfileRepo{db: db, q: dbgen.New(db), clock: time.Now}, nil
}

// 编译期断言：两个消费方契约都必须真的满足。
var (
	_ identity.ProfileUpdater = (*IdentityProfileRepo)(nil)
	_ identity.UserDirectory  = (*IdentityProfileRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 会员自助改资料
// ─────────────────────────────────────────────────────────────

// UpdateProfile 更新会员自己的资料，返回脱敏后的最新资料。
//
// 流程：拒绝不可落库字段 → 读当前行（取 CAS 基准 + 判存在）→ CAS 更新 →
// 回读并映射。CAS 失败返回 422：并发修改是「刷新后可重试」的语义，不是 500。
func (r *IdentityProfileRepo) UpdateProfile(ctx context.Context, userID uint64,
	patch identity.ProfilePatch) (*identity.UserProfile, error) {
	if r == nil || r.db == nil || r.q == nil || r.clock == nil {
		return nil, errIdentityProfileNotReady
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	// Timezone 没有对应列：拒绝而不是静默丢弃，否则「保存成功但刷新后又变回去」
	// 会被当成前端 bug 排查很久。
	if patch.Timezone != nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"时区字段当前不支持保存（identity_users 无对应列）")
	}
	if patch.DisplayName == nil && patch.Company == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "至少提供一个可修改字段")
	}

	current, err := r.q.GetUserByID(ctx, userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrUserNotFound
		}
		return nil, fmt.Errorf("adapter: 读取待修改会员 %d 失败: %w", userID, err)
	}

	res, err := r.q.UpdateUserProfile(ctx, dbgen.UpdateUserProfileParams{
		DisplayName: identityOptionalString(patch.DisplayName),
		Company:     identityOptionalString(patch.Company),
		// email / phone 的 set 标志全部为 0（不改这两列）。
		//
		// SQL 已经支持通过「set 标志 + 值」更新它们（含置 NULL 解绑），但
		// `identity.ProfilePatch` 目前只暴露 DisplayName / Company / Timezone，
		// 本批次不得改动 HTTP 层契约。因此这里显式把标志置 0，而不是靠零值
		// 隐式成立——写出来是为了让「为什么还不支持改邮箱/手机号」在代码里
		// 可见，接入时只需在 patch 上加字段并在这里透传。
		SetEmail:  0,
		Email:     nil,
		SetPhone:  0,
		Phone:     nil,
		UpdatedAt: r.clock(),
		ID:        userID,
		// CAS 基准必须来自**刚刚读到**的这一行：任何其它来源（例如用 patch 里
		// 的值）都可能把并发修改当成自己的旧值，CAS 就退化成无条件更新。
		ExpectedDisplayName: current.DisplayName,
		ExpectedCompany:     current.Company,
		ExpectedEmail:       current.Email,
		ExpectedPhone:       current.Phone,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 更新会员 %d 资料失败: %w", userID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取会员 %d 资料更新的影响行数失败: %w", userID, err)
	}
	if affected == 0 {
		// **MySQL 默认返回「变更行数」而不是「匹配行数」**：保存内容与库里完全一致
		// 时也得到 0。直接报并发冲突会把「点保存但没改东西」变成 422，用户无从纠正。
		// 因此回读一次区分三种情况：
		//   - 行不存在 / 已软删 → 账号不可用；
		//   - 资料已被他人改动   → 真正的 CAS 冲突；
		//   - 资料未变且行仍在   → 本次是空改动，按成功返回当前资料。
		latest, readErr := r.q.GetUserByID(ctx, userID)
		if readErr != nil {
			if errors.Is(readErr, sql.ErrNoRows) {
				return nil, identity.ErrUserNotFound
			}
			return nil, fmt.Errorf("adapter: 回读会员 %d 资料失败: %w", userID, readErr)
		}
		if !identityProfileUnchanged(&latest, &current, patch) {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"资料已被并发修改，请刷新后重试")
		}
		return identityProfileFromGetRow(&latest), nil
	}

	fresh, err := r.q.GetUserByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("adapter: 回读会员 %d 资料失败: %w", userID, err)
	}
	return identityProfileFromGetRow(&fresh), nil
}

// identityProfileUnchanged 判断「0 行受影响」是否只是一次空改动。
//
// 判据是「当前行仍是本次 CAS 的基准，且请求要写的值与它一致」：
//   - 基准不符 → 期间有人改过，是真正的并发冲突；
//   - 基准相符但请求值与当前值不同 → 说明 UPDATE 本应命中却没有（连接/事务
//     异常），同样不能当成功；
//   - 两者都相符 → 空改动，按成功处理。
//
// base 取调用方**开始处理前**读到的那一行；这里把它与回读结果逐项比较。
func identityProfileUnchanged(latest, base *dbgen.GetUserByIDRow, patch identity.ProfilePatch) bool {
	if latest.DisplayName != base.DisplayName || latest.Company != base.Company ||
		latest.Email != base.Email || latest.Phone != base.Phone {
		return false
	}
	if patch.DisplayName != nil && *patch.DisplayName != latest.DisplayName {
		return false
	}
	if patch.Company != nil && *patch.Company != latest.Company {
		return false
	}
	return true
}

// identityOptionalString 把「nil = 不变」翻译成 SQL NULL。
//
// **空串不是 NULL**：`display_name = ""` 是「清空昵称」这一合法操作，
// 若也翻译成 NULL，用户就永远清不掉自己的昵称。
func identityOptionalString(v *string) sql.NullString {
	if v == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *v, Valid: true}
}

// identityProfileFromRow 把 identity_users 行搬成脱敏资料视图。
//
// 只映射 UserProfile 需要的列：password_hash / id_card_encrypted / real_name
// 一律不进这个视图（前端缓存与日志都不该看到它们）。
//
// 单独定义一个扫描目标类型而不是直接吃 dbgen 的行结构体：GetUserByIDRow 与
// IdentityUser 字段相同但类型不同，逐字段搬运比在两个生成类型之间做转换更直白，
// 也让「哪些列被映射了」一眼可查。
type identityProfileRow struct {
	ID                  uint64
	Account             string
	Email               sql.NullString
	Phone               sql.NullString
	PhoneMasked         sql.NullString
	DisplayName         string
	CustomerType        string
	MemberLevelID       sql.NullInt64
	VerificationStatus  int8
	VerificationMessage string
	Status              int8
	CreatedAt           time.Time
}

// identityProfileFromRow 把扫描行搬成脱敏资料视图。
func identityProfileFromRow(row *identityProfileRow) *identity.UserProfile {
	return &identity.UserProfile{
		ID:                  row.ID,
		Account:             row.Account,
		DisplayName:         row.DisplayName,
		CustomerType:        identity.CustomerType(row.CustomerType),
		MemberLevelID:       identityNullToUint64Ptr(row.MemberLevelID),
		Email:               identityNullToStringPtr(row.Email),
		PhoneMasked:         identityNullToStringPtr(row.PhoneMasked),
		VerificationStatus:  identity.VerificationStatus(row.VerificationStatus),
		VerificationMessage: row.VerificationMessage,
		Status:              identity.UserStatus(row.Status),
		CreatedAt:           row.CreatedAt,
	}
}

// identityProfileFromGetRow 把 GetUserByID 的行搬成脱敏资料视图。
func identityProfileFromGetRow(row *dbgen.GetUserByIDRow) *identity.UserProfile {
	return identityProfileFromRow(&identityProfileRow{
		ID:                  row.ID,
		Account:             row.Account,
		Email:               row.Email,
		Phone:               row.Phone,
		PhoneMasked:         row.PhoneMasked,
		DisplayName:         row.DisplayName,
		CustomerType:        row.CustomerType,
		MemberLevelID:       row.MemberLevelID,
		VerificationStatus:  row.VerificationStatus,
		VerificationMessage: row.VerificationMessage,
		Status:              row.Status,
		CreatedAt:           row.CreatedAt,
	})
}

// ─────────────────────────────────────────────────────────────
// 管理端会员列表
// ─────────────────────────────────────────────────────────────

// ListUsers 分页列出会员并返回同条件的总数。
//
// 契约要求（见 identity.UserDirectory 注释）：真正应用所有非 nil 过滤条件；
// 软删行不出现；只返回脱敏列。三条都落在 SQL 与参数构造里，本层不做事后裁剪
// ——事后裁剪会让 total 与 items 的过滤条件不一致，分页出现「最后一页为空」。
func (r *IdentityProfileRepo) ListUsers(ctx context.Context, q identity.UserListQuery) ([]identity.UserSummary, int64, error) {
	if r == nil || r.db == nil || r.q == nil {
		return nil, 0, errIdentityProfileNotReady
	}
	params, err := identityListUsersParams(q)
	if err != nil {
		return nil, 0, err
	}

	total, err := r.q.CountUsersForAdmin(ctx, dbgen.CountUsersForAdminParams{
		Status:       params.Status,
		CustomerType: params.CustomerType,
		Keyword:      params.Keyword,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计管理端会员失败: %w", err)
	}
	if total == 0 {
		return []identity.UserSummary{}, 0, nil
	}

	rows, err := r.q.ListUsersForAdmin(ctx, params)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询管理端会员失败: %w", err)
	}
	out := make([]identity.UserSummary, 0, len(rows))
	for i := range rows {
		out = append(out, *identitySummaryFromRow(&rows[i]))
	}
	return out, total, nil
}

// identityListUsersParams 把域查询条件翻译成生成查询的参数。
//
// 分页参数由 handler 的 clampPage 保证在 int32 内，但本适配器也可能被装配层
// 直接调用，因此仍做一次范围检查（理由见 notification_admin.go 的 pageArgs）。
func identityListUsersParams(q identity.UserListQuery) (dbgen.ListUsersForAdminParams, error) {
	lim, off, err := identityListPageArgs(q.Limit, q.Offset)
	if err != nil {
		return dbgen.ListUsersForAdminParams{}, err
	}
	params := dbgen.ListUsersForAdminParams{Limit: lim, Offset: off}
	if q.Status != nil {
		params.Status = sql.NullInt16{Int16: int16(*q.Status), Valid: true}
	}
	if q.CustomerType != nil {
		if !q.CustomerType.Valid() {
			return dbgen.ListUsersForAdminParams{}, errs.Newf(
				errs.CodePLTValidationFailed, "客户类型非法：%q", string(*q.CustomerType))
		}
		params.CustomerType = sql.NullString{String: string(*q.CustomerType), Valid: true}
	}
	if keyword := strings.TrimSpace(q.Keyword); keyword != "" {
		params.Keyword = sql.NullString{
			String: "%" + identityEscapeLike(keyword) + "%",
			Valid:  true,
		}
	}
	return params, nil
}

// identitySummaryFromRow 把列表行搬成脱敏视图。
//
// EmailMasked 恒为 nil：`identity_users` 没有 email_masked 列，而完整邮箱属于
// PII——宁可字段缺省（响应里是 null）也不把明文邮箱放进列表响应。
func identitySummaryFromRow(row *dbgen.ListUsersForAdminRow) *identity.UserSummary {
	return &identity.UserSummary{
		ID:                 row.ID,
		Account:            row.Account,
		DisplayName:        row.DisplayName,
		CustomerType:       identity.CustomerType(row.CustomerType),
		MemberLevelID:      identityNullToUint64Ptr(row.MemberLevelID),
		PhoneMasked:        identityNullToStringPtr(row.PhoneMasked),
		EmailMasked:        nil,
		VerificationStatus: identity.VerificationStatus(row.VerificationStatus),
		TotalSalesCents:    row.TotalSalesCents,
		Status:             identity.UserStatus(row.Status),
		CreatedAt:          row.CreatedAt,
	}
}

// identityEscapeLike 转义 LIKE 通配符，使关键字按字面量匹配。
//
// 顺序要紧：先转义转义符自身，再转义 `%` 与 `_`，否则会产生二次转义。
func identityEscapeLike(s string) string {
	return strings.NewReplacer(
		identityLikeEscapeChar, identityLikeEscapeChar+identityLikeEscapeChar,
		"%", identityLikeEscapeChar+"%",
		"_", identityLikeEscapeChar+"_",
	).Replace(s)
}

// identityListPageArgs 校验分页参数。
//
// limit 必须 ≥ 1（LIMIT 0 会让列表永远为空，看起来像数据丢了），offset 不能
// 为负。入参类型本身已是 int32（与 handler 的 clampPage 一致），因此这里不需要
// 再做上界转换——超出 int32 的值在调用方赋值时就已经不可能出现。
func identityListPageArgs(limit, offset int32) (lim, off int32, err error) {
	if limit <= 0 {
		return 0, 0, fmt.Errorf("adapter: 会员列表 limit 必须为正，实际 %d", limit)
	}
	if offset < 0 {
		return 0, 0, fmt.Errorf("adapter: 会员列表 offset 不能为负，实际 %d", offset)
	}
	return limit, offset, nil
}
