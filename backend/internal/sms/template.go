package sms

// 本文件是 sms 域「模板」只读能力的领域层（并行批次 3-C 的只读部分）。
//
// # 覆盖范围（api/openapi.yaml）
//
//	GET /api/v1/client/sms/templates            clientListSmsTemplates
//	GET /api/v1/client/sms/templates/platform   clientListPlatformSmsTemplates
//	GET /api/v1/client/sms/templates/{id}       clientGetSmsTemplate
//
// 写路径（POST / PATCH / DELETE / submit / sync）不在本文件，也不在本批次。
//
// # 分层
//
//	TemplateReadRepository  持久化契约，由 cmd/adapter 实现（手写参数化 SQL）
//	TemplateReadService     用例层：状态词表映射、越权收敛、DTO 生成
//	TemplateView            对外 JSON 形状（spec `SmsTemplate`）
//
// 本文件**不**含 HTTP 传输层：`internal/sms/http.go` 由另一个 agent 建立，
// 它只需把 claims 里的 user_id 与解析好的分页参数传进来，再把 View 交给
// httpx.WriteJSON / httpx.NewPage 即可。集成方式见文件末尾「装配清单」。
//
// # 列裁剪（硬约束）
//
// `sms_templates` 有 24 列，spec 的 `SmsTemplate` 只声明其中一部分。本域的
// 仓储**只** SELECT 下列列：
//
//	id, user_id, is_platform, name, scene, content, variables_json,
//	reject_reason, status, created_at
//
// 刻意不下发也刻意不读：
//
//   - `provider_key` / `provider_template_id` / `provider_status*` /
//     `provider_reason` / `provider_synced_at`：上游插件内部状态，spec 未声明；
//   - `reviewed_by` / `reviewed_at`：管理端审核留痕，属管理端批次；
//   - `usage_count` / `remark` / `submitted_at`：spec 未声明。
//
// # spec 与数据库的字段口径差异（显式记录，不静默编造）
//
//  1. **`signature_id` / `signature_name` 恒为 `null`**：`sms_templates` 表
//     根本没有签名列——旧系统（`SmsTemplateResource`）也不返回这两个字段，
//     spec 把它们列为 `['string','null']` 可空。发送时的签名由
//     `sms_messages.signature_id` 快照承担，模板与签名之间不存在持久化关联。
//     因此这里输出 `null` 而不是伪造一个 ID。
//  2. **`category` 与 `scene` 不是同一套词表**：DB 的 `scene` 是
//     `verify / notify / marketing`（旧 `SmsTemplate::SCENE_*`），spec 的
//     `category` 是 `verification / notification / marketing`。映射见
//     `templateCategoryFromScene`；**未知 scene 原样透传**（历史数据可能有
//     自定义值，静默改写成 marketing 会让用户看到错误的分类）。
//  3. **`status` 词表同样要翻译**：DB `pending` → spec `pending_review`，
//     其余四个值同名。未知值原样透传。
//  4. **`variables` 只回已登记的 `variables_json`**，不从正文重新解析：
//     正文解析属于写入路径（创建/修改时落库），读路径重算会让「同一模板
//     两次读到不同变量」成为可能。
//
// # 可见性
//
// 与旧实现 `SmsTemplateService::findForUserOrFail` 一致：
//   - 租户列表/详情只含 `user_id = 当前用户 AND is_platform = 0`；
//   - 平台模板列表只含 `is_platform = 1 AND status = 'approved'`。
//
// 平台模板**不能**经 `/templates/{id}` 读取（旧实现返回 404）：平台模板走
// `/templates/platform` 的只读全集，详情端点只服务租户自建模板。这是沿用
// 旧行为，不是遗漏。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ErrTemplateNotFound 表示模板不存在、不属于当前租户、或不是租户自建模板。
//
// 三种情况对外同形（404）：区分它们等于承认「这个 ID 存在但不是你的」，
// 会把模板 ID 变成可枚举的资源。
var ErrTemplateNotFound = errors.New("sms: 模板不存在")

// 模板状态词表。
//
// spec `SmsReviewStatus`: draft / pending_review / approved / rejected / offline
// DB `sms_templates.status`: draft / pending / approved / rejected / offline
//
// 唯一差异是审核中：DB 用 `pending`，spec 用 `pending_review`。
const (
	templateStatusDraft        = "draft"
	templateStatusPendingAPI   = "pending_review"
	templateStatusPendingDB    = "pending"
	templateStatusApproved     = "approved"
	templateStatusRejected     = "rejected"
	templateStatusOffline      = "offline"
	templateMaxPlatformEntries = 500
)

