package catalog

// CPU 型号目录（`catalog_cpu_models`）：商品配置时可选的型号清单。
//
// # 对应端点
//
//	GET    /api/v1/admin/cpu_models       → adminListCpuModels
//	POST   /api/v1/admin/cpu_models       → adminCreateCpuModel
//	PATCH  /api/v1/admin/cpu_models/{id}  → adminUpdateCpuModel
//	DELETE /api/v1/admin/cpu_models/{id}  → adminDeleteCpuModel
//
// # 契约与库的差异（显式记录，不静默改）
//
// spec 只声明了 `id / name / vendor / cores` 四个字段，而迁移 000044 建的表有
// `code / vendor / model_name / cores / threads / base_clock_mhz /
// boost_clock_mhz / is_enabled / sort_order / remark`。本实现的裁决：
//
//   - spec 的 `name` ↔ 库的 `model_name`（同一概念的两个名字，读路径输出 `name`）；
//   - 其余列都是**附加字段**：读路径全部输出、写路径全部接受（可选）；
//   - 因此响应是 spec 的**超集**，纯增量，按 spec 解析的客户端不受影响。
//     这与 `productTypeResponse`（admin_extra.go）的既有先例一致。
//
// # `code` 不在契约里，但它是必填唯一键
//
// 表上 `uk_code` 是型号的可读业务标识。契约没给 `code`，但列是
// `NOT NULL` 且无默认值。裁决（三条，均不猜）：
//
//  1. 提交了 `code` → 用它（校验长度与字符集）；
//  2. 没提交 → 从 `name` 推导（小写化，非 ASCII 字母数字折叠成 `-`）；
//  3. `name` 里没有任何可推导的 ASCII 字符（如纯中文型号名）→ 422 并
//     **要求显式传 code**。不随机生成：随机值等于给型号一个运营对不上号的
//     隐式身份，下次编辑时无从判断哪条是哪条。
//
// 推导出的 code 撞 `uk_code` → 409，**不自动加后缀**：自动加后缀会让
// 「同名建两次」得到两个看起来一样的型号，运营分不清哪个在售。
//
// # `threads` 也不在契约里，但它有 CHECK 约束
//
// `ck_cpu_threads CHECK (threads >= cores)`。裁决：未提交时默认等于 `cores`
// （不假设超线程），显式提交时校验 `threads >= cores` 且 `> 0`——让约束
// 冲突在 422 阶段暴露，而不是落库时撞 3819 被兜成 500。
//
// # 删除前置：被商品引用 → 409
//
// 新库没有 `catalog_products.cpu_model_id` 这类外键列：商品对型号的引用
// 只可能落在 `catalog_products.config_options` JSON 里（选项子项 `value`
// 存型号的 `code`，ID 按契约也是字符串）。因此删除前在**同一事务**内扫
// 全部商品的 `config_options` 原文，在 Go 里做字符串精确比较（不用
// `JSON_SEARCH`——它的 `_` 是 LIKE 通配符，而 code 允许 `_`）。
//
// 这条口径建立在一个推断上而不是 schema 承诺：迁移 000044 只建了型号目录表。
// 若后续补了真正的关联表 / 外键列，检查必须改看那里。详见
// `cmd/adapter/catalog_cpu_model.go` 的 countProductsReferencingCpuModel。

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// CPU 型号目录的哨兵错误。
//
// 与 `group_write.go` 同一套做法：适配器只依赖本包的模型与哨兵，
// 不 import `platform/errs`；域服务把哨兵翻成带字段名的业务错误。
var (
	// ErrCpuModelNotFound 表示目标型号不存在。
	ErrCpuModelNotFound = errors.New("catalog: CPU 型号不存在")
	// ErrCpuModelCodeConflict 表示 code 撞了 `uk_code`（并发创建或改名撞车）。
	//
	// 这是**正常的业务冲突**（409），不是数据损坏：对运维的动作是
	// 「换个 code」，不是「去查脏数据」。
	ErrCpuModelCodeConflict = errors.New("catalog: CPU 型号 code 已存在")
	// ErrCpuModelInUse 表示该型号仍被商品配置引用，删除会打断在售商品。
	ErrCpuModelInUse = errors.New("catalog: CPU 型号仍被商品引用")
)

// 列宽上限（迁移 000044 的真实列宽，不是估算）。
const (
	maxCpuModelCodeLen   = 64
	maxCpuModelNameLen   = 128
	maxCpuModelVendorLen = 32
	maxCpuModelRemarkLen = 255
)

