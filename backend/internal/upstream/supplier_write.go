package upstream

// 供应商主数据的**修改**路径（PATCH /admin/upstream/suppliers/{id}，adminUpdateSupplier）。
//
// # 为什么单独一个服务，而不是给 SupplierService 加方法
//
// `SupplierService` 的契约是**只读**（`SupplierRepository` 只有 Get*/List/Count，
// 见 supplier.go 文件头）。给只读服务塞写能力会让「只读装配」被迫注入写仓储，
// 也会让 `EnsureCodeAvailable` 的调用方误以为它自己就能落库。这里用独立的
// `SupplierUpdateService` 组合「读现值 + 校验 + 落库」，读路径零改动。
//
// # 编码不可变
//
// `upstream_suppliers.code` 是上游侧的**稳定标识**（model.go 不变量 1）：旧系统的
// `legacy_supplier_code` 直接取自它，ETL、插件回指与历史订单快照都按它对齐。
// 允许改码会让这些引用**静默错位**（引用仍指向老编码，而供应商已经换了名字），
// 而数据库唯一键只能保证「不重复」，保证不了「还是同一个上游」。
// 因此请求里的 code 必须与现值逐字相同，否则 422：要更换编码请新建供应商并停用旧行。
//
// 也因为「编码不能变」，这里**不调用** `EnsureCodeAvailable`：本行当前就持有
// `uk_code` 上那个值，唯一性由它自己保证，再查一次只是多一次往返。
//
// # PATCH 的三态语义（可空字段）
//
// 「未提交」= 保持现值；「显式 null」= 清空；「有值」= 覆盖。
// 用 `OptionalString` 而不是 `*string`：后者无法区分 null 与缺席，运营
// 清空「网站」时会被静默忽略，而界面上显示的是「保存成功」。
//
// `name` / `code` 按契约 `SupplierInput.required` 是**必填**（PATCH 复用同一
// schema），缺席由 HTTP 层报 422 字段错误——不是「保持现值」。
//
// # 与启停端点的关系
//
// `POST /suppliers/{id}/status` 仍然独立存在（契约里是另一条 operation）。
// 本文件的 PATCH 也能改 status：两者最终走同一份 `Supplier.Validate`，
// 只是 PATCH 一次可以改多项。重复写同一状态是幂等的（不报冲突）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// OptionalString 是 PATCH 语义的**三态字符串**。
//
//	字段未出现      → Present=false, Value=nil   （保持现值）
//	字段显式 null   → Present=true,  Value=nil   （清空）
//	字段有值        → Present=true,  Value=&s    （覆盖）
//
// 只用 `*string` 无法表达第一种与第二种的区别：encoding/json 把它们都解成 nil。
type OptionalString struct {
	Present bool
	Value   *string
}

