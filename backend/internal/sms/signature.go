package sms

// 本文件是签名（`sms_signatures`）的用例层：会员端列表/详情 + 管理端审核列表。
//
// # 对应端点
//
//	GET /api/v1/client/sms/signatures       → clientListSmsSignatures
//	GET /api/v1/client/sms/signatures/{id}  → clientGetSmsSignature
//	GET /api/v1/admin/sms/signatures        → adminListSmsSignatures
//
// 提交/修改/删除/下线/审核动作不在本文件（需要状态机写入与上游提审，
// 属于后续批次）；本文件只读。
//
// # 越权 = 404（本文件最重要的一条）
//
// 会员端所有读取都带 `user_id = ?`：他人的签名与不存在的签名在仓储层就
// 无法区分，handler 统一映射为 404。**不用 403**——403 会让攻击者凭状态码
// 枚举他人签名主键是否存在。平台预留签名（`is_platform=1, user_id=0`）不
// 出现在任何租户的列表里，也不可被 `GET /client/sms/signatures/{id}` 读到：
// 它们只作为发送时的可选签名集合（属于发送链路，不在本批）。
//
// # 状态过滤
//
// 查询参数 `status` 同时接受契约值（`pending_review`）与库值（`pending`），
// 两者映射到同一个 `SignatureStatus`（见 `ParseSignatureStatus`）。
// 未登记的值返回 422 而不是「过滤没生效」——静默忽略会让用户以为看到了
// 过滤结果。
//
// # 管理端排序
//
// 待审（`pending`）排最前，其余按 id 倒序：审核员打开页面第一眼就该是
// 待处理队列（与旧库 `SmsSignatureController::index` 一致）。

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 仓储契约
// ─────────────────────────────────────────────────────────────

// SignatureQuery 是签名列表的过滤条件（会员端与管理端共用）。
//
// `Status` / `UserID` 为 nil 表示不过滤（会员端的 UserID 由服务强制覆盖，
// 管理端缺省表示全站）。排序由仓储固定，不接受调用方指定——
// 声称支持而实际不生效的排序参数比不支持更糟。
type SignatureQuery struct {
	// UserID 仅管理端使用；会员端由 `ListOwn` 强制覆盖为当前租户。
	UserID *uint64
	Status *SignatureStatus
	Limit  int32
	Offset int32
}

// SignatureRepository 是签名的只读持久化契约。
type SignatureRepository interface {
	// List 按过滤条件分页列出签名（管理端口径，可跨租户）。
	List(ctx context.Context, q SignatureQuery) ([]Signature, error)
	// Count 统计与 List 完全同条件的总数（两者 WHERE 必须逐字一致）。
	Count(ctx context.Context, q SignatureQuery) (int64, error)
	// GetOwned 读取属于该租户的签名；无行或不属于该租户时返回
	// `ErrSignatureNotFound`（**不要**返回 (nil, nil)）。
	GetOwned(ctx context.Context, userID, signatureID uint64) (*Signature, error)
	// GetForAdmin 按 ID 读任意租户的签名（管理端详情）。
	//
	// 与 `GetOwned` 分开而不是加个 nil-able 的 userID：管理端跨租户读取是
	// 一条**独立的权限边界**，混用一个方法会让「忘记传 userID」变成越权读取。
	// 不存在返回 `ErrSignatureNotFound`。
	GetForAdmin(ctx context.Context, signatureID uint64) (*SignatureWithUser, error)
}

// SignatureWithUser 是管理端详情：签名本体 + 所属租户摘要。
//
// `User` 可为 nil（租户已删或摘要读取失败）——详情主体仍然可用，
// 不因为少一个展示字段就让整页 500。
type SignatureWithUser struct {
	Signature Signature
	User      *UserBrief
}

// UserBriefReader 批量读取会员摘要（管理端列表展示用，PII 已脱敏）。
//
// 由 `cmd/` 注入（适配器对 `identity_users` 做只读投影）；本域不 import
// identity。`GetBriefs` 必须一次查询完成（禁止 N+1）。
type UserBriefReader interface {
	GetBriefs(ctx context.Context, ids []uint64) (map[uint64]UserBrief, error)
}

// ─────────────────────────────────────────────────────────────
// 分页
// ─────────────────────────────────────────────────────────────

