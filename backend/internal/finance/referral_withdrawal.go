package finance

// referral_withdrawal.go —— 管理端推荐提现审批队列（只读）。
//
// # 域归属
//
// 提现单据在 `referral_referral_withdrawals`，但**审批是财务动作**：
// 通过与驳回都要动推荐账户的四个余额列（`internal/finance/referral.go` 的
// `ReferralService` 已认领这块资金真源，见 doc.go 不变量第 7 条）。
// 若把端点放在独立 referral 域，审批要跨域两次桥接（状态机 + 资金），
// 与本仓库「域之间不互相 import、跨域经 cmd/adapter」的硬规则相抵触却无收益。
// 因此本文件归 finance；同契约下的只读列表属于运营查询，同样归财务后台。
//
// # 本批交付范围（只读）
//
//	GET /api/v1/admin/referral_withdrawals   分页列表
//
// 同契约的 4 个写端点**未实现**，原因是阻塞性的：
//
//	POST .../{id}/approve              改待提取→已提取（+ balance 方式转现金）
//	POST .../{id}/reject               待提取→可提现
//	POST .../{id}/payment_confirmations 回填凭证、状态→已打款
//	POST .../{id}/payment_failures      已提取→可提现
//
// 四者都要改 `referral_referral_accounts` 的四列，而**该表不存在**：
// db/migrations 全目录 `grep "CREATE TABLE referral"` 只命中
// account_logs / rewards / withdrawals 三张，000021_referral.up.sql:38-42
// 已明确记录「referral_accounts 未建、需单独补迁移」。
//
// 没有真源表就没有行锁、没有 version 乐观锁、没有四列的非负 CHECK。
// 在这种情况下实现写端点，只能得到「提现单状态变了、余额一分没动」——
// 那是比 404 严重得多的资金事故（用户会看到「已通过」但可提现余额没变）。
// 因此本批只交付只读列表，写端点保持在 `x-implemented: false`，
// 缺口与所需列在任务报告的 `needsMigration` 中逐列登记。
//
// # 与会员端（referral 域）的分工
//
// 会员端 `GET /client/referral/withdrawals` 由 `internal/referral` 实现
// （按 user_id 过滤、归属校验写进 SQL）。管理端是**全站**查询、列集更多
// （operator / paid_at / processed_at），且必须「待审优先」排序 —— 两侧共用
// 一条查询会让归属约束退化为「调用方记得传 user_id」。所以各写各的语句。
//
// # 状态映射（本文件最容易搞错的一条）
//
// 契约枚举：pending / approved / paid / rejected / failed
// DB 序号： 0 待处理 / 1 已通过 / 2 已拒绝 / 3 已打款 / 4 打款失败
//
// **0、1 一致，2 与 3 互换**。按序号直传会把「已拒绝」渲染成「已打款」，
// 资金语义完全反了。本文件因此只做**按名字**的双向映射，且筛选值必须
// 经 `ReferralWithdrawalStatusDBValue` 转成 DB 序号后才进 SQL。
//
// # 装配（协调者收口时三处同改，缺一即启动失败）
//
// 路由挂在独立的 `MountAdminReferralWithdrawals` 上，**不在 `MountAdmin` 里**：
// `cmd/api` 的 `verifyRouteTable` 会双向核对 `apiRoutes` 表与 chi 注册结果，
// 任一方向不匹配都在启动期 panic。本批不得改 `cmd/api/routes.go`，
// 因此若现在就并入 MountAdmin，整台服务起不来（详见该方法注释）。

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// 提现状态的契约取值（openapi `ReferralWithdrawal.status`）。
const (
	WithdrawalStatusPending  = "pending"
	WithdrawalStatusApproved = "approved"
	WithdrawalStatusPaid     = "paid"
	WithdrawalStatusRejected = "rejected"
	WithdrawalStatusFailed   = "failed"
)

