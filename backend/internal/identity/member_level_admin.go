// member_level_admin.go —— 管理端会员等级（/admin/member_levels）的两个端点。
//
//	GET  /admin/member_levels   adminListMemberLevels
//	POST /admin/member_levels   adminCreateMemberLevel
//
// # 为什么在 identity 域
//
// 契约把这两条挂在 `tags: [catalog]` 下，但数据本体是
// `identity_member_levels`（000014 迁移第 1 张表），且等级是
// `identity_users.member_level_id` 的外键目标。按「外键只限域内」与
// 「按持久化归属划域」两条既有原则，等级归 identity；catalog 只消费
// 「某会员等级在某营销组上的折扣」的营销组一侧。
//
// # 契约与表的形状差异（本批次必须显式记录）
//
// openapi 的 `MemberLevelInput` 要求 `discount_bp`（万分比）与可选
// `thresholds`（自由对象），但 `identity_member_levels` 只有
// `name / status / remark` 三列——**没有** discount_bp、没有 thresholds；
// 而本批次禁止改 `db/migrations/**` 与 `db/gen/**`。
//
// 三条候选路径，都被拒绝：
//
//  1. **改迁移加列**——硬约束禁止；
//  2. **把 discount_bp 塞进 `platform_settings` 或 `remark`**——会让
//     「等级折扣」出现第二个真源。定价路径（`LevelService.PriceFor`）
//     读的是 `identity_member_level_group_discounts`；两处一旦不一致，
//     就是静默算错钱；
//  3. **静默丢弃 discount_bp**——最坏：客户端提交「九折」，接口返回 201
//     且回显 9000，但库里没有任何折扣行，此后该等级订单全部按原价成交，
//     且没有任何错误可查。
//
// 因此 `discount_bp` 落到**折扣表**：它是「该等级在唯一营销组上的保留比例」。
// 折扣表的唯一键是「等级 × 营销组」，所以一个等级可以有多档折扣；契约的
// `discount_bp` 是单值，只能落到一个组上。规则与失败语义见 `Create`。
//
// `thresholds` **不落库**（库里没有列），只做校验与回读时的原样回显：
// 回读（列表）时该字段为 nil，这是**已知且显式**的差异，不做假装。
//
// # 数值口径
//
// `discount_bp` 是**万分比整数**（9000 = 九折）。任何一步转 float 都会在
// 1999×0.9 这类算式上差 1 分，而订单与账单都已按分落库。
package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// 会员等级字段的列宽 / 契约限制。
//
// 名称取**列宽与契约的较小者**（与 catalog 的营销组名称同一裁决）：
//   - 列宽 `identity_member_levels.name VARCHAR(50)`；
//   - 契约 `MemberLevelInput.name.maxLength = 64`。
//
// 按 50 收紧：超长会在 SQL 层以 1406 变成 500，而运营只会看到「服务器错误」。
const (
	memberLevelNameMaxRunes = 50
	// memberLevelRemarkMaxRunes 对齐 `remark VARCHAR(255)`。
	memberLevelRemarkMaxRunes = 255
	// memberLevelDiscountBPMin / Max 对齐契约的 `minimum: 1 / maximum: 10000`。
	//
	// 下限 1 而不是 0：0 表示「免费」，而免费不是折扣——允许 0 会让
	// 一次配置失误把某个等级的全部商品变成 0 元。真要免费应当走优惠券。
	memberLevelDiscountBPMin = 1
	memberLevelDiscountBPMax = 10000
	// memberLevelThresholdsMaxKeys 是 thresholds 对象允许的键数上界。
	//
	// 契约声明为 `additionalProperties: true` 的自由对象，没有上限。
	// 设 32 的理由：thresholds 的预期形态是「满 N 件 / 满 N 元 → 该档位」
	// 这类少量分段；上千个键只可能是误用（例如把整张商品表塞进来）。
	memberLevelThresholdsMaxKeys = 32
)