// cpuCodePattern 是显式提交的 code 允许的字符集。
//
// 允许字母数字与 `.-_`：code 会出现在 URL、配置 JSON 与上游模板里，
// 空格与中文会让这些消费方各自决定「怎么转义」，因此在这里拒绝。
var cpuCodePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// CpuModel 是 CPU 型号目录的一行。
//
// `ModelName` 对外叫 `name`（spec 的字段名）；`BaseClockMhz` / `BoostClockMhz`
// 为 nil 表示库里是 SQL NULL（未标注），与 0 不同。
type CpuModel struct {
	ID            uint64
	Code          string
	Vendor        string
	ModelName     string
	Cores         uint16
	Threads       uint16
	BaseClockMhz  *int16
	BoostClockMhz *int16
	Enabled       bool
	SortOrder     int32
	Remark        string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CpuModelCreateInput 是新建型号的输入。
//
// `Code` 为 nil 表示「从 ModelName 推导」（见文件头第 2 条裁决）。
// `Threads` 为 nil 表示默认等于 Cores；`Enabled` 为 nil 表示用列默认值（启用）。
type CpuModelCreateInput struct {
	Code          *string
	Vendor        string
	ModelName     string
	Cores         uint16
	Threads       *uint16
	BaseClockMhz  *int16
	BoostClockMhz *int16
	Enabled       *bool
	SortOrder     int32
	Remark        string
}

// NullableInt16 表达可空 SMALLINT 列的三态更新：未提交 / 显式置空 / 设为值。
//
// 为什么不用 `**int16`：两层指针在调用点无法看出「哪一层是 nil」，
// 而这种列（基础/加速频率）恰好需要「不提交」与「清空」两种语义。
type NullableInt16 struct {
	// Set 为 false 表示本次请求未提交该字段（保持现值）。
	Set bool
	// Value 在 Set=true 时有效；nil 表示显式置空（SQL NULL）。
	Value *int16
}

// CpuModelUpdateInput 是修改型号的输入（部分更新）。
//
// 指针字段 nil = 「不改动」；可空列（频率）用 NullableInt16 表达三态。
// `Code` / `Vendor` / `ModelName` 不支持置空：它们是非空列，置空会让型号
// 失去可读标识或名称，工具上也没有「删掉名字」这个动作。
type CpuModelUpdateInput struct {
	Code          *string
	Vendor        *string
	ModelName     *string
	Cores         *uint16
	Threads       *uint16
	BaseClockMhz  NullableInt16
	BoostClockMhz NullableInt16
	Enabled       *bool
	SortOrder     *int32
	Remark        *string
}

// CpuModelRepository 是 CPU 型号目录的持久化契约。
//
// 语义要求（写进接口而不是留给调用方记住）：
//   - `List` 按 `(sort_order, id)` 升序返回全部行（含已下架：管理端要能看到并重新启用）；
//   - `Get` 无行返回 `ErrCpuModelNotFound`（**不要**返回 (nil, nil)）；
//   - `Create` 撞 `uk_code` 返回 `ErrCpuModelCodeConflict`（不得透出 1062 原文）；
//   - `Update` 行不存在返回 `ErrCpuModelNotFound`；改名撞 `uk_code` 返回
//     `ErrCpuModelCodeConflict`；合并后的字段不变量（threads >= cores）由
//     实现方在**持有行锁之后**调用 `MergeCpuModelUpdate` 校验；
//   - `Delete` 行不存在返回 `ErrCpuModelNotFound`；仍被商品引用返回
//     `ErrCpuModelInUse`；其余失败原样返回 error（由 HTTP 层归一成 500）。
//
// 每个写方法都是**一个事务**（事务边界由适配器持有，域内不接触 database/sql）。
type CpuModelRepository interface {
	List(ctx context.Context) ([]CpuModel, error)
	Get(ctx context.Context, id uint64) (*CpuModel, error)
	Create(ctx context.Context, in CpuModelCreateInput) (*CpuModel, error)
	Update(ctx context.Context, id uint64, in CpuModelUpdateInput) (*CpuModel, error)
	Delete(ctx context.Context, id uint64) error
}

// CpuModelService 是 CPU 型号目录的用例层。
type CpuModelService struct {
	repo CpuModelRepository
}

// NewCpuModelService 构造服务；repo 为 nil 直接拒绝（fail-closed）。
func NewCpuModelService(repo CpuModelRepository) (*CpuModelService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"catalog: CpuModelRepository 不能为 nil（服务装配缺失）")
	}
	return &CpuModelService{repo: repo}, nil
}