// templateStatusToAPI 把 DB 状态映射为 spec 状态。
//
// 未登记的 DB 值不在此表内，由 toAPIStatus 原样透传。
var templateStatusToAPI = map[string]string{
	templateStatusDraft:     templateStatusDraft,
	templateStatusPendingDB: templateStatusPendingAPI,
	templateStatusApproved:  templateStatusApproved,
	templateStatusRejected:  templateStatusRejected,
	templateStatusOffline:   templateStatusOffline,
}

// templateStatusFromAPI 是给「列表筛选」用的反向映射（spec 值 → DB 值）。
//
// 筛选用的是完整词表（不是 toAPIStatus 的宽松透传）：请求里出现 spec 之外的
// 状态一律 422，而不是拼进 SQL 后静默返回空列表——后者会让前端以为「确实
// 没有数据」，而真相是筛选值拼错了。
var templateStatusFromAPI = map[string]string{
	templateStatusDraft:      templateStatusDraft,
	templateStatusPendingAPI: templateStatusPendingDB,
	templateStatusApproved:   templateStatusApproved,
	templateStatusRejected:   templateStatusRejected,
	templateStatusOffline:    templateStatusOffline,
}

// templateCategoryFromScene 把 DB `scene` 映射为 spec `category`。
var templateCategoryFromScene = map[string]string{
	"verify":    "verification",
	"notify":    "notification",
	"marketing": "marketing",
}

// toAPIStatus 把 DB 状态映射为 spec 状态；未登记的值原样透传。
//
// 原样透传而不是回落成 draft：历史/自定义状态若被伪装成 draft，运营会以为
// 「这条模板还能改」，而实际状态未知。
func toAPIStatus(table map[string]string, raw string) string {
	if mapped, ok := table[raw]; ok {
		return mapped
	}
	return raw
}

// TemplateRecord 是仓储层返回的模板原始行（DB 词表，未做 spec 映射）。
//
// 字段只覆盖 spec 需要的列；没有的字段一律不出现，避免「顺手」下发。
type TemplateRecord struct {
	ID uint64
	// UserID 用于服务层复核归属（适配器 WHERE 已按 user_id 收敛）。
	UserID     uint64
	IsPlatform bool
	Name       string
	Content    string
	// Scene 是 DB 词表（verify/notify/marketing），由服务层映射为 category。
	Scene string
	// Variables 是 variables_json 的解析结果；NULL 或非法 JSON 由适配器处理。
	Variables []string
	// RejectReason 是 DB 的非空字符串（列 NOT NULL DEFAULT ''），空串表示无驳回。
	RejectReason string
	// Status 是 DB 词表（draft/pending/approved/rejected/offline）。
	Status string
	// CreatedAt 可空（列声明 `DATETIME(3) NULL`）；nil 表示数据库里是 NULL。
	CreatedAt *time.Time
}

// TemplateListQuery 是租户模板列表的查询条件。
//
// UserID **必须**由调用方据 claims 得出；适配器不得信任任何请求参数。
// Status 是 **DB 词表**（服务层已完成 spec→DB 映射），空串表示不过滤。
type TemplateListQuery struct {
	UserID uint64
	Status string
	Limit  int
	Offset int
}

// TemplateReadRepository 是模板只读的持久化契约。
//
// 实现方必须保证：
//   - 所有查询按 `user_id` 收敛，且排除 `is_platform = 1` 的行；
//   - 无行时返回 `ErrTemplateNotFound`（不是裸 `sql.ErrNoRows`）；
//   - 列表与配对数使用**逐字一致**的 WHERE（否则分页会出现「最后一页之后
//     还有数据」）。
type TemplateReadRepository interface {
	// ListTemplates 列出租户自建模板（不含平台模板），按 id 倒序。
	ListTemplates(ctx context.Context, q TemplateListQuery) ([]TemplateRecord, int64, error)
	// ListPlatformTemplates 列出平台预置且已通过的模板，按 id 升序。
	// 传 limit 是为了让调用方能要求「多取一条」以检测越界。
	ListPlatformTemplates(ctx context.Context, limit int) ([]TemplateRecord, error)
	// GetTemplate 读取单个租户自建模板；越权/不存在返回 ErrTemplateNotFound。
	GetTemplate(ctx context.Context, userID, id uint64) (*TemplateRecord, error)
}

// TemplateView 是 spec `SmsTemplate` 的 JSON 形状。
//
// 字段顺序与 spec 一致，便于人工对照。`signature_id` / `signature_name`
// 恒为 null（表无此列，见文件头差异 1）。
type TemplateView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Content       string   `json:"content"`
	SignatureID   *string  `json:"signature_id"`
	SignatureName *string  `json:"signature_name"`
	Category      string   `json:"category"`
	Status        string   `json:"status"`
	IsPlatform    bool     `json:"is_platform"`
	Variables     []string `json:"variables"`
	RejectReason  *string  `json:"reject_reason"`
	CreatedAt     string   `json:"created_at"`
}