const (
	// 与 API-DESIGN §1.2 一致：client 默认 15、admin 默认 20、上限 100。
	clientSignaturePageSize int32 = 15
	adminSignaturePageSize  int32 = 20
	maxSignaturePageSize    int32 = 100

	// int32 饱和上限：offset 来自 int64 运算，直接转 int32 会静默回绕成负数。
	maxSignaturePage  int32 = 1<<31 - 1
	maxSignatureTotal int64 = 1<<31 - 1
)

// SignaturePage 是签名列表的分页结果。
//
// 不复用其它域的 Page 类型（域隔离），形状与 API-DESIGN §1.2 对齐。
type SignaturePage struct {
	Items      []Signature
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// AdminSignatureRow 是管理端列表的一行（签名 + 会员摘要）。
//
// `User` 为 nil 表示该行是平台预留签名（user_id=0）或会员已被物理删除：
// 展示层据此决定是否渲染会员列，而不是伪造一个空摘要。
type AdminSignatureRow struct {
	Signature Signature
	User      *UserBrief
}

// ─────────────────────────────────────────────────────────────
// 服务
// ─────────────────────────────────────────────────────────────

// SignatureService 是签名只读用例层。
type SignatureService struct {
	repo  SignatureRepository
	users UserBriefReader
}

// NewSignatureService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝。`users` 允许为 nil —— 它只服务
// 管理端列表的会员摘要；为 nil 时管理端列表仍可读，只是不附带 `user`
// （见 `ListAdmin` 的说明）。会员端读取不依赖它，因此不把它设为硬依赖
// 可以避免「会员端因为管理端依赖缺失而整体不可用」。
func NewSignatureService(repo SignatureRepository, users UserBriefReader) (*SignatureService, error) {
	if repo == nil {
		return nil, errors.New("sms: SignatureRepository 不能为 nil（服务装配缺失）")
	}
	return &SignatureService{repo: repo, users: users}, nil
}

// GetForAdmin 读任意租户的签名详情（管理端）。
//
// 会员摘要补在这里而不是仓储：仓储只管持久化，展示用的关联数据属于用例层。
// `users` 为 nil 时摘要留空，详情主体照常返回。
func (s *SignatureService) GetForAdmin(ctx context.Context, signatureID uint64) (*SignatureWithUser, error) {
	if signatureID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "签名 ID 不能为 0")
	}
	got, err := s.repo.GetForAdmin(ctx, signatureID)
	if err != nil {
		return nil, err
	}
	if s.users != nil && got.Signature.UserID != 0 {
		// 摘要读取失败不阻断详情：少一个展示字段不该让整页 500。
		if briefs, berr := s.users.GetBriefs(ctx, []uint64{got.Signature.UserID}); berr == nil {
			if b, ok := briefs[got.Signature.UserID]; ok {
				got.User = &b
			}
		}
	}
	return got, nil
}

// ListOwn 分页列出当前租户的签名。
//
// 契约上 `status` 是可选过滤；非法值在 handler 已被拦成 422，
// 这里再校验一次（服务可被其它入口调用，不能依赖上游已校验）。
func (s *SignatureService) ListOwn(ctx context.Context, userID uint64, status *SignatureStatus, page, pageSize int32) (*SignaturePage, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	if status != nil && !status.Valid() {
		return nil, errs.New(errs.CodePLTValidationFailed, "未登记的签名状态")
	}
	page, pageSize = normalizeSignaturePaging(page, pageSize, clientSignaturePageSize)

	q := SignatureQuery{
		UserID: &userID, // 强制覆盖：会员端永远只能看自己的
		Status: status,
		Limit:  pageSize,
	}
	return s.page(ctx, q, page, pageSize)
}

// GetOwned 读取属于当前租户的签名。
func (s *SignatureService) GetOwned(ctx context.Context, userID, signatureID uint64) (*Signature, error) {
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "用户 ID 不能为 0")
	}
	if signatureID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "签名 ID 不能为 0")
	}
	sig, err := s.repo.GetOwned(ctx, userID, signatureID)
	if err != nil {
		return nil, err
	}
	if sig == nil {
		return nil, ErrSignatureNotFound
	}
	return sig, nil
}