// List 返回全部型号（含已下架），按 (sort_order, id) 升序。
func (s *CpuModelService) List(ctx context.Context) ([]CpuModel, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: CpuModelService 未初始化")
	}
	items, err := s.repo.List(ctx)
	if err != nil {
		return nil, errs.New(errs.CodePLTInternal, "读取 CPU 型号目录失败（内部错误，已记录原因）").
			WithCause(err)
	}
	return items, nil
}

// Create 新建型号：归一化 + 校验 + 推导 code，然后落库。
func (s *CpuModelService) Create(ctx context.Context, in CpuModelCreateInput) (*CpuModel, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: CpuModelService 未初始化")
	}
	in, err := NormalizeCpuModelCreate(in)
	if err != nil {
		return nil, err
	}
	m, err := s.repo.Create(ctx, in)
	if err != nil {
		return nil, classifyCpuModelError(err)
	}
	return m, nil
}

// Update 修改型号：字段级校验后交给仓储（跨字段不变量在行锁内校验）。
func (s *CpuModelService) Update(ctx context.Context, id uint64, in CpuModelUpdateInput) (*CpuModel, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: CpuModelService 未初始化")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "id 必须是正整数").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	in, err := NormalizeCpuModelUpdate(in)
	if err != nil {
		return nil, err
	}
	m, err := s.repo.Update(ctx, id, in)
	if err != nil {
		return nil, classifyCpuModelError(err)
	}
	return m, nil
}

// Delete 删除型号；被商品引用时返回 409。
func (s *CpuModelService) Delete(ctx context.Context, id uint64) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal, "catalog: CpuModelService 未初始化")
	}
	if id == 0 {
		return errs.New(errs.CodePLTValidationFailed, "id 必须是正整数").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	if err := s.repo.Delete(ctx, id); err != nil {
		return classifyCpuModelError(err)
	}
	return nil
}

// classifyCpuModelError 把哨兵翻译成对外业务码。
//
// # 关于 409 的码表缺口
//
// `platform/errs` 没有 `CAT_CPU_MODEL_CODE_CONFLICT` / `CAT_CPU_MODEL_IN_USE`。
// 409 复用 `IDN_CONFLICT`——它的标题正是「当前状态不允许该操作」，
// 与「code 重复」「型号仍被商品引用」完全吻合（与 `group_write.go` 同一裁决，
// 理由见那里的长注释）。新增专属码需改 `platform/errs`（共享文件，
// 不在本批边界内），已登记进 coordinatorTodo。
func classifyCpuModelError(err error) error {
	switch {
	case errors.Is(err, ErrCpuModelNotFound):
		return errs.New(errs.CodePLTNotFound, "CPU 型号不存在")
	case errors.Is(err, ErrCpuModelCodeConflict):
		return errs.New(errs.CodeIDNConflict,
			"该 code 已被其它 CPU 型号占用；code 是唯一标识，请改用其它值")
	case errors.Is(err, ErrCpuModelInUse):
		return errs.New(errs.CodeIDNConflict,
			"该 CPU 型号仍被商品配置引用，无法删除；请先在相关商品的配置项中替换或移除它")
	default:
		// 未识别的错误归一成内部错误（500）：连接断开 / 死锁 / 磁盘满不该被
		// 翻成 4xx，否则客户端会以为参数错而无脑重试，监控也看不到 5xx。
		if e := errs.As(err); e != nil {
			return e
		}
		return errs.New(errs.CodePLTInternal, "CPU 型号写路径失败（内部错误，已记录原因）").
			WithCause(err)
	}
}

// NormalizeCpuModelCreate 归一化并校验新建输入，必要时推导 code。
//
// 导出是因为适配器的并发安全路径（1062 回读）需要在**同一份归一化结果**上
// 重试，两处各归一化一次必然漂移。
func NormalizeCpuModelCreate(in CpuModelCreateInput) (CpuModelCreateInput, error) {
	name, err := normalizeCpuModelName(in.ModelName)
	if err != nil {
		return in, err
	}
	in.ModelName = name

	vendor, err := normalizeCpuModelVendor(in.Vendor)
	if err != nil {
		return in, err
	}
	in.Vendor = vendor

	remark, err := normalizeCpuModelRemark(in.Remark)
	if err != nil {
		return in, err
	}
	in.Remark = remark

	if in.Cores == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "cores 必须大于 0").
			WithFields(errs.FieldError{Field: "cores", Message: "必须是正整数"})
	}
	threads := in.Cores
	if in.Threads != nil {
		threads = *in.Threads
	}
	if err := validateCpuModelThreads(in.Cores, threads); err != nil {
		return in, err
	}
	in.Threads = &threads

	if in.BaseClockMhz != nil {
		if err := validateCpuModelClock(*in.BaseClockMhz, "base_clock_mhz"); err != nil {
			return in, err
		}
	}
	if in.BoostClockMhz != nil {
		if err := validateCpuModelClock(*in.BoostClockMhz, "boost_clock_mhz"); err != nil {
			return in, err
		}
	}

	code := ""
	if in.Code != nil {
		code = strings.TrimSpace(*in.Code)
	}
	if code == "" {
		derived := DeriveCpuModelCode(in.ModelName)
		if derived == "" {
			return in, errs.New(errs.CodePLTValidationFailed,
				"无法从 name 推导 code（name 不含 ASCII 字母或数字），请显式提交 code").
				WithFields(errs.FieldError{Field: "code", Message: "无法从 name 推导，必须显式提供"})
		}
		code = derived
	}
	if err := validateCpuModelCode(code); err != nil {
		return in, err
	}
	in.Code = &code
	return in, nil
}

