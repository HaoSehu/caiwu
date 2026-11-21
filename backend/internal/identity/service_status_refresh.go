// service_status_refresh.go —— 管理端「批量刷新服务状态」
// （`POST /admin/identity/users/{id}/services/refresh_statuses`）。
//
// # 契约形状
//
//	POST /api/v1/admin/identity/users/{id}/services/refresh_statuses
//	202 {accepted, rejected, rejected_service_ids}
//
// 契约的描述只有一句「异步拉取上游状态；返回受理结果与失败服务清单」。
// 三个数字/清单的语义因此必须由本文件钉死：
//
//	accepted              本次**新受理**的服务数
//	rejected              请求里**未被受理**的服务数
//	rejected_service_ids  rejected 对应的成员 ID（与 rejected 等长且同序）
//
// # 为什么不做成同步刷新
//
// 旧实现（`HandlesAdminUserServices::refreshServiceStatuses` →
// `ServiceStatusSyncService::syncServices`）是**同步**的：一次请求内逐台
// 调上游，超时与限流都会让它变成几十秒的长请求，而管理端 UI 只想要
// 「点了之后过一会儿去看」。
//
// 本实现按契约的「异步」语义落地：请求只做「校验 + 登记」，真正的上游
// 拉取交给后台任务。这样有三条好处，都是同步实现做不到的：
//   - 单次请求是**常数时间**，不会因为某个上游挂住而拖死管理端；
//   - 同一批服务重复点击由幂等键合并（见 `dedupe`），不会把上游打成雪崩；
//   - 失败清单在**受理阶段**就能给出（归属不符 / ID 不存在），而不是
//     让运营等 30 秒后拿到一个含义模糊的 500。
//
// # 为什么「受理」不等于「成功」
//
// 202 的含义是「我已记下这件事」。本文件**不**保证上游拉取最终成功：
// 那取决于注入的 `ServiceStatusProber` 实现（见其契约），失败会落在
// `platform_background_tasks.error` 里，由运维的队列页面查看。
// 把它做成 200 + 「全部成功」会是彻头彻尾的谎话——上游还没被调用。
//
// # 幂等
//
// 去重键由「会员 ID + 排序后的服务 ID 集合」构成：同一批服务连续点两次，
// 第二次会**复用**仍在 pending/running 的任务（`background.Service.Create`
// 的既有语义），而不产生第二条任务。这是「幂等」在这里的全部含义——
// **不是**「两次都返回同一个 accepted 数字」：第二次实际上什么都没新受理，
// accepted 如实为 0，这对运营是更有用的信息（说明上次那批还在跑）。
//
// # 限流
//
// 按**管理员 ID** 计数，不按 IP：同一办公网出口后的多个运营会互相挤占配额，
// 而本端点的滥用面是「有人写个循环狂点」，主体是管理员会话。
// 与 `mfa_http.go` 的 `allowKey` 同一裁决。
package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// 批量刷新的数量上限（对齐旧库 `RefreshUserServiceStatusesRequest` 的
// `service_ids: array|min:1|max:50`）。
//
// 上限 50 不是形式主义：每次受理都会创建一条后台任务，一次上千条会让
// 队列表在几秒内膨胀到无法用页面查看，也会让上游在任务执行时同时被
// 几十个并发请求打到。
const (
	minRefreshServiceIDs = 1
	maxRefreshServiceIDs = 50
)

// refreshStatusesLimit 是本端点的限流策略。
//
// 30 次 / 5 秒（每次 167ms 补一个令牌）：运营手点远低于这个频率，
// 而脚本狂点会立刻被挡。与 `ratelimit.AdminWrite` 同量级，但独立一个
// 策略——批次端点比普通管理端写更贵（每条都要建任务）。
var refreshStatusesLimit = ratelimit.Limit{Burst: 30, Interval: 5 * time.Second / 30}

// ErrServiceStatusProberUnavailable 表示上游状态探测能力未接线。
//
// 对外 503（不是 500）：这是**装配缺口**，不是服务端 bug，也不是请求错误。
// 与 `cmd/api/routes.go` 的 `unwiredGate` 同一语义——那条机制按路由表
// 回 503，而本端点由装配层决定是否挂载；这条哨兵是 handler 内部的
// 第二道保险（避免把 nil prober 当成「探测返回空」）。
var ErrServiceStatusProberUnavailable = errors.New("identity: 上游状态探测能力未接线")

