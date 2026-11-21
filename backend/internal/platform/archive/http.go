package archive

// 归档批次管理端的 HTTP 层（4 个端点）。
//
// # 路由（相对 `/api/v1`）
//
//	GET  /admin/log_archives                       列表（分页）
//	GET  /admin/log_archives/{batch}/sample        抽样前 N 行
//	POST /admin/log_archives/{batch}/restore_check 只读恢复校验
//	POST /admin/log_archives/{batch}/restore_requests  请求恢复到临时库（**未接入 → 501**）
//
// 四个都在管理端挂载组内（装配层套 `requireAuth(admin)` + `captureClaims`）。
//
// restore_requests 的口径见 `restore_request.go` 文件头：校验参数与批次是否
// 存在，然后**如实 501**——不返回 202 与伪造的 task_id。
//
// # 身份边界
//
// 本批三个端点**都不按身份过滤数据**：归档是全局运维资源，没有租户维度。
// 但仍要求 claims 存在且主体是 admin——装配层的 `requireAuth` 已经拦过一次，
// 这里再验一遍是纵深防御：若将来有人把本 handler 挂到别的组（或单元测试
// 绕过中间件），缺失 claims 必须 401 而不是静默放行。
//
// 权限码（契约描述里的 `settings.view` / `database.manage`）**未校验**：
// Go 侧权限码没有常量表，`RequireScope` 至今零调用；贸然拿字符串去校验，
// 只会让所有管理员令牌都 403（他们的 scopes 来自 identity_roles.permissions，
// 而那一列的词表由旧系统 AdminPermissions.php 定义）。这是已知缺口，
// 已写入回执的 coordinatorTodo。
//
// # 错误映射
//
//	ErrBatchNotFound         → 404（PLT_NOT_FOUND）
//	ErrArtifactUnavailable   → 500（PLT_INTERNAL）+ 服务端日志含路径
//	restore_requests 合法参数 → 501（PLT_NOT_IMPLEMENTED）+ detail 写明缺什么
//	其余                     → errs.From（PLT_INTERNAL 500）
//
// 「归档物读不到」为什么用 500 而不是 503：`errs.WriteProblem` 对
// PLT_INTERNAL 会清空 detail（避免泄露实现细节），因此响应体只给一句
// 「归档物不可读，请联系运维」，**完整原因（含路径）落日志**。
// 直接手写 503 的 problem 载荷会绕开唯一错误出口，本文件的规则不允许；
// 而给 errs 新增一个「可带 detail 的 503 码」需要改 errs 包（不在本批边界）。
// 两者的差别只影响监控口径，不影响运维能否处置——日志里有全部信息。

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// Deps 是 HTTP 层的依赖。
type Deps struct {
	Service    *Service
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是归档批次的 4 个端点（3 个只读 + restore_requests）。
type Handler struct {
	svc        *Service
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps Deps) (*Handler, error) {
	switch {
	case deps.Service == nil:
		return nil, errs.New(errs.CodePLTInternal, "archive: Service 不能为 nil")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "archive: ClaimsFrom 不能为 nil（否则无法取当前管理员）")
	}
	return &Handler{svc: deps.Service, claimsFrom: deps.ClaimsFrom}, nil
}

// MountAdmin 注册 4 条管理端路由。
//
// 路径与 `apiRoutes` 表**必须**一致（装配期 `verifyRouteTable` 会比对）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/log_archives", h.list)
	r.Get("/admin/log_archives/{batch}/sample", h.sample)
	r.Post("/admin/log_archives/{batch}/restore_check", h.checkRestore)
	r.Post("/admin/log_archives/{batch}/restore_requests", h.requestRestore)
}

// ── 端点 ──────────────────────────────────────────────────────────

// list 返回归档批次分页。
func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	// 排序白名单为空：契约只声明了 page / page_size / channel，
	// 排序固定 created_at DESC（见 SQL）。传 sort 会被 ParsePage 拒绝。
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	q := BatchQuery{Channel: strings.TrimSpace(r.URL.Query().Get("channel"))}
	res, err := h.svc.List(r.Context(), q, page.Limit(), page.Offset())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	views := make([]batchView, 0, len(res.Items))
	for i := range res.Items {
		views = append(views, newBatchView(&res.Items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, res.Total, views, r))
}

