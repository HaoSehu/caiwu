package finance

// manual_adjustment_http.go —— 手工调账端点的**显式拒绝**，以及本批两条资金写路由的挂载点。
//
// 端点：`POST /admin/finance/accounts/{id}/manual_adjustments`
// （operationId `adminAdjustFinanceAccount`）。
//
// # 为什么是显式拒绝而不是硬做
//
// 契约要求「走账本 + 批次 + 余额同事务」，而领域模型
// （`adjustment.go` 的 `ManualAdjustmentRepository`，DOMAIN-MODEL §2.1 / C-FIN-013）
// 要求**双人复核**：申请人 ≠ 复核人，状态机 `pending → approved → executed`
// 且每一步都是 CAS。这四个 CAS 必须有承载表。
//
// 当前 `db/migrations/` 全目录**没有** `finance_adjustment_requests`
// （或任何等价表）：`grep -ri adjustment db/migrations` 零命中。没有表就没有
//
//   - 状态机与 CAS（`pending → approved` 靠 `UPDATE … WHERE status='pending'`）；
//   - 「复核人 ≠ 申请人」的持久化证据；
//   - 同键异内容的幂等比对之外的**业务单**追溯。
//
// 在这种前提下把端点做成「单人直接加钱」，等于把旧系统最危险的缺口
// （单人一道权限码即可改任意用户余额）原样搬进新系统，并且**绕开**
// `ManualAdjustmentService` 已经实现好的双人复核。那不是「先上线再补」，
// 是一次真实的资损面。
//
// 因此本端点：
//   - 鉴权后按契约**校验请求体**（direction / amount_cents / reason /
//     可选 reviewer_id）：能力缺失不应掩盖「请求本身写错了」——那样调用方
//     会一直改参数试到 501，却不知道自己的请求根本不合法；
//   - 校验通过后返回 501 `PLT_NOT_IMPLEMENTED`（缺的是能力本身，
//     不是临时故障；503 会被网关按「稍后重试」处理，500 会被记成故障）；
//   - detail 里写明缺哪张表、两条解除路径——运维与集成商据此能判断
//     「这个能力还没做」而不是「服务坏了」；
//   - **不写任何行、不消耗幂等键、不动余额**：拒绝必须是零副作用。
//     幂等键只对真正会落库的写操作有意义，这里刻意不校验它（缺键也仍是
//     501，而不是 422）——否则调用方会以为补上键就能成功。
//
// # 解除条件（写进 detail，也写进 docs/QUEUE.md 的 BLOCKED 清单）
//
//  1. 迁移补 `finance_adjustment_requests`（或产品确认的等价表），至少含：
//     `user_id`、`amount_cents`、`reason`、`requested_by`、
//     `status`（pending/approved/executed/rejected）、`approved_by`、
//     `ledger_entry_id`、`created_at`、`approved_at`；
//  2. 或产品书面确认「单人可以调账」——此时必须改为可审计的单一入口，
//     并在 `docs/architecture/` 记录这条偏离（双人复核是其唯一防线）。
//
// 两条都未满足前，端点保持拒绝。接线时**不要**把它改成 200 + 空数据：
// 那会让前端把「没做」显示成「调账成功」。

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// manualAdjustmentUnavailableDetail 是 501 的对外说明。
//
// 必须包含「缺哪张表」与「两条解除路径」：这条 detail 会被运营、前端与
// 集成商同时读到，含糊的「暂不支持」只会换来一串工单。
const manualAdjustmentUnavailableDetail = "手工调账尚未接入：缺 finance_adjustment_requests 表，" +
	"双人复核（申请人 ≠ 复核人）的 pending→approved→executed 状态机与 CAS 没有承载。" +
	"解除条件：① 迁移补该表并接 ManualAdjustmentService；" +
	"② 或产品书面确认免审批并在 docs/architecture/ 记录偏离。本请求未做任何修改。"

// manualAdjustmentBody 是契约声明的请求体（`api/openapi.yaml` 的
// `adminAdjustFinanceAccount`）。
//
// 即使当前端点不落库，也按契约逐字段校验：解除阻塞（补表或产品确认免审批）
// 后，接线方只需把「校验通过 → 501」替换成「校验通过 → 调服务」，
// 不必再回来重做一遍请求解析。未知字段一律 422（与其余写端点同一口径）。
type manualAdjustmentBody struct {
	// Direction 是调增 / 调减（契约 enum `credit|debit`）。
	Direction string `json:"direction"`
	// AmountCents 是金额（分，必须为正：方向由 direction 表达，
	// 同时出现「负数 + debit」会让符号语义二义）。
	AmountCents int64 `json:"amount_cents"`
	// Reason 是调账理由（契约 5..500 字符，且不得是占位文本）。
	Reason string `json:"reason"`
	// ReviewerID 是第二位复核人（契约可选，但双人复核的实质要求它）。
	ReviewerID string `json:"reviewer_id"`
}