// TemplateReadService 是模板只读用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewTemplateReadService 构造。
type TemplateReadService struct {
	repo TemplateReadRepository
}

// NewTemplateReadService 构造模板只读服务。
//
// **fail-closed**：repo 为 nil 直接拒绝——漏注入属于装配错误，不能让第一个
// 请求才 panic（500 会把装配问题伪装成业务故障）。
func NewTemplateReadService(repo TemplateReadRepository) (*TemplateReadService, error) {
	if repo == nil {
		return nil, errors.New("sms: TemplateReadRepository 不能为 nil（服务装配缺失）")
	}
	return &TemplateReadService{repo: repo}, nil
}

// List 分页列出当前租户的自建模板。
//
// status 是 **spec 值**（draft / pending_review / approved / rejected /
// offline），空串表示不过滤；其它值返回 422。
func (s *TemplateReadService) List(
	ctx context.Context, userID uint64, status string, limit, offset int,
) ([]TemplateView, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if err := smsReadRequireUserID(userID, "模板列表"); err != nil {
		return nil, 0, err
	}
	dbStatus, err := templateStatusFilter(status)
	if err != nil {
		return nil, 0, err
	}
	records, total, err := s.repo.ListTemplates(ctx, TemplateListQuery{
		UserID: userID,
		Status: dbStatus,
		Limit:  limit,
		Offset: offset,
	})
	if err != nil {
		return nil, 0, err
	}
	out := make([]TemplateView, 0, len(records))
	for i := range records {
		out = append(out, newTemplateView(&records[i]))
	}
	return out, total, nil
}

// ListPlatform 列出平台预置且已通过的免审核模板（不分页，spec 亦无分页参数）。
//
// 上限 `templateMaxPlatformEntries` 是防御性的：平台模板由运营维护（初始 28
// 条），超过上限说明配置失控。这里**多取一条**判断越界并显式报错，而不是
// 静默截断——截断会让「最后几条平台模板在列表里凭空消失」变成难查的问题。
func (s *TemplateReadService) ListPlatform(ctx context.Context) ([]TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	records, err := s.repo.ListPlatformTemplates(ctx, templateMaxPlatformEntries+1)
	if err != nil {
		return nil, err
	}
	if len(records) > templateMaxPlatformEntries {
		return nil, errs.Newf(errs.CodePLTInternal,
			"平台预置模板超过 %d 条，拒绝返回截断结果", templateMaxPlatformEntries)
	}
	out := make([]TemplateView, 0, len(records))
	for i := range records {
		out = append(out, newTemplateView(&records[i]))
	}
	return out, nil
}

// Get 读取单个租户自建模板。
//
// 返回的错误已带 `errs.CodePLTNotFound`（404）且 `errors.Is(err,
// ErrTemplateNotFound)` 成立，HTTP 层不需要额外分支。
func (s *TemplateReadService) Get(ctx context.Context, userID, id uint64) (*TemplateView, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := smsReadRequireUserID(userID, "模板详情"); err != nil {
		return nil, err
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "模板 ID 必须为正整数").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	rec, err := s.repo.GetTemplate(ctx, userID, id)
	if err != nil {
		return nil, mapTemplateReadError(err)
	}
	if rec == nil {
		// 适配器返回 (nil, nil) 是实现缺陷：不能伪造空对象让调用方以为读到了。
		return nil, errs.New(errs.CodePLTInternal, "模板读取未返回数据（实现缺陷）").
			WithCause(ErrTemplateNotFound)
	}
	// 归属复核：适配器的 WHERE 已收敛，这里再断言一次。
	// 平台模板不经本端点（见文件头），若适配器漏了 is_platform 条件，
	// 这里必须挡住而不是把平台模板当租户模板下发。
	if rec.IsPlatform || rec.UserID != userID {
		return nil, smsReadNotFound("模板不存在", ErrTemplateNotFound)
	}
	if rec.ID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "模板缺少主键（适配器未填充 ID）").
			WithCause(ErrTemplateNotFound)
	}
	view := newTemplateView(rec)
	return &view, nil
}

// ready 拒绝未初始化/绕过构造器的服务。
func (s *TemplateReadService) ready() error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"sms: TemplateReadService 未初始化（必须用 NewTemplateReadService 构造）")
	}
	return nil
}

