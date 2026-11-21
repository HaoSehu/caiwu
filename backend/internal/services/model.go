// Package services 是**服务控制台动作**域：改名/备注、自动续费、连接信息、
// 监控指标、模块状态、续费报价与续费下单、运营批量自定义主机名。
//
// # 为什么单独成域（而不是并进 catalog）
//
// catalog 域回答「目录里有什么、用户买了什么」，本域回答「对某个已购服务
// 能做什么动作」。两者的读模型、权限口径与失败语义都不同：目录读失败是 500，
// 动作失败往往是 409（状态不允许）或 422（入参不合法）。混在一个包里会让
// 「服务动作的状态冲突」没有地方安放，只能塞进目录的商品错误码里。
//
// # 域边界（硬规则）
//
// 本包**不 import** 任何其它业务域（catalog / provisioning / billing /
// identity / upstream / plugin）。需要的数据一律由消费方定义接口、
// `cmd/adapter` 注入实现；跨域 ID 只作为 `uint64` 搬运，不做存在性假设。
//
// # 不是本域能力的东西
//
// 电源/改密/重装/VNC/NAT/安全组这 6 类动作的**真实执行**要调用上游插件
// （旧系统 `ProvidesConsoleRuntime` / `ProvidesConsoleAccess` /
// `ProvidesConsoleNetwork` / `ProvidesConsoleSecurity` 四个契约）。本域经
// `internal/platform/plugincall` 调用插件，传输层细节（插件选路、base_url、
// 凭据解密、响应体上限、错误分类）全部由 `cmd/adapter` 承担。
//
// 仍不在本批的：流量包购买与升降配——它们除上游执行外还需 billing 下单，
// 属独立批次；强行实现只能返回假成功，比明确缺席危险得多。
//
// # 金额与时间
//
//   - 一切金额 `int64` 分，禁 float；JSON 里同样是整数（不转字符串）；
//   - 时间对外 RFC 3339 带时区，内部 `time.Time`；
//   - ID 对外十进制字符串（避免 JS 精度丢失），内部 `uint64`。
package services

import (
	"encoding/json"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ServiceStatus 是服务实例生命周期状态。
//
// 与 `catalog_services.status` 的 0..4 一一对应。本域**不重造状态机**，
// 只是为了让「状态是否允许某个动作」在这里可判定，而不是每个 handler
// 各写一遍整数比较。
type ServiceStatus string

const (
	// StatusProvisioning 开通中
	StatusProvisioning ServiceStatus = "provisioning"
	// StatusActive 运行中
	StatusActive ServiceStatus = "active"
	// StatusSuspended 已暂停
	StatusSuspended ServiceStatus = "suspended"
	// StatusTerminated 已终止（终态）
	StatusTerminated ServiceStatus = "terminated"
	// StatusFailed 异常（需人工介入）
	StatusFailed ServiceStatus = "failed"
)

// Valid 报告状态是否合法。
func (s ServiceStatus) Valid() bool {
	switch s {
	case StatusProvisioning, StatusActive, StatusSuspended, StatusTerminated, StatusFailed:
		return true
	default:
		return false
	}
}

// Editable 报告该状态下是否允许改名/改备注/开关自动续费。
//
// 只排除终止态：终止是终态凭据，改名不会让它复生，但会让客服与审计对不上号；
// 而「开通中」「暂停」「异常」都允许运营先把名字/备注整理好——那恰恰是排障时
// 最需要写备注的时刻。
func (s ServiceStatus) Editable() bool { return s != StatusTerminated }

// StatusFromDB 把库里的 0..4 转为领域状态。
//
// 非法值**必须报错**：服务状态决定能否续费、能否展示，猜错会直接影响用户。
// 不接受「未知就按 active」这种兜底——那会把已终止的服务当成可续费。
func StatusFromDB(status int8) (ServiceStatus, error) {
	switch status {
	case 0:
		return StatusProvisioning, nil
	case 1:
		return StatusActive, nil
	case 2:
		return StatusSuspended, nil
	case 3:
		return StatusTerminated, nil
	case 4:
		return StatusFailed, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"catalog_services.status 出现非法值 %d（只允许 0..4），数据需要人工核查", status)
	}
}

// StatusToDB 把领域状态转回库里的整数。
func StatusToDB(s ServiceStatus) (int8, error) {
	switch s {
	case StatusProvisioning:
		return 0, nil
	case StatusActive:
		return 1, nil
	case StatusSuspended:
		return 2, nil
	case StatusTerminated:
		return 3, nil
	case StatusFailed:
		return 4, nil
	default:
		return 0, errs.Newf(errs.CodePLTValidationFailed, "服务状态非法：%q", s)
	}
}