// 提现状态的 DB 取值（000021_referral.up.sql:170 的列注释与 ck_withdrawal_status）。
//
// **2 是「已拒绝」而 3 是「已打款」**：与契约枚举顺序不同，见文件头。
const (
	referralWithdrawalStatusPendingDB  int8 = 0
	referralWithdrawalStatusApprovedDB int8 = 1
	referralWithdrawalStatusRejectedDB int8 = 2
	referralWithdrawalStatusPaidDB     int8 = 3
	referralWithdrawalStatusFailedDB   int8 = 4
)

// referralWithdrawalStatusToAPI 是 DB → 契约（按名字，不按序号）。
//
// 映射表里查不到的越界值（CHECK 之前写入的行）由
// `ReferralWithdrawalStatusFromDB` 原样回显 DB 值字符串。
var referralWithdrawalStatusToAPI = map[int8]string{
	referralWithdrawalStatusPendingDB:  WithdrawalStatusPending,
	referralWithdrawalStatusApprovedDB: WithdrawalStatusApproved,
	referralWithdrawalStatusRejectedDB: WithdrawalStatusRejected,
	referralWithdrawalStatusPaidDB:     WithdrawalStatusPaid,
	referralWithdrawalStatusFailedDB:   WithdrawalStatusFailed,
}

// referralWithdrawalStatusFromAPI 是契约筛选值 → DB 序号。
//
// ok=false 表示筛选值不在枚举内，由服务层返回 422（`REF_STATUS_INVALID`）。
// 不返回 0：那会把「筛 rejected」静默变成「筛 pending」。
var referralWithdrawalStatusFromAPI = map[string]int8{
	WithdrawalStatusPending:  referralWithdrawalStatusPendingDB,
	WithdrawalStatusApproved: referralWithdrawalStatusApprovedDB,
	WithdrawalStatusPaid:     referralWithdrawalStatusPaidDB,
	WithdrawalStatusRejected: referralWithdrawalStatusRejectedDB,
	WithdrawalStatusFailed:   referralWithdrawalStatusFailedDB,
}

// ReferralWithdrawalStatusDBValue 把契约状态值解析成 DB 序号。
//
// 导出给 `cmd/adapter` 与测试用：适配器拿到的 `*int8` 必须已经是 DB 序号，
// 不允许在适配器里再做一次映射（两份映射迟早分叉）。
func ReferralWithdrawalStatusDBValue(apiStatus string) (int8, bool) {
	v, ok := referralWithdrawalStatusFromAPI[apiStatus]
	return v, ok
}

// ReferralWithdrawalStatusFromDB 把 DB 序号映射成契约状态值。
//
// **未知序号原样返回 DB 值的字符串**（"5"），不是空串、不是 pending。
//
// 为什么不是空串/null：契约 `ReferralWithdrawal.status` 是 **required** 字段，
// 渲染 null 直接违反契约（生成的前端类型是 `status: string`，不是可空）。
// 为什么不是 pending：编一个看似合理的状态会让运营把「数据异常」当成
// 「还在排队」，从而对一个终态单据重复审批。原样回显 DB 值让异常暴露在
// 运营眼前，同时契约的必填约定仍然成立。这与 `internal/referral/model.go`
// 的 `rewardStatusToAPI` 取舍一致（同一类问题的同一答案）。
func ReferralWithdrawalStatusFromDB(status int8) string {
	if v, ok := referralWithdrawalStatusToAPI[status]; ok {
		return v
	}
	return strconv.FormatInt(int64(status), 10)
}

// 提现单不存在的哨兵错误**本批不提供**：写端点落地前没有任何按 id 读单据的路径，
// 先摆一个没人返回的哨兵只会让适配器误以为「不存在」已被处理过。写端点同批引入。