// sample 读取归档批次的前 N 行。
func (h *Handler) sample(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	limit, err := parseSampleLimit(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	batch, err := batchParam(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.Sample(r.Context(), batch, limit)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	rows := res.Rows
	if rows == nil {
		rows = []map[string]any{} // 序列化成 [] 而不是 null
	}
	httpx.WriteJSON(w, http.StatusOK, sampleView{Rows: rows, Truncated: res.Truncated})
}

// checkRestore 执行只读恢复校验。
func (h *Handler) checkRestore(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	batch, err := batchParam(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	res, err := h.svc.CheckRestore(r.Context(), batch)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newRestoreCheckView(&res))
}

// requestRestore 处理 POST /admin/log_archives/{batch}/restore_requests。
//
// 顺序（顺序本身是规则）：
//
//  1. 鉴权（401 / 403）；
//  2. 路径批次号格式（422）；
//  3. 请求体（未知字段 422、JSON 语法 422）；
//  4. 请求体业务校验（标签 / 理由 / DSN 痕迹 → 422）；
//  5. **批次是否存在**（404）—— 必须先确认这一点，否则「批次不存在」会
//     被一句「尚未接入」吞掉，调用方永远不知道是自己传错了批次号；
//  6. 以上全通过 → 501 并写明缺什么。
//
// 第 5 步需要一次只读查询：它用的是本域已有的 `Service.batch`
// （`Repository.Get`），所以这里仍然只依赖 `*Service`，不新增仓储方法。
func (h *Handler) requestRestore(w http.ResponseWriter, r *http.Request) {
	if !h.requireAdmin(w, r) {
		return
	}
	batch, err := batchParam(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	var body restoreRequestBody
	if derr := httpx.DecodeJSON(w, r, &body, maxBodyBytes); derr != nil {
		errs.WriteProblem(w, r, derr)
		return
	}

	in := RestoreRequest{
		Batch:          batch,
		TargetDSNLabel: body.TargetDSNLabel,
		Reason:         body.Reason,
		// 契约 default: true —— 缺省即「只校验、不导入」。
		DryRun: body.DryRun == nil || *body.DryRun,
	}
	if verr := in.Validate(); verr != nil {
		errs.WriteProblem(w, r, verr)
		return
	}

	// 批次存在性：不存在 → 404（真实结论），存在 → 501（能力缺口）。
	if _, berr := h.svc.batch(r.Context(), batch); berr != nil {
		h.writeProblem(w, r, berr)
		return
	}
	errs.WriteProblem(w, r, errs.New(errs.CodePLTNotImplemented, in.NotWiredError().Error()))
}

// restoreRequestBody 是 `adminRequestArchiveRestore` 的请求体。
//
// `DryRun` 用指针：契约 `default: true`，缺省与显式 false 必须区分——
// 用 bool 会把「没传」当成 false（即「直接导入」），而默认值恰恰相反。
type restoreRequestBody struct {
	TargetDSNLabel string `json:"target_dsn_label"`
	Reason         string `json:"reason"`
	DryRun         *bool  `json:"dry_run"`
}

// maxBodyBytes 是本域请求体上限（64 KiB）。
//
// 请求体只有 target_dsn_label / reason / dry_run 三个小字段。64 KiB 是
// 给「将来批量请求」留的余量，同时挡住超大 body：恢复请求会被写进审计与
// 任务 payload，一个 10 MB 的 body 本身就是应当拒绝的输入。
//
// 注意这**不是**归档物大小上限（那是 `archiveMaxArtifactBytes`，在
// `cmd/adapter/archive.go`，4 GiB）：此处的 body 里没有任何文件内容。
const maxBodyBytes = 64 << 10

// ── 身份 ──────────────────────────────────────────────────────────

// requireAdmin 校验当前请求来自管理端令牌。
//
// 返回 false 时已写出错误响应，调用方直接 return。
//
// 不返回 claims：本批三个端点都不按身份过滤数据（归档是全局运维资源），
// 拿到 claims 也只会被丢弃。等到有「按操作者留痕」的端点再改成返回值。
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	c, ok := h.claimsFrom(r.Context())
	if !ok || c == nil {
		errs.WriteProblem(w, r, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息"))
		return false
	}
	if err := authz.RequireType(c, authz.TypAdmin); err != nil {
		errs.WriteProblem(w, r, err)
		return false
	}
	return true
}

// ── 参数 ──────────────────────────────────────────────────────────

// batchParam 取路径里的 `{batch}`。
//
// 空值返回 422 而非 404：这是**参数缺失/格式错**，客户端应当修正请求。
// 长度上限与 `platform_archive_batches.batch_no VARCHAR(40)` 对齐，
// 超长直接拒绝——否则会把超长字符串送进 SQL（虽然参数化不会有注入，
// 但一条 4KB 的 batch_no 查询是白送的资源消耗）。
func batchParam(r *http.Request) (string, error) {
	raw := strings.TrimSpace(chi.URLParam(r, "batch"))
	if raw == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "路径参数 batch 不能为空").
			WithFields(errs.FieldError{Field: "batch", Message: "不能为空"})
	}
	if len(raw) > 40 {
		return "", errs.New(errs.CodePLTValidationFailed, "路径参数 batch 过长").
			WithFields(errs.FieldError{Field: "batch", Message: "最多 40 个字符"})
	}
	return raw, nil
}

// parseSampleLimit 解析 `?limit=`（1..1000，默认 100）。
//
// 非法值 422 而不是回退默认：静默用默认值会让「我要 1000 行却只拿到 100」
// 变成难查的问题。
func parseSampleLimit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return SampleDefaultLimit, nil
	}
	n, err := parseInt(raw)
	if err != nil {
		return 0, errs.New(errs.CodePLTValidationFailed, "limit 必须是整数").
			WithFields(errs.FieldError{Field: "limit", Message: "必须是整数"})
	}
	if n < SampleMinLimit || n > SampleMaxLimit {
		return 0, errs.Newf(errs.CodePLTValidationFailed,
			"limit 必须在 %d..%d 之间", SampleMinLimit, SampleMaxLimit).
			WithFields(errs.FieldError{Field: "limit", Message: "超出允许范围"})
	}
	return n, nil
}