// NormalizeCpuModelUpdate 归一化并校验修改输入（全部字段可选）。
func NormalizeCpuModelUpdate(in CpuModelUpdateInput) (CpuModelUpdateInput, error) {
	if in.ModelName != nil {
		name, err := normalizeCpuModelName(*in.ModelName)
		if err != nil {
			return in, err
		}
		in.ModelName = &name
	}
	if in.Vendor != nil {
		vendor, err := normalizeCpuModelVendor(*in.Vendor)
		if err != nil {
			return in, err
		}
		in.Vendor = &vendor
	}
	if in.Remark != nil {
		remark, err := normalizeCpuModelRemark(*in.Remark)
		if err != nil {
			return in, err
		}
		in.Remark = &remark
	}
	if in.Code != nil {
		code := strings.TrimSpace(*in.Code)
		if err := validateCpuModelCode(code); err != nil {
			return in, err
		}
		in.Code = &code
	}
	if in.Cores != nil && *in.Cores == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "cores 必须大于 0").
			WithFields(errs.FieldError{Field: "cores", Message: "必须是正整数"})
	}
	if in.Threads != nil && *in.Threads == 0 {
		return in, errs.New(errs.CodePLTValidationFailed, "threads 必须大于 0").
			WithFields(errs.FieldError{Field: "threads", Message: "必须是正整数"})
	}
	// cores / threads 的单字段范围已校验；两者的大小关系需要合并现值，
	// 由 MergeCpuModelUpdate 在持有行锁后校验。
	if in.BaseClockMhz.Set && in.BaseClockMhz.Value != nil {
		if err := validateCpuModelClock(*in.BaseClockMhz.Value, "base_clock_mhz"); err != nil {
			return in, err
		}
	}
	if in.BoostClockMhz.Set && in.BoostClockMhz.Value != nil {
		if err := validateCpuModelClock(*in.BoostClockMhz.Value, "boost_clock_mhz"); err != nil {
			return in, err
		}
	}
	return in, nil
}

// MergeCpuModelUpdate 把部分更新合并到当前行，并校验跨字段不变量。
//
// 由适配器在**持有行锁之后**调用：`threads >= cores` 依赖「当前值 + 本次改动」，
// 只有拿到锁内的行才能判定。导出的理由与 NormalizeCpuModelCreate 相同。
//
// 返回的是**完整的新行**（未写库），调用方据此构造 UPDATE 的参数。
func MergeCpuModelUpdate(current *CpuModel, in CpuModelUpdateInput) (*CpuModel, error) {
	if current == nil {
		return nil, errs.New(errs.CodePLTInternal, "catalog: 待合并的 CPU 型号行为 nil（实现缺陷）")
	}
	next := *current
	if in.Code != nil {
		next.Code = *in.Code
	}
	if in.Vendor != nil {
		next.Vendor = *in.Vendor
	}
	if in.ModelName != nil {
		next.ModelName = *in.ModelName
	}
	if in.Cores != nil {
		next.Cores = *in.Cores
	}
	if in.Threads != nil {
		next.Threads = *in.Threads
	}
	if in.BaseClockMhz.Set {
		next.BaseClockMhz = in.BaseClockMhz.Value
	}
	if in.BoostClockMhz.Set {
		next.BoostClockMhz = in.BoostClockMhz.Value
	}
	if in.Enabled != nil {
		next.Enabled = *in.Enabled
	}
	if in.SortOrder != nil {
		next.SortOrder = *in.SortOrder
	}
	if in.Remark != nil {
		next.Remark = *in.Remark
	}
	if next.Cores == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "cores 必须大于 0").
			WithFields(errs.FieldError{Field: "cores", Message: "必须是正整数"})
	}
	if err := validateCpuModelThreads(next.Cores, next.Threads); err != nil {
		return nil, err
	}
	return &next, nil
}