// ListAdmin 分页列出全站签名（可按租户与状态过滤），并补会员摘要。
//
// `users == nil` 时**不失败**：管理端列表的主体是签名与审核状态，
// 会员摘要是附加信息；为它整体降级会让一个展示字段拖垮审核队列。
func (s *SignatureService) ListAdmin(ctx context.Context, userID *uint64, status *SignatureStatus, page, pageSize int32) (*SignaturePage, []AdminSignatureRow, error) {
	if userID != nil && *userID == 0 {
		return nil, nil, errs.New(errs.CodePLTValidationFailed, "user_id 必须是正整数")
	}
	if status != nil && !status.Valid() {
		return nil, nil, errs.New(errs.CodePLTValidationFailed, "未登记的签名状态")
	}
	page, pageSize = normalizeSignaturePaging(page, pageSize, adminSignaturePageSize)

	q := SignatureQuery{UserID: userID, Status: status, Limit: pageSize}
	res, err := s.page(ctx, q, page, pageSize)
	if err != nil {
		return nil, nil, err
	}

	briefs, err := s.briefs(ctx, res.Items)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]AdminSignatureRow, 0, len(res.Items))
	for i := range res.Items {
		sig := res.Items[i]
		row := AdminSignatureRow{Signature: sig}
		if b, ok := briefs[sig.UserID]; ok {
			bCopy := b
			row.User = &bCopy
		}
		rows = append(rows, row)
	}
	return res, rows, nil
}

// briefs 批量取会员摘要。
//
// 读失败必须冒泡：把缺少会员的列表当成正常结果返回，会让审核员以为
// 「这个签名没有归属租户」——那是另一种事实。
func (s *SignatureService) briefs(ctx context.Context, items []Signature) (map[uint64]UserBrief, error) {
	if s.users == nil || len(items) == 0 {
		return map[uint64]UserBrief{}, nil
	}
	ids := make([]uint64, 0, len(items))
	seen := make(map[uint64]struct{}, len(items))
	for i := range items {
		id := items[i].UserID
		if id == 0 {
			continue // 平台预留签名没有租户
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return map[uint64]UserBrief{}, nil
	}
	out, err := s.users.GetBriefs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("sms: 读取会员摘要失败: %w", err)
	}
	if out == nil {
		out = map[uint64]UserBrief{}
	}
	return out, nil
}

// page 执行「计数 → 取页」的公共骨架。
//
// 越界页返回空列表而不是报错（与资源包实现一致）：用户翻到最后一页之后
// 应看到空列表，而不是参数错误页。
func (s *SignatureService) page(ctx context.Context, q SignatureQuery, page, pageSize int32) (*SignaturePage, error) {
	total, err := s.repo.Count(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("sms: 统计签名失败: %w", err)
	}
	if total < 0 {
		return nil, errs.Newf(errs.CodePLTInternal, "签名计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptySignaturePage(page, pageSize, 0), nil
	}

	offset := int64(page-1) * int64(pageSize)
	if offset >= total || offset > maxSignatureTotal {
		return emptySignaturePage(page, pageSize, total), nil
	}
	q.Offset = int32(offset) //nolint:gosec // G115: 上面已把 offset 夹在 int32 正区间

	items, err := s.repo.List(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("sms: 查询签名失败: %w", err)
	}
	if items == nil {
		items = []Signature{}
	}
	return &SignaturePage{
		Items:      items,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: signatureTotalPages(total, pageSize),
	}, nil
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// handleClientListSignatures 处理 GET /client/sms/signatures。
func (h *Handler) handleClientListSignatures(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}

	status, perr := parseSignatureStatusParam(r)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	preq, err := httpx.ParsePage(r, int(clientSignaturePageSize), signatureSortFields)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	res, err := h.signatures.ListOwn(r.Context(), userID, status,
		smsSafeInt32(preq.Page), smsSafeInt32(preq.PageSize))
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]signatureDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newSignatureDTO(&res.Items[i]))
	}

	preq.Page, preq.PageSize = int(res.Page), int(res.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, smsSafeInt(res.Total), items, r))
}

// handleClientGetSignature 处理 GET /client/sms/signatures/{id}。
func (h *Handler) handleClientGetSignature(w http.ResponseWriter, r *http.Request) {
	userID, ok := h.clientUserID(w, r)
	if !ok {
		return
	}
	if !rejectClientUserIDParam(w, r) {
		return
	}

	id, err := smsPathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	sig, err := h.signatures.GetOwned(r.Context(), userID, id)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newSignatureDTO(sig))
}