// parseInt 解析十进制整数（不接受符号与空白）。
func parseInt(s string) (int, error) {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errors.New("not an integer")
		}
		n = n*10 + int(s[i]-'0')
		if n > 1<<31 {
			return 0, errors.New("integer overflow")
		}
	}
	return n, nil
}

// ── 错误出口 ──────────────────────────────────────────────────────

// writeProblem 把领域错误映射为 problem+json。
//
// 唯一出口：所有错误都经 `errs.WriteProblem`（禁止手写错误 JSON）。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrBatchNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "归档批次不存在"))
	case errors.Is(err, ErrArtifactUnavailable):
		// 归档物不可读是**运维/存储侧**问题，不是客户端参数问题。
		// 响应体只给一个不含路径的说明（路径属内部信息），
		// 完整原因（含路径）落到日志里由运维处理。
		slog.ErrorContext(r.Context(), "archive artifact unavailable",
			slog.String("path", r.URL.Path),
			slog.String("error", err.Error()))
		errs.WriteProblem(w, r, errs.New(errs.CodePLTInternal, "归档物不可读，请联系运维"))
	default:
		errs.WriteProblem(w, r, err)
	}
}

// ── 响应 DTO ──────────────────────────────────────────────────────

// batchView 是 `LogArchiveBatch` 的对外形状。
//
// 字段与契约逐字对齐：
//
//	id / channel / status / created_at 必填；
//	row_count / size_bytes / manifest_hash 可选。
//
// `size_bytes` **恒为 0 且带 omitempty**（字段不出现）：表里没有文件大小列，
// 无来源。故意不去 stat 文件——列表一页 100 行就是 100 次冷存储 IO，
// 且归档物可能在对象存储上（stat 不可用）。宁可省略一个 optional 字段，
// 也不做一个「有时对、有时慢、有时失败」的字段。前端与生成客户端都把
// 它当 optional 处理，省略是契约内行为。
type batchView struct {
	ID           string    `json:"id"`
	Channel      string    `json:"channel"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	RowCount     int64     `json:"row_count,omitempty"`
	SizeBytes    int64     `json:"size_bytes,omitempty"`
	ManifestHash string    `json:"manifest_hash,omitempty"`
}

// newBatchView 把领域模型映射为 DTO。
func newBatchView(b *BatchRecord) batchView {
	return batchView{
		ID:        b.ID,
		Channel:   b.Channel,
		Status:    string(b.Status),
		CreatedAt: b.CreatedAt.UTC(),
		RowCount:  b.RowCount,
		// SizeBytes 无来源，保持 0（见类型注释）。
		ManifestHash: b.ManifestHash,
	}
}

// sampleView 是 `adminSampleLogArchive` 的响应体。
type sampleView struct {
	Rows      []map[string]any `json:"rows"`
	Truncated bool             `json:"truncated"`
}

// restoreTableView 是 `RestoreCheckResult.tables[]` 的元素。
type restoreTableView struct {
	Name         string `json:"name"`
	ExpectedRows int64  `json:"expected_rows,omitempty"`
	ActualRows   int64  `json:"actual_rows,omitempty"`
	OK           bool   `json:"ok"`
}

// restoreCheckView 是 `RestoreCheckResult` 的对外形状。
//
// `errors` 用 `omitempty`（契约如此），但 ok=false 时**必有内容**——
// 由服务层保证（见 CheckRestore）。空 arrays + ok=false 是缺陷，
// 已在 service 的测试里钉死。
type restoreCheckView struct {
	CheckedAt        time.Time          `json:"checked_at"`
	OK               bool               `json:"ok"`
	Checksum         string             `json:"checksum,omitempty"`
	ExpectedChecksum string             `json:"expected_checksum,omitempty"`
	Tables           []restoreTableView `json:"tables,omitempty"`
	Errors           []string           `json:"errors,omitempty"`
}

// newRestoreCheckView 把领域结论映射为 DTO。
func newRestoreCheckView(r *RestoreCheck) restoreCheckView {
	tables := make([]restoreTableView, 0, len(r.Tables))
	for _, t := range r.Tables {
		tables = append(tables, restoreTableView{
			Name:         t.Name,
			ExpectedRows: t.ExpectedRows,
			ActualRows:   t.ActualRows,
			OK:           t.OK,
		})
	}
	return restoreCheckView{
		CheckedAt:        r.CheckedAt.UTC(),
		OK:               r.OK,
		Checksum:         r.Checksum,
		ExpectedChecksum: r.ExpectedChecksum,
		Tables:           tables,
		Errors:           r.Errors,
	}
}