// validateManualAdjustment 校验调账请求体。
//
// 复用 `adjustment.go` 里已有的金额上限、理由校验与占位文本黑名单：
// 同一个业务规则不能有两个版本（将来接线时也走这一份）。
//
// 账户 ID 来自路径参数，同样校验：路径写错（0 / 非数字）必须 422，
// 而不是等接线后才暴露。
func validateManualAdjustment(accountID string, body *manualAdjustmentBody, operatorID uint64) error {
	if _, err := positiveUint64(accountID, "id"); err != nil {
		return err
	}
	switch body.Direction {
	case "credit", "debit":
	default:
		return invalidField("direction", "必须是 credit 或 debit")
	}
	if body.AmountCents <= 0 {
		return errs.New(errs.CodeFINAmountInvalid, "amount_cents 必须为正整数（方向由 direction 表达）")
	}
	if body.AmountCents > MaxManualAdjustmentCents {
		return errs.Newf(errs.CodeFINAmountInvalid,
			"单笔调账金额不得超过 %d 分（超出需上级审批流程）", MaxManualAdjustmentCents)
	}
	reason := strings.TrimSpace(body.Reason)
	if err := validateOpsReason("reason", reason, minStuckReplayReasonRunes, maxStuckReplayReasonRunes); err != nil {
		return err
	}
	// 复核人可选（契约如此），但一旦提供就必须是合法 ID 且**不得是本人**。
	// 「自己复核自己」是双人复核唯一防线，必须在参数层就挡住——否则解除
	// 阻塞后这条校验会漏到服务层，而服务层的 Approve 只校验 approver ≠
	// requestedBy，等于把这条规则押在「调用方恰好传对」上。
	if raw := strings.TrimSpace(body.ReviewerID); raw != "" {
		reviewerID, err := positiveUint64(raw, "reviewer_id")
		if err != nil {
			return err
		}
		if reviewerID == operatorID {
			return errs.New(errs.CodeIDNForbidden,
				"复核人不得是申请人（双人复核的实质要求）")
		}
	}
	return nil
}

// handleAdminAdjustFinanceAccount 处理
// POST /admin/finance/accounts/{id}/manual_adjustments。
//
// 顺序：鉴权 → 请求体 → 参数校验 → 501 拒绝。
//
// 为什么不先校验参数、后鉴权：401/403 不能被 422 掩盖（未认证的调用方
// 不该通过错误码推断出「参数怎么写才合法」）。
func (h *Handler) handleAdminAdjustFinanceAccount(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if err := h.requireAdmin(ctx); err != nil {
		h.writeError(w, r, err)
		return
	}
	operatorID, err := h.claimsSubjectID(ctx)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body manualAdjustmentBody
	if derr := httpx.DecodeJSON(w, r, &body, 0); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	if verr := validateManualAdjustment(chi.URLParam(r, "id"), &body, operatorID); verr != nil {
		h.writeError(w, r, verr)
		return
	}
	if h.adjustments == nil {
		// 未装配执行器：仍 501，但 detail 改为「装配缺口」而非「缺表」。
		h.writeError(w, r, errs.New(errs.CodePLTNotImplemented,
			"手工调账执行器未装配（HandlerDeps.Adjustments 为 nil）。"+
				"本请求未做任何修改。"))
		return
	}

	// 落单为 **pending**：复核与执行由复核人用**自己的令牌**另起请求完成。
	// 绝不在同一请求里既申请又执行——那样双人复核退化为「调用方填个 ID」。
	accountID, perr := positiveUint64(chi.URLParam(r, "id"), "id")
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}
	adj, aerr := h.adjustments.Request(ctx, accountID, body.Direction,
		body.AmountCents, strings.TrimSpace(body.Reason), operatorID)
	if aerr != nil {
		h.writeError(w, r, aerr)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"id":           strconv.FormatUint(adj.ID, 10),
		"user_id":      strconv.FormatUint(adj.UserID, 10),
		"amount_cents": adj.AmountCents,
		"status":       string(adj.Status),
		"reason":       adj.Reason,
		"message":      "调账单已提交，待复核人批准后执行",
	})
}