// ServiceStatusProber 是「拉取服务上游状态并落库」的能力。
//
// # 为什么是消费方接口
//
// 上游状态探测属于 provisioning/upstream 域（`internal/provisioning/model.go`
// 明确写着「把上游状态翻译成 catalog ServiceStatus 是同步服务的职责」），
// 而那个同步服务在本批次**尚未实现**。identity 不 import 那些域，
// 也不假装探测已经发生。
//
// # 实现方要求（写进契约而不是靠注释约定）
//
//   - **幂等**：同一 serviceID 在短时间内被调用两次，第二次不得产生
//     额外副作用（上游拉取是只读的，但落库与通知不是）；
//   - **必须真的写库**：探测结果要落到 `catalog_services.status`
//     （及其它上游状态列）。只读不写会让「刷新」变成「看了一眼」；
//   - 单台失败**不得**让整批失败：返回 per-service 结果，由后台任务
//     汇总成 `platform_background_tasks.result_json`。
type ServiceStatusProber interface {
	// ProbeServiceStatuses 拉取并落库一批服务的上游状态。
	//
	// 返回每个服务的探测结果（与入参同长、同序）；实现**不得**因为
	// 某一条失败而返回 error——只有「整批都无法开始」（例如数据库不可用）
	// 才返回 error。
	ProbeServiceStatuses(ctx context.Context, userID uint64, serviceIDs []uint64) ([]ServiceProbeResult, error)
}

// ServiceProbeResult 是单台服务的探测结果。
type ServiceProbeResult struct {
	ServiceID uint64
	// Probed 报告是否真的调到了上游。false 表示跳过（例如该服务没有
	// 上游绑定），此时 Reason 说明原因。
	Probed bool
	// Changed 报告落库值是否发生了变化（幂等性让「没变化」成为常态）。
	Changed bool
	// Reason 是跳过或失败的原因（供 result_json 展示）；成功且无变化时为 nil。
	Reason *string
}

// ServiceStatusRefreshStore 是「受理登记」的持久化契约。
//
// 用后台任务表承载，而不是新建一张「刷新记录表」：
// 后台任务的语义（pending → running → completed/failed，带 payload/result/
// error、去重键、进度）恰好就是「异步刷新」需要的全部，而表已经存在
// （000043）。新建一张表需要在 `db/migrations/**` 加文件——本批次禁止。
type ServiceStatusRefreshStore interface {
	// AssertServicesOwnedBy 校验每个 serviceID 都属于该会员，返回**不属于**
	// 的那些 ID（保持入参顺序）。
	//
	// 错误的语义：数据库故障返回 error；「不属于」不是 error，而是返回值。
	// 把「越权」当成 error 会让 handler 把它映射成 500 或 404，而正确的
	// 处置是**在受理清单里剔除它**并如实回给运营。
	AssertServicesOwnedBy(ctx context.Context, userID uint64, serviceIDs []uint64) ([]uint64, error)
	// Enqueue 登记一条后台任务。
	//
	// 返回 (`taskID`, `created`, error)：`created` 为 false 表示命中了
	// 去重键、复用了仍在执行的既有任务。任务当前状态由调用方决定怎么呈现。
	Enqueue(ctx context.Context, in ServiceStatusRefreshInput) (taskID uint64, created bool, err error)
}

// ServiceStatusRefreshInput 是登记一条刷新任务的入参。
type ServiceStatusRefreshInput struct {
	UserID     uint64
	ServiceIDs []uint64
	AdminID    uint64
	// DedupeKey 由服务层按「会员 + 排序后的服务集合」算好。
	DedupeKey string
	At        time.Time
}

// ServiceStatusRefreshResult 是一次受理的结果（对应契约的 202 响应体）。
type ServiceStatusRefreshResult struct {
	Accepted int
	Rejected int
	// RejectedServiceIDs 与 Rejected 等长且同序。
	RejectedServiceIDs []uint64
	// TaskID 是本次受理对应的后台任务；0 表示未创建（全部被拒）。
	TaskID uint64
	// Reused 表示命中了去重键、复用了既有任务。
	Reused bool
}

// ServiceStatusRefreshService 是批量刷新的用例层。
type ServiceStatusRefreshService struct {
	services ServiceStatusRefreshStore
	prober   ServiceStatusProber
	now      func() time.Time
}