// 会员等级管理端的领域哨兵。
var (
	// ErrMemberLevelNameConflict 名称已被占用（对外 409）。
	ErrMemberLevelNameConflict = errors.New("identity: 会员等级名称已存在")
	// ErrMemberLevelDefaultGroupUnresolved 无法确定写折扣的目标营销组（对外 422）。
	ErrMemberLevelDefaultGroupUnresolved = errors.New("identity: 无法确定写折扣的目标营销组")
)

// MemberLevelAdminRepo 是管理端会员等级的持久化契约。
//
// 与 `LevelRepository`（定价路径的只读契约）分开：那个只给
// `ListEnabled` / `PriceFor` 用；若把写方法塞进去，定价路径的每个实现
// 也必须提供一个它永远不会调用的写方法——正是「合并接口让只读部署
// 无法实现」的老问题。
type MemberLevelAdminRepo interface {
	// ListLevelsWithCounts 返回全部等级（含停用）、各自的会员数与折扣比例。
	//
	// 会员数缺失必须补 0（不是省略）：管理端列表对每一行显示 member_count，
	// 省略会让前端把 undefined 渲染成空。
	ListLevelsWithCounts(ctx context.Context) ([]MemberLevelWithCount, error)
	// CountByName 返回同名等级数；excludeID 为 0 表示新建。
	CountByName(ctx context.Context, name string, excludeID uint64) (int64, error)
	// CreateLevel 插入一条等级并回读（含 created_at / updated_at）。
	CreateLevel(ctx context.Context, in MemberLevelCreateInput) (*MemberLevel, error)
	// UpsertDefaultDiscount 在指定营销组上写入该等级的保留比例。
	UpsertDefaultDiscount(ctx context.Context, levelID, groupID uint64, ratioBP int32) error
	// DefaultMarketingGroupID 返回可用作「等级默认折扣」落点的营销组 ID。
	//
	// 返回 (0, nil) 表示库中没有任何营销组；(id, nil) 表示恰好一个；
	// 多于一个返回 ErrMemberLevelDefaultGroupUnresolved——猜一个会让折扣
	// 落到运营没预期的组上，而打折是不可逆的资金损失。
	DefaultMarketingGroupID(ctx context.Context) (uint64, error)
}

// MemberLevelWithCount 是管理端等级列表行（等级 + 会员数 + 折扣）。
type MemberLevelWithCount struct {
	MemberLevel
	// MemberCount 是该等级下的未软删会员数；无会员时为 0。
	MemberCount int64
	// DiscountBP 是该等级的保留比例（万分比）。
	//
	// 0 表示**该等级没有配置折扣**（历史数据、或折扣写在多个营销组上
	// 因而无法用单值表达）。不做归一（例如伪造成 10000 = 不打折）：
	// 把「未配置」伪装成「不打折」会让运营以为配置已生效。
	DiscountBP int32
}

// MemberLevelCreateInput 是新建等级的领域入参。
//
// `Thresholds` **不落库**（库里没有列，见文件头）。它参与校验并原样回显，
// 但服务层不假装它被持久化了。
type MemberLevelCreateInput struct {
	Name       string
	DiscountBP int32
	// Thresholds 是自由形状的门槛配置；nil 与空对象等价。
	Thresholds map[string]any
	// Status 是启用状态；新建默认由 HTTP 层填入「启用」。
	Status MemberLevelStatus
	// Remark 是内部备注（契约没有该字段，但库里有一列，运营需要）。
	Remark *string
}