// templateStatusFilter 校验并翻译列表筛选的 status。
//
// 空串返回空串（不过滤）；spec 之外的值返回 422 并带字段名。
func templateStatusFilter(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	dbStatus, ok := templateStatusFromAPI[raw]
	if !ok {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"status 只允许 draft / pending_review / approved / rejected / offline，实际 %q", raw).
			WithFields(errs.FieldError{Field: "status", Message: "取值不在允许的状态词表内"})
	}
	return dbStatus, nil
}

// newTemplateView 把仓储行映射为 spec 形状。
func newTemplateView(rec *TemplateRecord) TemplateView {
	variables := rec.Variables
	if variables == nil {
		variables = []string{}
	}
	return TemplateView{
		ID:      smsReadFormatID(rec.ID),
		Name:    rec.Name,
		Content: rec.Content,
		// 表无签名列：恒 null，见文件头差异 1。
		SignatureID:   nil,
		SignatureName: nil,
		Category:      toAPIStatus(templateCategoryFromScene, rec.Scene),
		Status:        toAPIStatus(templateStatusToAPI, rec.Status),
		IsPlatform:    rec.IsPlatform,
		Variables:     variables,
		RejectReason:  smsReadOptionalString(rec.RejectReason),
		CreatedAt:     smsReadFormatTime(rec.CreatedAt),
	}
}

// mapTemplateReadError 把仓储错误归一为对外错误。
func mapTemplateReadError(err error) error {
	if errors.Is(err, ErrTemplateNotFound) {
		return smsReadNotFound("模板不存在", ErrTemplateNotFound)
	}
	return err
}

// smsReadRequireUserID 拒绝 user_id = 0。
//
// 0 在库里是「不存在的用户」：按 0 查询会静默返回空列表，把「claims 解析
// 漏了」伪装成「该用户没有数据」——这是最难排查的一类线上故障。
func smsReadRequireUserID(userID uint64, label string) error {
	if userID == 0 {
		return errs.New(errs.CodePLTValidationFailed,
			label+"的 user_id 不能为 0（用户身份必须来自访问令牌）")
	}
	return nil
}

// smsReadNotFound 构造 404 业务错误，并把域哨兵挂为 cause（errors.Is 仍可判定）。
func smsReadNotFound(detail string, sentinel error) error {
	return errs.New(errs.CodePLTNotFound, detail).WithCause(sentinel)
}

// smsReadFormatID 把内部 uint64 ID 渲染为十进制字符串（spec：ID 对外一律字符串，
// 避免 JS 精度问题）。
func smsReadFormatID(id uint64) string { return fmt.Sprintf("%d", id) }

// smsReadFormatTime 把可空时刻渲染为 RFC 3339（UTC）。
//
// 列声明允许 NULL；NULL 时输出空串而不是伪造成某个时刻——spec 把
// `created_at` 列为必填，但编造一个「1970」比空串更容易误导排查。
func smsReadFormatTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// smsReadOptionalString 把空字符串渲染为 null（项目口径：空字符串输出 null）。
func smsReadOptionalString(s string) *string {
	if s == "" {
		return nil
	}
	value := s
	return &value
}

// ── 装配清单（协调者在串行收口阶段必须完成）────────────────────────────
//
//  1. `cmd/api/routes.go` 的 `buildHandlers` 里构造：
//
//     smsTemplates, err := sms.NewTemplateReadService(smsMsgRepo)
//
//     其中 smsMsgRepo 是 `adapter.NewSMSReadRepo(db)`（同一类型同时实现
//     TemplateReadRepository 与 MessageReadRepository，见
//     cmd/adapter/sms_message.go）。
//
//  2. client 路由组挂三条 GET（domain `"sms"`、wired=true）：
//
//     GET /client/sms/templates
//     GET /client/sms/templates/platform      ← 注意：必须在 /templates/{id} 之前注册
//     GET /client/sms/templates/{id}
//
//  3. spec 中 clientListSmsTemplates / clientListPlatformSmsTemplates /
//     clientGetSmsTemplate 三个 operation 的 `x-implemented` 改为 true。
//
//  4. 本文件导出的符号（协调者登记进 api.go 的导出清单）：
//     TemplateRecord / TemplateListQuery / TemplateReadRepository /
//     TemplateReadService / NewTemplateReadService / TemplateView /
//     ErrTemplateNotFound
//
//  5. 本包的 model.go 由另一批次建立；本文件**不依赖**它（自包含）。
//     内部工具（smsReadFormatID / smsReadOptionalString / smsReadRequireUserID /
//     smsReadNotFound / smsReadFormatTime，定义在本文件）统一用 `smsRead` 前缀，
//     与 package.go 的 `package*` 前缀、model.go 的枚举名并行存在，互不冲突；
//     新增同用途工具请沿用该前缀而不是再造一个无前缀版本。