// NewServiceStatusRefreshService 构造服务。
//
// **prober 可为 nil**：本批次没有上游探测实现（见 `ServiceStatusProber` 的
// 说明）。nil 时 `Refresh` 直接返回 `ErrServiceStatusProberUnavailable`，
// 由 handler 映射 503——而不是「受理成功但永远没人执行」。
//
// 这与域内其它构造器的「全依赖必填」不同，理由是**能力边界**：
// users/sessions/repo 是持久化依赖，缺了就是装配 bug；prober 是
// 尚未实现的跨域能力，把它设成必填会让整个 identity 域起不来。
func NewServiceStatusRefreshService(services ServiceStatusRefreshStore,
	prober ServiceStatusProber) (*ServiceStatusRefreshService, error) {
	if services == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceStatusRefreshStore 不能为 nil（否则刷新无法登记）")
	}
	return &ServiceStatusRefreshService{services: services, prober: prober, now: time.Now}, nil
}

// ready 是零值守卫。
func (s *ServiceStatusRefreshService) ready() error {
	if s == nil || s.services == nil || s.now == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: ServiceStatusRefreshService 未初始化（必须用 NewServiceStatusRefreshService 构造）")
	}
	return nil
}

// available 报告上游探测能力是否接线。
//
// 不导出：handler 若要判断「该不该挂载」，应当看构造时注入的 Service
// 是否为 nil（那才是「端点没有实现」），而不是在请求路径上反复问
// 「能力还在不在」。能力一旦注入就不会中途消失。
func (s *ServiceStatusRefreshService) available() bool {
	return s != nil && s.prober != nil
}

// Refresh 受理一批服务的状态刷新。
//
// 处理顺序（每一步的理由都写在下面对应分支）：
//
//  1. 上游探测能力未接线 → 503（**先于**任何校验：不然运营会为了一个
//     永远不会执行的操作反复改参数）；
//  2. 归一 service_ids（去重保序、数量上下限）；
//  3. 查出不属于该会员的 ID（这些就是 rejected）；
//  4. accepted == 0 → 不建任务，直接返回（建一条空任务只会污染队列）；
//  5. 登记任务（带去重键）；命中复用则如实标记 Reused。
func (s *ServiceStatusRefreshService) Refresh(ctx context.Context, userID, adminID uint64,
	rawIDs []uint64) (*ServiceStatusRefreshResult, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "会员 ID 不能为 0")
	}
	if !s.available() {
		return nil, errs.New(errs.CodePLTInternal,
			"上游状态探测能力尚未接线，批量刷新暂不可用").WithCause(ErrServiceStatusProberUnavailable)
	}
	ids, err := normalizeRefreshServiceIDs(rawIDs)
	if err != nil {
		return nil, err
	}

	notOwned, err := s.services.AssertServicesOwnedBy(ctx, userID, ids)
	if err != nil {
		return nil, fmt.Errorf("identity: 校验服务归属失败: %w", err)
	}
	rejected := append([]uint64(nil), notOwned...)

	acceptedIDs := subtractServiceIDs(ids, notOwned)
	result := &ServiceStatusRefreshResult{
		Accepted:           len(acceptedIDs),
		Rejected:           len(rejected),
		RejectedServiceIDs: rejected,
	}
	if len(acceptedIDs) == 0 {
		// 全部被拒时不建任务：一条「没有任何服务可刷新」的任务对运营
		// 毫无价值，只会让队列页面多出一行需要人辨认的噪音。
		return result, nil
	}

	at := s.now().UTC()
	taskID, created, err := s.services.Enqueue(ctx, ServiceStatusRefreshInput{
		UserID:     userID,
		ServiceIDs: acceptedIDs,
		AdminID:    adminID,
		DedupeKey:  refreshDedupeKey(userID, acceptedIDs),
		At:         at,
	})
	if err != nil {
		return nil, fmt.Errorf("identity: 登记服务状态刷新任务失败: %w", err)
	}
	result.TaskID = taskID
	result.Reused = !created
	return result, nil
}