// Validate 校验新建入参。
func (in *MemberLevelCreateInput) Validate() error {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return errs.New(errs.CodePLTValidationFailed, "等级名称不能为空").
			WithFields(errs.FieldError{Field: "name", Message: "必填"})
	}
	if n := utf8.RuneCountInString(name); n > memberLevelNameMaxRunes {
		return errs.Newf(errs.CodePLTValidationFailed, "name 不得超过 %d 个字符（当前 %d）",
			memberLevelNameMaxRunes, n).
			WithFields(errs.FieldError{Field: "name", Message: "超过长度上限"})
	}
	if in.DiscountBP < memberLevelDiscountBPMin || in.DiscountBP > memberLevelDiscountBPMax {
		return errs.Newf(errs.CodePLTValidationFailed,
			"discount_bp 必须在 %d..%d 之间（万分比，9000 = 九折）：%d",
			memberLevelDiscountBPMin, memberLevelDiscountBPMax, in.DiscountBP).
			WithFields(errs.FieldError{Field: "discount_bp", Message: "超出允许范围"})
	}
	if len(in.Thresholds) > memberLevelThresholdsMaxKeys {
		return errs.Newf(errs.CodePLTValidationFailed,
			"thresholds 最多 %d 个键（当前 %d）",
			memberLevelThresholdsMaxKeys, len(in.Thresholds)).
			WithFields(errs.FieldError{Field: "thresholds", Message: "键数超出上限"})
	}
	if in.Remark != nil {
		if n := utf8.RuneCountInString(*in.Remark); n > memberLevelRemarkMaxRunes {
			return errs.Newf(errs.CodePLTValidationFailed,
				"remark 不得超过 %d 个字符（当前 %d）", memberLevelRemarkMaxRunes, n).
				WithFields(errs.FieldError{Field: "remark", Message: "超过长度上限"})
		}
	}
	if !in.Status.Valid() {
		return errs.Newf(errs.CodePLTValidationFailed, "等级状态非法：%d", in.Status)
	}
	return nil
}

// MemberLevelAdminService 是管理端会员等级的用例层。
type MemberLevelAdminService struct {
	repo MemberLevelAdminRepo
	now  func() time.Time
}

// NewMemberLevelAdminService 构造服务；repo 为 nil 即拒绝（fail-closed）。
func NewMemberLevelAdminService(repo MemberLevelAdminRepo) (*MemberLevelAdminService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: MemberLevelAdminRepo 不能为 nil（否则等级列表/新建无实现）")
	}
	return &MemberLevelAdminService{repo: repo, now: time.Now}, nil
}

// ready 是零值守卫：漏调构造函数时返回内部错误而不是空指针 panic。
func (s *MemberLevelAdminService) ready() error {
	if s == nil || s.repo == nil {
		return errs.New(errs.CodePLTInternal,
			"identity: MemberLevelAdminService 未初始化（必须用 NewMemberLevelAdminService 构造）")
	}
	return nil
}

// List 返回全部等级（含停用）与会员数。
//
// 不分页：等级是低频配置数据，行数是个位到十位数；契约的响应也只是
// `{data: [...]}`，没有 links。加 `?page=` 会让客户端以为支持翻页而实际被忽略。
func (s *MemberLevelAdminService) List(ctx context.Context) ([]MemberLevelWithCount, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListLevelsWithCounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("identity: 读取会员等级失败: %w", err)
	}
	// 坏行不静默跳过：等级影响定价，让某等级凭空消失是极难排查的现象
	// （与 LevelService.ListEnabled 同一裁决）。
	for i := range rows {
		if verr := rows[i].MemberLevel.Validate(); verr != nil {
			return nil, verr
		}
		if rows[i].MemberCount < 0 {
			return nil, errs.Newf(errs.CodePLTInternal,
				"会员等级 %d 的会员数为负（%d），数据损坏", rows[i].ID, rows[i].MemberCount)
		}
		if rows[i].DiscountBP < 0 || rows[i].DiscountBP > memberLevelDiscountBPMax {
			return nil, errs.Newf(errs.CodePLTInternal,
				"会员等级 %d 的折扣比例 %d 越界（0..%d），数据损坏",
				rows[i].ID, rows[i].DiscountBP, memberLevelDiscountBPMax)
		}
	}
	if rows == nil {
		rows = []MemberLevelWithCount{}
	}
	return rows, nil
}