// handleAdminListSignatures 处理 GET /admin/sms/signatures。
func (h *Handler) handleAdminListSignatures(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}

	var userID *uint64
	if raw := smsTrimQuery(r, "user_id"); raw != "" {
		id, err := smsPositiveUint64(raw, "user_id")
		if err != nil {
			h.writeError(w, r, err)
			return
		}
		userID = &id
	}

	status, perr := parseSignatureStatusParam(r)
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	preq, err := httpx.ParsePage(r, int(adminSignaturePageSize), signatureSortFields)
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	res, rows, err := h.signatures.ListAdmin(r.Context(), userID, status,
		smsSafeInt32(preq.Page), smsSafeInt32(preq.PageSize))
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	items := make([]adminSignatureDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminSignatureDTO(&rows[i]))
	}

	preq.Page, preq.PageSize = int(res.Page), int(res.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, smsSafeInt(res.Total), items, r))
}

// signatureSortFields 是签名列表排序白名单。
//
// 排序由仓储固定（会员端 id 倒序；管理端待审优先 + id 倒序），因此这里
// **只放行无排序参数**的调用。之所以仍传白名单而不是 nil：`httpx.ParsePage`
// 对 `sort` 参数的校验依赖它，传 nil 会让任意 `sort` 值被接受后静默失效。
var signatureSortFields = map[string]bool{}

// parseSignatureStatusParam 解析可选的 status 过滤。
//
// 空值返回 nil（不过滤）；非法值返回 422 字段级错误，**不静默忽略**。
func parseSignatureStatusParam(r *http.Request) (*SignatureStatus, error) {
	raw := smsTrimQuery(r, "status")
	if raw == "" {
		return nil, nil
	}
	st, err := ParseSignatureStatus(raw)
	if err != nil {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "status 不是合法的签名状态：%q", raw).
			WithFields(errs.FieldError{Field: "status", Message: "未登记的签名状态"})
	}
	return &st, nil
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// signatureDTO 是签名的对外表示（对应 schema `SmsSignature`）。
//
// 字段逐字对应契约。库列 → 契约字段的投影（有损，记录在此）：
//   - `source_type` ← `channel_type`/`sign_type` 的合成：企业主体 → enterprise，
//     否则按签名类型 app / website，其余归 brand；
//   - `source_proof` ← `remark`（申请说明即资质说明）；
//   - `channel_id` 恒为 null：库里没有该列（通道由路由规则决定）；
//   - `upstream_signature_id` ← `provider_sign_id`（空串 → null）。
//
// TODO(contract): 契约把「通道类型 + 签名类型」压成单个 `source_type` 枚举，
// 而库与旧控制台是两列。写链路（提交签名）落地时需要反向映射，且会丢失
// 「个人主体」这一档。建议在契约里补回 channel_type / sign_type 两个字段，
// 再删掉本函数里的合成逻辑。
type signatureDTO struct {
	ID                  string  `json:"id"`
	Name                string  `json:"name"`
	SourceType          string  `json:"source_type"`
	SourceProof         *string `json:"source_proof"`
	Status              string  `json:"status"`
	RejectReason        *string `json:"reject_reason"`
	ChannelID           *string `json:"channel_id"`
	UpstreamSignatureID *string `json:"upstream_signature_id"`
	SubmittedAt         *string `json:"submitted_at"`
	ReviewedAt          *string `json:"reviewed_at"`
	CreatedAt           *string `json:"created_at"`
}

// newSignatureDTO 把领域签名映射为响应 DTO。
func newSignatureDTO(s *Signature) signatureDTO {
	return signatureDTO{
		ID:                  smsFormatID(s.ID),
		Name:                s.Name,
		SourceType:          signatureSourceType(s),
		SourceProof:         smsOptionalString(s.Remark),
		Status:              s.Status.ContractValue(),
		RejectReason:        smsOptionalString(s.RejectReason),
		ChannelID:           nil, // 库里没有该列；不伪造
		UpstreamSignatureID: smsOptionalString(s.ProviderSignID),
		SubmittedAt:         smsFormatOptionalTime(s.SubmittedAt),
		ReviewedAt:          smsFormatOptionalTime(s.ReviewedAt),
		CreatedAt:           smsFormatOptionalTime(s.CreatedAt),
	}
}

// adminSignatureDTO 是管理端列表项（schema `AdminSmsSignature`）。
type adminSignatureDTO struct {
	signatureDTO
	User *adminUserBriefDTO `json:"user"`
}

// newAdminSignatureDTO 映射管理端行。
func newAdminSignatureDTO(row *AdminSignatureRow) adminSignatureDTO {
	dto := adminSignatureDTO{signatureDTO: newSignatureDTO(&row.Signature)}
	if row.User != nil {
		dto.User = newAdminUserBriefDTO(row.User)
	}
	return dto
}