// DeriveCpuModelCode 从型号名推导 code。
//
// 规则：ASCII 字母小写化，数字保留，其余字符（含中文、空格、符号）折叠成 `-`，
// 连续 `-` 合并、首尾 `-` 去掉，截断到列宽。
//
// 纯中文名（如「AMD 霄龙 9654」里的「霄龙」部分）依然能推导出 `amd-9654`；
// 完全没有 ASCII 字符时返回空串，由调用方决定报 422 还是要求显式 code。
func DeriveCpuModelCode(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	prevDash := false
	for _, r := range name {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			b.WriteRune(unicode.ToLower(r))
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > maxCpuModelCodeLen {
		out = strings.Trim(out[:maxCpuModelCodeLen], "-")
	}
	return out
}

// ── 字段级校验 ──────────────────────────────────────────────────────────

func normalizeCpuModelName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errs.New(errs.CodePLTValidationFailed, "name 不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "不能为空"})
	}
	if utf8.RuneCountInString(name) > maxCpuModelNameLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"name 过长：%d 字符（上限 %d）", utf8.RuneCountInString(name), maxCpuModelNameLen).
			WithFields(errs.FieldError{Field: "name", Message: "不能超过 128 个字符"})
	}
	return name, nil
}

func normalizeCpuModelVendor(raw string) (string, error) {
	vendor := strings.TrimSpace(raw)
	if utf8.RuneCountInString(vendor) > maxCpuModelVendorLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"vendor 过长：%d 字符（上限 %d）", utf8.RuneCountInString(vendor), maxCpuModelVendorLen).
			WithFields(errs.FieldError{Field: "vendor", Message: "不能超过 32 个字符"})
	}
	return vendor, nil
}

func normalizeCpuModelRemark(raw string) (string, error) {
	remark := strings.TrimSpace(raw)
	if utf8.RuneCountInString(remark) > maxCpuModelRemarkLen {
		return "", errs.Newf(errs.CodePLTValidationFailed,
			"remark 过长：%d 字符（上限 %d）", utf8.RuneCountInString(remark), maxCpuModelRemarkLen).
			WithFields(errs.FieldError{Field: "remark", Message: "不能超过 255 个字符"})
	}
	return remark, nil
}

func validateCpuModelCode(code string) error {
	if code == "" {
		return errs.New(errs.CodePLTValidationFailed, "code 不能为空").
			WithFields(errs.FieldError{Field: "code", Message: "不能为空"})
	}
	if len(code) > maxCpuModelCodeLen {
		return errs.Newf(errs.CodePLTValidationFailed,
			"code 过长：%d 字符（上限 %d）", len(code), maxCpuModelCodeLen).
			WithFields(errs.FieldError{Field: "code", Message: "不能超过 64 个字符"})
	}
	if !cpuCodePattern.MatchString(code) {
		return errs.New(errs.CodePLTValidationFailed,
			"code 只允许字母、数字与 . _ -，且必须以字母或数字开头").
			WithFields(errs.FieldError{
				Field:   "code",
				Message: "只允许字母、数字与 . _ -，且必须以字母或数字开头",
			})
	}
	return nil
}

// validateCpuModelThreads 校验 ck_cpu_threads（threads >= cores 且 threads > 0）。
//
// 在域内提前判定，而不是让 CHECK 约束在 INSERT 时抛 3819：
// 约束报错是英文的 SQL 细节、没有字段名，运维看到的是 500。
func validateCpuModelThreads(cores, threads uint16) error {
	if threads == 0 {
		return errs.New(errs.CodePLTValidationFailed, "threads 必须大于 0").
			WithFields(errs.FieldError{Field: "threads", Message: "必须是正整数"})
	}
	if threads < cores {
		return errs.Newf(errs.CodePLTValidationFailed,
			"threads（%d）不能小于 cores（%d）", threads, cores).
			WithFields(errs.FieldError{Field: "threads", Message: "不能小于 cores"})
	}
	return nil
}

// validateCpuModelClock 校验时钟频率为正。
//
// 上限不需要单独判：列是 SMALLINT UNSIGNED（0..65535），而调用方传入的
// `int16` 天然落在 0..32767，永远不会越界。写一个恒为假的「上限检查」
// 只会让人以为这里拦住了什么。
func validateCpuModelClock(mhz int16, field string) error {
	if mhz <= 0 {
		return errs.Newf(errs.CodePLTValidationFailed, "%s 必须大于 0", field).
			WithFields(errs.FieldError{Field: field, Message: "必须是正整数（MHz）"})
	}
	return nil
}