// Service 是服务实例在本域可见的子集。
//
// **不含 provision_data 的解析结果**：其中是加密凭据，本域只需要原始 JSON
// 用于「读写 custom_hostname」这一件事，任何其它键一律不解析、不下发。
type Service struct {
	ID        uint64
	UserID    uint64
	ProductID uint64
	OrderID   *uint64
	InvoiceID *uint64

	Name         string
	Domain       string
	BillingCycle string
	AmountCents  int64
	// LockedPricing 是锁定续费定价 JSON；nil 表示跟随商品定价。
	//
	// 结构（新系统口径，金额一律整数分）：
	//   {"monthly":{"enabled":true,"base_amount_cents":9900,"manual_amount_cents":8800}}
	// 旧系统的 `base_amount` / `manual_amount` 是**元**（带小数），
	// 本域**不读**这两个键：把 99.00 当 99 分会少收 98.01 元，属于账务事故。
	LockedPricing json.RawMessage

	Status          ServiceStatus
	ExpiresAt       *time.Time
	AutoRenew       bool
	SuspendedReason *string

	ProvisionData json.RawMessage

	CreatedAt *time.Time
	UpdatedAt *time.Time
	Remark    *string
}

// Validate 校验服务实例自身的不变量。
func (s *Service) Validate() error {
	if s.ID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0")
	}
	if s.UserID == 0 {
		return errs.New(errs.CodePLTValidationFailed, "服务 user_id 不能为 0")
	}
	if !s.Status.Valid() {
		return errs.Newf(errs.CodePLTInternal, "服务 %d 的状态非法：%q", s.ID, s.Status)
	}
	if s.AmountCents < 0 {
		return errs.Newf(errs.CodePLTInternal, "服务 %d 的金额为负：%d 分", s.ID, s.AmountCents)
	}
	return nil
}

// CustomHostname 从 provision_data 读出当前自定义主机名。
//
// 只读 `custom_hostname` 一个键，其余键（上游实例 id、加密凭据引用等）
// 一律不碰。非法 JSON 按「没有自定义主机名」处理而不是报错：
// 一个坏掉的 provision_data 不应该让整批主机名维护失败，运营仍需要能覆盖它。
func (s *Service) CustomHostname() string {
	if len(s.ProvisionData) == 0 {
		return ""
	}
	var probe struct {
		CustomHostname string `json:"custom_hostname"`
	}
	if err := json.Unmarshal(s.ProvisionData, &probe); err != nil {
		return ""
	}
	return probe.CustomHostname
}

// ConnectionInfo 是服务连接信息中**对客户端可见**的子集。
//
// 显式不含任何密文/口令：`HasPassword` 只是布尔投影。
type ConnectionInfo struct {
	PublicIP    *string
	PrivateIP   *string
	SSHPort     *uint32
	Username    *string
	HasPassword bool
}

// RuntimeInfo 是运行态快照中本域需要的部分。
//
// `MetricsJSON` 是**原样**的上游指标 JSON，裁剪发生在 metrics.go；
// `SnapshotJSON` 有意不搬运：它是排障用的完整上游响应，可能含凭据片段。
type RuntimeInfo struct {
	StatusKey   *string
	StatusText  *string
	MetricsJSON json.RawMessage
	SyncedAt    *time.Time
}

// RenewalOrder 是续费下单的结果视图（billing 域 Invoice 的投影）。
type RenewalOrder struct {
	InvoiceID           uint64
	InvoiceNo           string
	OrderID             *uint64
	Type                string
	Status              string
	Currency            string
	AmountCents         int64
	DiscountCents       int64
	MemberDiscountCents int64
	PayableCents        int64
	PaidCents           int64
	CreatedAt           time.Time
}

// 领域哨兵。
var (
	// ErrServiceNotFound 表示服务实例不存在。
	//
	// 用哨兵而不是直接构造业务错误：调用方需要区分「真的没有（404）」
	// 与「查询失败（500，可重试）」，并且要能用 errors.Is 做分支。
	ErrServiceNotFound = errors.New("services: 服务实例不存在")
	// ErrNotOwned 表示服务存在但不属于当前会员。
	//
	// **对外必须映射成 404**：403 会泄露「这个 ID 存在但不是你的」。
	ErrNotOwned = errors.New("services: 服务不属于当前会员")
)

// errStateConflict 构造「当前服务状态不允许该动作」的 409。
//
// 复用 `IDN_CONFLICT`（「当前状态不允许该操作」）而不是新增 SVC 码：
// 本批不允许改 errs.go，而散在 handler 里硬写状态码会绕开统一 problem 出口。
// 协调者补 `SVC_SERVICE_STATE_CONFLICT` 后，只需改这一处。
func errStateConflict(detail string) error {
	return errs.New(errs.CodeIDNConflict, detail)
}