// adminUserBriefDTO 是会员摘要（PII 已脱敏，对应 schema `AdminUserBrief`）。
//
// **只有 phone_masked**：完整手机号没有任何管理端列表展示需求，
// 多带一列就多一份泄露面（与 billing 的 `adminUserBriefDTO` 同一口径）。
type adminUserBriefDTO struct {
	ID           string `json:"id"`
	Account      string `json:"account"`
	DisplayName  string `json:"display_name"`
	PhoneMasked  string `json:"phone_masked"`
	CustomerType string `json:"customer_type"`
}

// newAdminUserBriefDTO 映射会员摘要；手机号再过一次 `MaskPhone`。
//
// 库里的 `phone_masked` 理论上是脱敏列，但一旦被脏数据写成完整号码，
// DTO 层就是最后一道闸——这里**不信任**上游已脱敏。
func newAdminUserBriefDTO(u *UserBrief) *adminUserBriefDTO {
	return &adminUserBriefDTO{
		ID:           smsFormatID(u.ID),
		Account:      u.Account,
		DisplayName:  u.DisplayName,
		PhoneMasked:  MaskPhone(u.PhoneMasked),
		CustomerType: u.CustomerType,
	}
}

// signatureSourceType 把库里的 channel_type / sign_type 合成为契约的 source_type。
func signatureSourceType(s *Signature) string {
	switch {
	case s.ChannelType == "enterprise":
		return "enterprise"
	case s.SignType == "app":
		return "app"
	case s.SignType == "website":
		return "website"
	default:
		return "brand"
	}
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// normalizeSignaturePaging 归一化分页参数（默认值 + 上限），不报错。
func normalizeSignaturePaging(page, pageSize, defaultSize int32) (int32, int32) {
	if page < 1 {
		page = 1
	}
	if page > maxSignaturePage {
		page = maxSignaturePage
	}
	if pageSize < 1 {
		pageSize = defaultSize
	}
	if pageSize > maxSignaturePageSize {
		pageSize = maxSignaturePageSize
	}
	return page, pageSize
}

// signatureTotalPages 计算总页数（total=0 时为 0）。
func signatureTotalPages(total int64, pageSize int32) int32 {
	if total <= 0 || pageSize <= 0 {
		return 0
	}
	pages := (total + int64(pageSize) - 1) / int64(pageSize)
	if pages > maxSignatureTotal {
		return maxSignaturePage
	}
	return int32(pages)
}

// emptySignaturePage 构造空页（Items 必为非 nil，序列化成 [] 而不是 null）。
func emptySignaturePage(page, pageSize int32, total int64) *SignaturePage {
	return &SignaturePage{
		Items:      []Signature{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: signatureTotalPages(total, pageSize),
	}
}

// smsPathID 解析路径参数 `{id}`（必须是正整数）。
func smsPathID(r *http.Request) (uint64, error) {
	raw := chi.URLParam(r, "id")
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "资源 ID 必须是正整数：%q", raw).
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	return id, nil
}

// smsPositiveUint64 解析必须为正整数的查询参数。
func smsPositiveUint64(raw, field string) (uint64, error) {
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return 0, errs.Newf(errs.CodePLTValidationFailed, "%s 必须是正整数：%q", field, raw).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数"})
	}
	return v, nil
}

// smsTrimQuery 读取并去除首尾空白的查询参数。
func smsTrimQuery(r *http.Request, key string) string {
	return strings.TrimSpace(r.URL.Query().Get(key))
}

// smsSafeInt32 把 int 夹到 int32 正区间，避免 int→int32 回绕成负值。
func smsSafeInt32(n int) int32 {
	if n < 1 {
		return 1
	}
	if int64(n) > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// smsSafeInt 把 int64 总数夹到 int 区间（供 httpx.NewPage 使用）。
func smsSafeInt(n int64) int {
	if n < 0 {
		return 0
	}
	if n > int64(math.MaxInt) {
		return math.MaxInt
	}
	return int(n)
}

// smsFormatID 把内部 ID 转成对外的十进制字符串（避开 JS 精度问题）。
func smsFormatID(id uint64) string { return strconv.FormatUint(id, 10) }

// smsOptionalString 把空串转成 nil（契约里空值用 null）。
func smsOptionalString(s string) *string {
	if s == "" {
		return nil
	}
	v := s
	return &v
}

// smsFormatOptionalTime 把可空时间格式化为 RFC 3339（UTC）。
func smsFormatOptionalTime(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