// ReferralWithdrawal 是一条推荐提现单（管理端视图）。
//
// **不含完整收款账号**：`account_no` 只在适配器内用于脱敏，脱敏结果才进本结构体。
// **不含 account_name**：完整收款人姓名是 PII，契约也没有该字段。
type ReferralWithdrawal struct {
	ID          uint64
	UserID      uint64
	AmountCents int64
	// Method 收款方式：balance（转余额）/ alipay（线下打款）。
	Method string
	// AlipayAccountMasked 收款账号脱敏值；method=balance 或账号为空时为空串。
	AlipayAccountMasked string
	// Status 是契约状态值（已从 DB 序号映射）。
	//
	// 未知序号是 DB 值的字符串（如 "5"），不是空串：契约把 status 标为
	// required，输出 null 会让生成的前端类型（`status: string`）与实际不符。
	// 见 `ReferralWithdrawalStatusFromDB`。
	Status string
	// RejectReason 驳回/失败原因。DB 无独立列，取 `remark`
	// （旧系统同口径：驳回原因写进 remark，见 ReferralService.php:1479）。
	RejectReason string
	// VoucherNo 打款凭证号（DB `payment_no`）；空串表示未回填。
	VoucherNo string
	// ReviewerName 审核人（DB `operator`，管理员用户名快照）；空串表示无。
	//
	// 契约字段名是 reviewer_name，但 DB 没有独立姓名列——这是「契约有、
	// schema 无」的既有缺口，与 referral 域的实现口径一致，不新增列。
	ReviewerName string
	CreatedAt    time.Time
	// PaidAt 实际打款时间；nil 表示未打款。
	PaidAt *time.Time
}

// ReferralWithdrawalQuery 是管理端提现列表的查询条件。
type ReferralWithdrawalQuery struct {
	// Status 是**契约状态值**（pending/approved/…）；空串表示不过滤。
	//
	// 服务层负责把它翻译成 DB 序号；仓储层只接受号码形态（见
	// `ReferralWithdrawalRepository.List` 的 statusDB 参数），避免两处映射。
	Status string
	Limit  int
	Offset int
}

// ReferralWithdrawalRepository 是管理端提现列表的持久化契约（只读）。
type ReferralWithdrawalRepository interface {
	// List 返回一页提现单与总数。
	//
	// statusDB 为 nil 表示不过滤。**实现方不得自行把契约枚举转成 DB 序号**：
	// 那会让状态映射存在两份，而这两份一旦分叉，正确性没有任何测试能兜住。
	List(ctx context.Context, statusDB *int8, limit, offset int) ([]ReferralWithdrawal, int64, error)
}

// ReferralWithdrawalService 是管理端提现审批队列的查询用例。
type ReferralWithdrawalService struct {
	repo ReferralWithdrawalRepository
}

// NewReferralWithdrawalService 构造；nil 仓储直接拒绝（fail-closed）。
func NewReferralWithdrawalService(repo ReferralWithdrawalRepository) (*ReferralWithdrawalService, error) {
	if repo == nil {
		return nil, errors.New("finance: ReferralWithdrawalRepository 不能为 nil（提现列表必须有存储）")
	}
	return &ReferralWithdrawalService{repo: repo}, nil
}

// List 分页列出提现单。
//
// 校验顺序（全部在发 SQL 之前）：
//  1. 分页范围：limit 1..MaxQueryLimit、offset >= 0。越界返回 422 而不是夹取——
//     夹取会让「我要第 0 页」静默变成「第 1 页」，调用方以为看到了全量。
//  2. status 过滤值必须在契约枚举内（`REF_STATUS_INVALID`，422）。
func (s *ReferralWithdrawalService) List(
	ctx context.Context, q *ReferralWithdrawalQuery,
) ([]ReferralWithdrawal, int64, error) {
	if q == nil {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "查询条件不能为 nil")
	}
	if q.Limit < 1 || q.Limit > MaxQueryLimit || q.Offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "无效的分页范围")
	}

	var statusDB *int8
	if raw := strings.TrimSpace(q.Status); raw != "" {
		v, ok := ReferralWithdrawalStatusDBValue(raw)
		if !ok {
			return nil, 0, errs.Newf(errs.CodeREFStatusInvalid,
				"status 只能是 pending / approved / paid / rejected / failed，收到 %q", raw).
				WithFields(errs.FieldError{Field: "status", Message: "不支持的提现状态"})
		}
		statusDB = &v
	}

	items, total, err := s.repo.List(ctx, statusDB, q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []ReferralWithdrawal{}
	}
	return items, total, nil
}