// UnmarshalJSON 实现三态解码。
//
// 只接受 JSON 字符串与 null：数字/布尔要按「字段类型不匹配」拒绝（与
// httpx.DecodeJSON 对其它字段的口径一致），不能静默转成字符串。
func (o *OptionalString) UnmarshalJSON(raw []byte) error {
	o.Present = true
	if string(raw) == "null" {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

// ApplyTo 在 Present 时把值写入目标（Value 为 nil 即清空）。
func (o OptionalString) ApplyTo(target **string) {
	if !o.Present {
		return
	}
	if o.Value == nil {
		*target = nil
		return
	}
	v := *o.Value
	*target = &v
}

// SupplierPatch 是供应商修改的**领域补丁**（已解析、已去传输层细节）。
//
// Name / Code 必填（契约 `SupplierInput.required`）；其余指针字段 nil = 不修改，
// `OptionalString` 的三态见其注释。
type SupplierPatch struct {
	Name         string
	Code         string
	ContactName  OptionalString
	ContactPhone OptionalString
	ContactEmail OptionalString
	Website      OptionalString
	Status       *SupplierStatus
	SortOrder    *int32
	Notes        OptionalString
}

// SupplierUpdateRepository 是供应商修改的持久化契约。
//
// 适配器必须实现的语义：
//   - 无行时返回 `ErrSupplierNotFound`（**不要**返回 nil），调用方据此报 404；
//   - `uk_code` 冲突（1062）必须翻译成 `ErrSupplierCodeTaken`，不能把驱动
//     原始错误透出去——本域已用该哨兵表达 409（见 http.go 的约定）；
//   - `updated_at` 必须写入调用方给的 now（UTC），不得写 NULL（列可空，
//     传 NULL 会让「最后修改时间」永久丢失）；
//   - 调用方已合并现值并做过完整校验，适配器只搬运字段，不做业务判断。
type SupplierUpdateRepository interface {
	// Update 写入整行可编辑字段（不含 created_at），无行返回 ErrSupplierNotFound。
	Update(ctx context.Context, supplier *Supplier, now time.Time) error
}

// SupplierUpdateService 是供应商修改的用例层。
type SupplierUpdateService struct {
	suppliers *SupplierService
	repo      SupplierUpdateRepository
	// now 可注入时钟：updated_at 取它，单测无需真实等待。
	now func() time.Time
}

// NewSupplierUpdateService 构造服务。
//
// **fail-closed**：任一依赖为 nil 直接拒绝构造（装配错误应在启动阶段暴露）。
func NewSupplierUpdateService(suppliers *SupplierService, repo SupplierUpdateRepository) (*SupplierUpdateService, error) {
	switch {
	case suppliers == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierService 不能为 nil（供应商修改需要读取现值）")
	case repo == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierUpdateRepository 不能为 nil（服务装配缺失）")
	}
	return &SupplierUpdateService{suppliers: suppliers, repo: repo, now: time.Now}, nil
}

// Update 应用补丁并返回修改后的供应商。
//
// 顺序（每一步都刻意 fail-closed）：
//  1. 读现值：不存在 → UPS_SUPPLIER_NOT_FOUND（404）；
//  2. 编码不可变检查（必须在合并前比对**现值**，不能与补丁自身比）；
//  3. 合并补丁（三态）；
//  4. 整体校验（`Supplier.Validate`）：名称/联系方式/状态/排序/备注的格式与
//     长度都在这里判，**不在 HTTP 层重复**；
//  5. 落库；错误由仓储翻译（不存在 → 404，UK 冲突 → 409）；
//  6. 回读：返回库里的**真值**（updated_at 由本次写入与库确定），而不是把
//     补丁对象原样回显——回显会让客户端看到「已生效」而库里未变。
func (s *SupplierUpdateService) Update(ctx context.Context, id uint64, patch *SupplierPatch) (*Supplier, error) {
	// now 也必须在检查之列：绕过构造函数手工拼 `&SupplierUpdateService{...}`
	// 时它会是 nil 函数，`s.now()` 直接 panic。panic 会被 HTTP 兜底成 500，
	// 但错误码与「服务未初始化」这句话都会丢失，排障只能靠堆栈。
	if s == nil || s.repo == nil || s.suppliers == nil || s.now == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"upstream: SupplierUpdateService 未初始化（必须用 NewSupplierUpdateService 构造）")
	}
	if patch == nil {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"供应商修改补丁不能为 nil（必须提交至少 name 与 code）")
	}

	current, err := s.suppliers.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	if patch.Code != current.Code {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"供应商编码不可修改：%q → %q 会让 legacy_supplier_code、插件回指与历史订单快照全部错位；"+
				"如需更换请新建供应商并停用旧行", current.Code, patch.Code).
			WithFields(errs.FieldError{Field: "code", Message: "编码不可修改"})
	}

	next := *current
	next.Name = patch.Name
	next.Code = patch.Code
	applySupplierPatch(&next, patch)

	if verr := next.Validate(); verr != nil {
		return nil, verr
	}

	if uerr := s.repo.Update(ctx, &next, s.now().UTC()); uerr != nil {
		if errors.Is(uerr, ErrSupplierNotFound) {
			return nil, errs.Newf(errs.CodeUPSSupplierNotFound,
				"供应商 %d 不存在（可能已被并发删除）", id).WithCause(uerr)
		}
		if errors.Is(uerr, ErrSupplierCodeTaken) {
			// 保留哨兵（只补上下文）：HTTP 层把它与创建路径统一映射为 409
			// `UPS_SUPPLIER_CODE_TAKEN`，不在两层各造一套语义。
			// 注意本语句不写 code，正常路径撞不到 uk_code；这条分支防的是
			// 「将来放开编码编辑」或「适配器改为整行写入」的时刻。
			return nil, fmt.Errorf(
				"upstream: 供应商 %d 的编码被其它记录占用（同一上游注册成两家会让余额与绑定各自为政）: %w",
				id, uerr)
		}
		return nil, fmt.Errorf("upstream: 修改供应商 %d 失败: %w", id, uerr)
	}

	updated, err := s.suppliers.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// applySupplierPatch 把补丁里**可选**的部分写入目标（Name/Code 由调用方直接赋值）。
func applySupplierPatch(target *Supplier, patch *SupplierPatch) {
	patch.ContactName.ApplyTo(&target.ContactName)
	patch.ContactPhone.ApplyTo(&target.ContactPhone)
	patch.ContactEmail.ApplyTo(&target.ContactEmail)
	patch.Website.ApplyTo(&target.Website)
	patch.Notes.ApplyTo(&target.Notes)
	if patch.Status != nil {
		target.Status = *patch.Status
	}
	if patch.SortOrder != nil {
		target.SortOrder = *patch.SortOrder
	}
}