// normalizeRefreshServiceIDs 去重保序并校验数量与取值。
//
// **保序**而不是排序：rejected_service_ids 的「同序」承诺依赖它，
// 而运营在 UI 上勾选的顺序是他判断「哪几个被拒」的唯一线索。
// 去重必须做：同一个 ID 出现两次会让 accepted 虚高，也会让去重键不稳定。
func normalizeRefreshServiceIDs(raw []uint64) ([]uint64, error) {
	if len(raw) < minRefreshServiceIDs {
		return nil, errs.New(errs.CodePLTValidationFailed, "service_ids 不能为空").
			WithFields(errs.FieldError{Field: "service_ids", Message: "至少 1 个"})
	}
	seen := make(map[uint64]struct{}, len(raw))
	out := make([]uint64, 0, len(raw))
	for _, id := range raw {
		if id == 0 {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"service_ids 含非法值 0").
				WithFields(errs.FieldError{Field: "service_ids", Message: "含非法值 0"})
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) > maxRefreshServiceIDs {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"service_ids 最多 %d 个（去重后当前 %d）", maxRefreshServiceIDs, len(out)).
			WithFields(errs.FieldError{Field: "service_ids", Message: "超过数量上限"})
	}
	return out, nil
}

// subtractServiceIDs 返回 base 中不在 remove 里的元素（保持 base 顺序）。
func subtractServiceIDs(base, remove []uint64) []uint64 {
	if len(remove) == 0 {
		return base
	}
	drop := make(map[uint64]struct{}, len(remove))
	for _, id := range remove {
		drop[id] = struct{}{}
	}
	out := make([]uint64, 0, len(base))
	for _, id := range base {
		if _, gone := drop[id]; gone {
			continue
		}
		out = append(out, id)
	}
	return out
}

// refreshDedupeKey 构造去重键：「同一会员 + 同一批服务」在任务未完成时合并。
//
// 服务 ID **排序后**拼入：运营两次勾选的顺序可能不同（先点上面的、再点
// 下面的），不排序会让去重键不同、合并失效。排序后同一集合恒定同键。
//
// 长度受控：最多 50 个 ID（≤ 20 位十进制），加分隔符 ≈ 1KB，远低于
// `platform_background_tasks.dedupe_key` 的 VARCHAR(191)——因此这里
// **必须**先哈希，不能直接拼。用 sha256 前 32 hex（128 bit），
// 碰撞概率在「同一会员的服务批次数」量级下可忽略。
func refreshDedupeKey(userID uint64, serviceIDs []uint64) string {
	sorted := make([]uint64, len(serviceIDs))
	copy(sorted, serviceIDs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var b strings.Builder
	b.WriteString("svc_status_refresh:")
	b.WriteString(strconv.FormatUint(userID, 10))
	b.WriteByte(':')
	for i, id := range sorted {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(id, 10))
	}
	return hashDedupeKey(b.String())
}

// ── Handler ─────────────────────────────────────────────────────────────

// ServiceStatusRefreshHandlerDeps 是批量刷新端点的依赖集合。
type ServiceStatusRefreshHandlerDeps struct {
	// Base 提供 claims 解析与错误映射（与 Handler 同一份口径）。
	Base *Handler
	// Service 是用例层。**必须非 nil**：缺它该端点没有实现。
	Service *ServiceStatusRefreshService
	// Limiter 是进程内限流器；nil 时以 WARN 记录并**仍挂载**
	// （宁可少一层限流，也不要让端点凭空消失——与 mfa_http.go 同一裁决）。
	Limiter ratelimit.AllowChecker
}

// ServiceStatusRefreshHandler 是批量刷新端点的 HTTP 处理器。
type ServiceStatusRefreshHandler struct {
	base    *Handler
	svc     *ServiceStatusRefreshService
	limiter ratelimit.AllowChecker
}

// NewServiceStatusRefreshHandler 构造处理器；Base 与 Service 必填。
func NewServiceStatusRefreshHandler(deps ServiceStatusRefreshHandlerDeps) (
	*ServiceStatusRefreshHandler, error) {
	switch {
	case deps.Base == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceStatusRefreshHandlerDeps.Base 不能为 nil（否则无法解析身份）")
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"identity: ServiceStatusRefreshHandlerDeps.Service 不能为 nil（否则刷新无实现）")
	}
	return &ServiceStatusRefreshHandler{
		base: deps.Base, svc: deps.Service, limiter: deps.Limiter,
	}, nil
}

// MountAdminExtra 注册批量刷新路由（装配层负责套 `requireAuth(admin)`）。
//
// 路径参数 `{id}` 必须逐字保留：spectest 按字符串精确比对路径。
func (h *ServiceStatusRefreshHandler) MountAdminExtra(r chi.Router) {
	r.Post(refreshServiceStatusesPath, h.handleAdminRefreshUserServiceStatuses)
}