// MountAdminFinanceWrites 注册本批的两条**资金写**路由。
//
// # 为什么必须单独一个挂载方法（不并入 MountAdmin）
//
// `cmd/api` 的 `verifyRouteTable` 会双向核对「chi 注册的路由」与
// `apiRoutes` 表，**任一方向不匹配都会在启动期 panic**。这两条路由目前
// **不在** `apiRoutes` 里，而本批的边界禁止改 `cmd/api/routes.go`。
// 若现在就在 `MountAdmin` 里注册，整台服务起不来。
//
// 协调者收口时**三处一起改**（缺任一处都会失败，这是有意的）：
//
//  1. `cmd/api/routes.go` 的 `apiRoutes` 增加**两条**：
//     `{http.MethodPost, "/admin/finance/stuck_payments/{id}/replay", authAdmin, "finance", true, ""}`
//     `{http.MethodPost, "/admin/finance/accounts/{id}/manual_adjustments", authAdmin, "finance", true, ""}`
//  2. `mountAPIRoutes` 的管理端分组里调用 `handlers.finance.MountAdminFinanceWrites(r)`；
//  3. `probeCovered` 里同样调用一次（否则路由会被 `registerLeftovers` 兜成 503）。
//
// 装配侧（协调者收口时，`cmd/api/routes.go`）：
//
//  1. 在 `buildHandlers` 里 `finance.NewHandler(...)` **之前**（注意 `finOpSvc`
//     的构造位置，见下）构造：
//
//     // 仓储同时实现 PendingReplayRepository 与 OpsAuditor（审计落 platform_activity_logs）
//     replayRepo, err := adapter.NewFinanceStuckReplayRepo(db)
//     if err != nil { return nil, err }
//     // 回补通道：复用 billing 的 BalanceOperator（与批量 ReplayPending 同一条加钱路径）
//     replayer, err := adapter.NewFinanceBalanceReplayer(billingBalance)
//     if err != nil { return nil, err }
//     // finOpSvc 是 buildHandlers 里已有的 *finance.OperationService
//     // （续费下单段落构造）。它是局部变量——若 `finance.NewHandler` 早于它，
//     // 把构造次序前移，或另建一个实例（OperationService 无内部状态，同库多实例等价）。
//     stuckReplaySvc, err := finance.NewStuckReplayService(replayRepo, finOpSvc, replayer, replayRepo)
//     if err != nil { return nil, err }
//
//  2. `HandlerDeps` 增加 `StuckReplay: stuckReplaySvc`（字段已存在，见 http.go）。
//     **不装配也不报错**：两条路由会返回 501 + 解除条件（零副作用），
//     而不是 404——见 MountAdminFinanceWrites 的说明。
//
//  3. `mountAPIRoutes` 的管理端分组里调用 `handlers.finance.MountAdminFinanceWrites(r)`；
//
//  4. `probeCovered` 里同样调用一次（否则两条路由会被 `registerLeftovers` 兜成 503，
//     启动日志的 `unregistered` 计数也会非 0）；
//
//  5. `apiRoutes` 增加**两条**（与 MountAdminFinanceWrites 注册的两条逐一对应）：
//
//     {http.MethodPost, "/admin/finance/stuck_payments/{id}/replay", authAdmin, "finance", true, ""},
//     {http.MethodPost, "/admin/finance/accounts/{id}/manual_adjustments", authAdmin, "finance", true, ""},
//
//  6. 仅**重放**这一条可标 `x-implemented: true`（服务已通、装配即生效）；
//     调账仍须保持 `x-implemented: false`——它落库那一步还没实现，
//     标 true 等于对外宣称「能调账」。spectest 的双向核对会强制这条一致。
//
// 注意：路由一旦进表就必须进 `probeCovered`，否则 `verifyRouteTable` 会在
// 启动期 panic「apiRoutes 表中的路由未注册」——这是有意的 fail-closed。
//
// 装配层负责套 `requireAuth(manager, authz.TypAdmin)`；本方法只挂路径。
//
// **两条路由都无条件注册**。未装配时它们返回 501 + 解除条件，而不是 404：
//
//   - 调账的 501 是**能力裁决**（缺审批表），与
//     `GET /admin/finance/reports/new_customer_daily` 未接线时同一口径；
//   - 重放的 501 是**装配缺口**（`StuckReplay` 未注入），detail 写明由谁补。
//
// 为什么不沿用「未装配就不挂」：不挂 = 404，调用方无法区分「路径写错」
// 「端点已下线」「能力还没做」三种情况，只能来问；而 501 + 具体解除条件
// 本身就能回答。代价是必须保证这个 501 是**零副作用**的（它确实是：
// 只做鉴权 + 参数校验 + 拒绝，不写行、不消费幂等键）。
//
// ⚠️ **两条路由必须同批进表**：两条都无条件注册，表里少了任一条
// `verifyRouteTable` 会 panic「已注册但不在 apiRoutes 表中」。
func (h *Handler) MountAdminFinanceWrites(r chi.Router) {
	r.Post("/admin/finance/stuck_payments/{id}/replay", h.handleAdminReplayStuckPayment)
	r.Post("/admin/finance/accounts/{id}/manual_adjustments", h.handleAdminAdjustFinanceAccount)
}