// Create 新建会员等级，并在目标营销组上写入保留比例。
//
// # 为什么新建要连带写折扣
//
// 契约要求 `discount_bp` 必填，客户端提交它就期望「这个等级打这个折」。
// 只写等级、把折扣丢掉会让接口「看起来成功、实际没生效」（见文件头）。
//
// # 目标营销组怎么定
//
// 折扣表的唯一键是「等级 × 营销组」，因此一个等级可以有多档折扣；
// 契约的 `discount_bp` 是**单个**值，只能落到一个组上。规则：
//
//   - 库中**恰好一个**营销组 → 它就是默认组；
//   - 库中**没有**营销组 → 折扣无处可写，返回 422 并指明先建组；
//   - 库中**多个** → 无法确定该写哪个，返回 422 并说明。
//
// 不猜（例如取 sort_order 最小的那个）：猜错会让折扣落到运营没预期的组上，
// 而打折是不可逆的资金损失。运营看到 422 后可以先去整理营销组，
// 比事后发现「钱少了」便宜得多。取舍登记进 coordinatorTodo。
//
// # 顺序
//
// 「解析目标组 → 建等级 → 写折扣」而不是「建等级 → 解析组」：后者在
// 解析失败时会把等级留在库里，客户端拿到 422 却重试撞名称冲突，形成死循环。
//
// 折扣写入失败**必须冒泡**成 5xx，不得吞掉后返回 201：那会让
// 「等级已建、折扣没生效」静默发生。
func (s *MemberLevelAdminService) Create(ctx context.Context,
	in MemberLevelCreateInput) (*MemberLevelWithCount, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	normalized := in
	normalized.Name = strings.TrimSpace(normalized.Name)
	normalized.Remark = normalizeOptionalText(in.Remark)
	if verr := normalized.Validate(); verr != nil {
		return nil, verr
	}

	existing, err := s.repo.CountByName(ctx, normalized.Name, 0)
	if err != nil {
		return nil, fmt.Errorf("identity: 校验等级名称唯一性失败: %w", err)
	}
	if existing > 0 {
		// 409 而不是 422：参数本身没错，是与既有数据冲突；客户端处置是
		// 「换个名字重试」，与 422「改参数格式」不同。
		return nil, errs.New(errs.CodeIDNConflict, "等级名称已存在，请换一个名称").
			WithCause(ErrMemberLevelNameConflict)
	}

	groupID, gerr := s.repo.DefaultMarketingGroupID(ctx)
	if gerr != nil {
		if errors.Is(gerr, ErrMemberLevelDefaultGroupUnresolved) {
			return nil, errs.New(errs.CodePLTValidationFailed,
				"系统存在多个营销组，无法确定 discount_bp 应写入哪一个；"+
					"请先收敛为唯一的营销组，或改用「等级 × 营销组折扣」逐组配置").
				WithCause(gerr).
				WithFields(errs.FieldError{Field: "discount_bp", Message: "无法确定目标营销组"})
		}
		return nil, fmt.Errorf("identity: 解析目标营销组失败: %w", gerr)
	}
	if groupID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed,
			"系统尚未创建任何营销组，discount_bp 无处写入；请先创建营销组").
			WithFields(errs.FieldError{Field: "discount_bp", Message: "缺少可用的营销组"})
	}

	level, err := s.repo.CreateLevel(ctx, normalized)
	if err != nil {
		return nil, fmt.Errorf("identity: 新建会员等级失败: %w", err)
	}
	if level == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"identity: 新建会员等级后未返回等级行（适配器实现缺陷）")
	}

	if derr := s.repo.UpsertDefaultDiscount(ctx, level.ID, groupID, normalized.DiscountBP); derr != nil {
		return nil, fmt.Errorf("identity: 写入等级折扣失败（等级 %d，营销组 %d）: %w",
			level.ID, groupID, derr)
	}

	return &MemberLevelWithCount{
		MemberLevel: *level,
		MemberCount: 0,
		DiscountBP:  normalized.DiscountBP,
	}, nil
}

// normalizeOptionalText 去空白；全空白归一为 nil。
//
// 「传了空串」与「没传」在库里都存 NULL：运营清空备注输入框时期望的是
// 「没有备注」，而不是「一个空字符串」——后者会让 `remark IS NOT NULL`
// 的统计把它算成「有备注」。
func normalizeOptionalText(raw *string) *string {
	if raw == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