// refreshServiceStatusesPath 是路由路径（相对 /api/v1）。
const refreshServiceStatusesPath = "/admin/identity/users/{id}/services/refresh_statuses"

// refreshServiceStatusesRequest 是请求体（契约没有声明 requestBody，
// 但旧实现接受 `service_ids`）。
//
// 契约的 `adminRefreshUserServiceStatuses` 只有 responses，没有 requestBody
// ——这在旧库的实现里是必需的（`service_ids: required|array|min:1|max:50`）。
// 本实现按旧库形状接收：契约漏声明时，**以能工作的实现为准**，
// 并把补齐写进 coordinatorTodo（契约需要补 requestBody）。
type refreshServiceStatusesRequest struct {
	// ServiceIDs 用字符串数组接收：ID 对外恒为十进制字符串
	// （API-DESIGN §1.1），用 uint64 接收会让超过 2^53 的 ID 在前端已失真。
	ServiceIDs []string `json:"service_ids"`
}

// refreshServiceStatusesResponse 是 202 响应体（契约要求三个字段全在）。
type refreshServiceStatusesResponse struct {
	Accepted           int      `json:"accepted"`
	Rejected           int      `json:"rejected"`
	RejectedServiceIDs []string `json:"rejected_service_ids"`
	// TaskID 是本次受理的后台任务（契约没有该字段，但运营需要它去队列页
	// 查结果——没有它，「稍后去看」就无从查起）。
	TaskID string `json:"task_id,omitempty"`
}

// refreshStatusesBodyLimit 是请求体上限：最多 50 个 ID（每个 ≤20 位 + 引号 + 逗号）。
//
// 4 KiB 留足余量，同时挡住把大对象塞进来的误用。
const refreshStatusesBodyLimit = 4 << 10

// handleAdminRefreshUserServiceStatuses 处理
// POST /admin/identity/users/{id}/services/refresh_statuses。
//
// 顺序：鉴权 → 限流 → 解析 ID → 解析体 → 受理 → 202。
//
// 限流在**解析之后**不行：解析是纯 CPU 的廉价操作，但排在前面的理由不是
// 性能，而是「被限流的请求不应当消耗任何业务资源」——包括不查库、不建任务。
// 这里解析路径参数是必要的（限流 key 要用管理员 ID，不用会员 ID）。
func (h *ServiceStatusRefreshHandler) handleAdminRefreshUserServiceStatuses(
	w http.ResponseWriter, r *http.Request) {
	if err := h.base.requireAdmin(r.Context()); err != nil {
		h.writeError(w, r, err)
		return
	}
	adminID, err := h.adminID(r.Context())
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if !h.allow(w, r, adminID) {
		return
	}
	userID, err := pathID(r)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var body refreshServiceStatusesRequest
	if derr := httpx.DecodeJSON(w, r, &body, refreshStatusesBodyLimit); derr != nil {
		h.writeError(w, r, derr)
		return
	}
	ids, perr := parseIntIDList(body.ServiceIDs, "service_ids")
	if perr != nil {
		h.writeError(w, r, perr)
		return
	}

	// 会员存在性：路径参数指向一个不存在的会员时，正确的响应是 404，
	// 而不是「0 受理 / N 拒绝」——后者会让运营以为「这个会员的服务都不归他」。
	if _, gerr := h.base.users.Get(r.Context(), userID); gerr != nil {
		h.writeError(w, r, gerr)
		return
	}

	result, rerr := h.svc.Refresh(r.Context(), userID, adminID, ids)
	if rerr != nil {
		h.writeError(w, r, rerr)
		return
	}
	httpx.Accepted(w, newRefreshStatusesResponse(result))
}