// 按 id 读单条提现单的用例**本批不提供**：`db/queries/finance/referral_withdrawals.sql`
// 只登记了列表与计数，契约里也没有 `GET /admin/referral_withdrawals/{id}`。
// 写端点落地时同批补查询 + 用例 + 适配器，避免留一个没有数据源的方法。

// ── HTTP ────────────────────────────────────────────────────────────────

// referralWithdrawalDTO 是 `ReferralWithdrawal` 契约的对外表示。
//
// 约定与 finance 其它 DTO 一致：ID 十进制字符串、金额整数分、空值渲染 null。
//
// **status 不是指针**：契约把它列为 required（`ReferralWithdrawal.required`
// 包含 status），生成的前端类型是 `status: string`。用 `*string` 会在数据异常时
// 输出 null，让前端的类型与实际不符（运行时才炸）。未知 DB 值由
// `ReferralWithdrawalStatusFromDB` 原样转成字符串。
type referralWithdrawalDTO struct {
	ID                  string  `json:"id"`
	AmountCents         int64   `json:"amount_cents"`
	Status              string  `json:"status"`
	AlipayAccountMasked *string `json:"alipay_account_masked"`
	RejectReason        *string `json:"reject_reason"`
	VoucherNo           *string `json:"voucher_no"`
	ReviewerName        *string `json:"reviewer_name"`
	CreatedAt           string  `json:"created_at"`
	PaidAt              *string `json:"paid_at"`
}

// newReferralWithdrawalDTO 把域模型映射为响应 DTO。
func newReferralWithdrawalDTO(w *ReferralWithdrawal) referralWithdrawalDTO {
	var paidAt *string
	if w.PaidAt != nil {
		v := formatTime(*w.PaidAt)
		paidAt = &v
	}
	return referralWithdrawalDTO{
		ID:                  formatID(w.ID),
		AmountCents:         w.AmountCents,
		Status:              w.Status,
		AlipayAccountMasked: optString(w.AlipayAccountMasked),
		RejectReason:        optString(w.RejectReason),
		VoucherNo:           optString(w.VoucherNo),
		ReviewerName:        optString(w.ReviewerName),
		CreatedAt:           formatTime(w.CreatedAt),
		PaidAt:              paidAt,
	}
}

// handleAdminListReferralWithdrawals 处理 GET /admin/referral_withdrawals。
//
// 身份：仅管理端（`requireAdmin`）；不接受任何 user_id 过滤参数——契约没有，
// 出现即视为调用方误用（本层不静默忽略，交给 ParsePage 之前的显式检查）。
func (h *Handler) handleAdminListReferralWithdrawals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.referralWithdrawals == nil {
		h.writeError(w, r, errs.New(errs.CodePLTNotFound, "推荐提现列表尚未接线"))
		return
	}

	page, err := httpx.ParsePage(r, adminLedgerDefaultPageSize, nil)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	page = clampPage(page)

	// user_id 不在契约里：显式拒绝而不是忽略，理由同 client 流水端
	// （http.go 文件头：静默忽略会让「筛选没生效」变成难查的线上问题）。
	if raw := strings.TrimSpace(r.URL.Query().Get(fieldUserID)); raw != "" {
		h.writeError(w, r, errs.New(errs.CodePLTValidationFailed,
			"该端点不接受 user_id，提现列表是全站视图").
			WithFields(errs.FieldError{Field: fieldUserID, Message: "该参数不受支持"}))
		return
	}

	items, total, err := h.referralWithdrawals.List(ctx, &ReferralWithdrawalQuery{
		Status: r.URL.Query().Get("status"),
		Limit:  page.PageSize,
		Offset: page.Offset(),
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}

	out := make([]referralWithdrawalDTO, 0, len(items))
	for i := range items {
		out = append(out, newReferralWithdrawalDTO(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, pageTotal(total), out, r))
}