// allow 做按管理员 ID 的限流；超限写 429（带 Retry-After）并返回 false。
func (h *ServiceStatusRefreshHandler) allow(w http.ResponseWriter, r *http.Request,
	adminID uint64) bool {
	if h.limiter == nil {
		return true
	}
	key := "identity:rl:refresh_statuses:" + idString(adminID)
	res, rlErr := h.limiter.Allow(r.Context(), key, refreshStatusesLimit)
	if rlErr != nil {
		// 限流存储故障 fail-closed：拒绝这次批量刷新（它本身是重操作）。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "限流服务暂时不可用"))
		return false
	}
	if res.Allowed {
		return true
	}
	retry := int(res.RetryAfter.Seconds())
	if retry < 1 {
		retry = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	errs.WriteProblem(w, r, errs.New(errs.CodePLTRateLimited, "请求过于频繁，请稍后重试"))
	return false
}

// adminID 读取当前管理员 ID（claims 主体）。
func (h *ServiceStatusRefreshHandler) adminID(ctx context.Context) (uint64, error) {
	c, err := h.base.claims(ctx)
	if err != nil {
		return 0, err
	}
	return subjectID(c)
}

// writeError 先处理本文件的哨兵，其余委托 base。
//
// 「探测能力未接线」必须映射成 **503** 而不是 500：那是装配缺口，
// 客户端重试没有意义，但也不是它的请求有错。errs 码表里没有 503，
// 因此这里直接写 problem，不走 errs.WriteProblem（后者会归一成 500）。
func (h *ServiceStatusRefreshHandler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrServiceStatusProberUnavailable) {
		writeProberUnavailable(w, r)
		return
	}
	h.base.writeError(w, r, err)
}

// parseIntIDList 把字符串 ID 数组解析成 uint64 切片（保序）。
//
// 空数组由**领域层**拒绝（它有自己的字段错误口径），这里只处理
// 「元素不是合法正整数」——那种情况下错误必须指向具体字段。
func parseIntIDList(raw []string, field string) ([]uint64, error) {
	out := make([]uint64, 0, len(raw))
	for _, s := range raw {
		id, err := positiveUint64(s, field)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// newRefreshStatusesResponse 把领域结果映射为 202 响应体。
func newRefreshStatusesResponse(res *ServiceStatusRefreshResult) refreshServiceStatusesResponse {
	rejected := make([]string, 0, len(res.RejectedServiceIDs))
	for _, id := range res.RejectedServiceIDs {
		rejected = append(rejected, idString(id))
	}
	dto := refreshServiceStatusesResponse{
		Accepted:           res.Accepted,
		Rejected:           res.Rejected,
		RejectedServiceIDs: rejected,
	}
	if res.TaskID != 0 {
		dto.TaskID = idString(res.TaskID)
	}
	return dto
}

// hashDedupeKey 把长去重键收敛到 `platform_background_tasks.dedupe_key`
// 的列宽（VARCHAR(191)）。
//
// 用 sha256 前 32 个十六进制字符（128 bit）：在「同一会员的刷新批次」
// 这个量级下碰撞概率可忽略，而定长输出让去重键**不可能**因服务 ID 数量
// 变化而溢出列宽（50 个 ID 直接拼接约 1KB，会以 1406 变成 500）。
//
// 与 `platform/idempotency.Fingerprint` 同一思路，但不复用它：那个
// 返回完整 64 hex 且语义是「请求体摘要」，混用会让两处口径难以分辨。
func hashDedupeKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:16])
}

// proberUnavailableDetail 是对外说明（必须让人一眼看出是装配缺口）。
//
// 与 `cmd/api/routes.go` 的 `notWiredDetail` 同措辞但**不复用**：那是
// package main 的私有常量，identity 无法 import `cmd/api`（它是 main 包）。
// 两处文案一致是为了让客户端看到同一种说法，而不是两种「服务不可用」。
const proberUnavailableDetail = "服务暂不可用：上游状态探测能力未接线"

// writeProberUnavailable 写 503 problem+json（上游探测能力未接线）。
//
// 不走 `errs.WriteProblem`：它的码表里没有 503，会把状态码归一成 500。
// 与 `cmd/api/routes.go` 的 `writeNotWired` 同一裁决——装配缺口不是
// 瞬时过载，不缓存、不给 Retry-After（重试只会放大无效流量）。
func writeProberUnavailable(w http.ResponseWriter, r *http.Request) {
	p := errs.Problem{
		Type:      errs.ProblemTypeBase + "/plt-service-unavailable",
		Title:     "服务暂不可用",
		Status:    http.StatusServiceUnavailable,
		Detail:    proberUnavailableDetail,
		Instance:  r.URL.Path,
		Code:      errs.CodePLTInternal,
		RequestID: errs.RequestIDFromContext(r.Context()),
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusServiceUnavailable)
	if err := json.NewEncoder(w).Encode(p); err != nil {
		// 响应头已发出，无法改状态码，只能记日志。
		slog.ErrorContext(r.Context(), "write prober-unavailable problem body failed",
			slog.String("error", err.Error()))
	}
}
