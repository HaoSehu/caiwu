package notification

// 模板解析与渲染。
//
// # 为什么「渲染失败」必须报错而不是静默替换空串
//
// 旧系统曾出现「变量没传 → 正文里留下 `{{order_no}}` 或空字符串」的事故：
// 用户收到一条没有金额/单号的「您的订单已支付」通知，客服无法凭此定位，
// 而发出方以为投递成功。因此本实现坚持：
//   - 模板里出现未声明变量（占位符拼错）→ 拒绝渲染；
//   - 已声明变量没有取值 → 拒绝渲染；
//   - 取值类型不是字符串（数字/对象）→ 拒绝渲染，由调用方显式格式化。
//
// # 为什么渲染是纯函数
//
// 投递 worker 可能在事务外的异步路径调用它。纯函数（不读库、不取时钟、
// 不写日志）保证同样的模板与变量永远得到同样的结果，出问题可以离线复现；
// 也让它能直接对模板正文做单测，不需要数据库。
//
// # 变量边界
//
// 占位符只认 `{{name}}`（允许内部空白 `{{ name }}`），name 的合法字符集与
// 模板声明的变量名一致。**不做递归展开**：变量值里若含 `{{x}}` 会被原样
// 输出——递归展开会让「用户填写的备注」变成模板注入（用户在备注里写
// `{{admin_url}}` 就能让通知里出现任意内容）。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 渲染产物的上限。
//
// 短信/邮件的渠道侧都有长度上限，超长内容会被网关截断或直接拒绝；
// 在本地就拒绝比让渠道中途失败更容易定位。上限取值宽松（远大于正常正文），
// 只拦截「变量被塞进整段 HTML」这类明显异常。
const (
	maxRenderedSubject = 4096
	maxRenderedContent = 256 * 1024
)

// ErrTemplateNotFound 表示模板不存在（含「存在但已停用」）。
//
// 用哨兵供调用方分支；对外渲染错误码时映射为 CodeNTFTemplateNotFound。
var ErrTemplateNotFound = errors.New("notification: 通知模板不存在")

// TemplateRepository 是模板读取的持久化契约。
//
// 适配器必须：
//   - 按 `(channel, code)` 精确查找（唯一键即此），**不跨渠道兜底**：
//     短信模板拿去发邮件会得到一份没有主题的正文；
//   - `GetByCode` 返回停用模板时**不得**自行过滤，由服务层判定
//     （否则「模板存在但停用」会被误报成「不存在」，运营排查方向就错了）；
//   - 无行时返回 ErrTemplateNotFound。
type TemplateRepository interface {
	// GetByCode 按渠道 + 编码读取模板（含停用）。
	GetByCode(ctx context.Context, channel Channel, code string) (*Template, error)
	// ListEnabledForScene 返回某受众某场景某渠道下**启用**的模板，
	// 按 sort_order 升序（候选顺序），同 sort_order 以 code 升序保证确定性。
	ListEnabledForScene(ctx context.Context, audience Audience, sceneCode string, channel Channel) ([]*Template, error)
}

// Rendered 是渲染结果。
type Rendered struct {
	TemplateID uint64
	Subject    string
	Content    string
}

// TemplateService 是模板解析与渲染的用例层。
type TemplateService struct {
	repo TemplateRepository
}

// NewTemplateService 构造模板服务。
//
// **fail-closed**：repo 为 nil 直接拒绝，漏注入属于装配错误。
func NewTemplateService(repo TemplateRepository) (*TemplateService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: TemplateRepository 不能为 nil（服务装配缺失）")
	}
	return &TemplateService{repo: repo}, nil
}

// Resolve 按渠道 + 编码解析一个可用模板。
//
// 停用模板与不存在一律按「不可用」返回 CodeNTFTemplateNotFound 语义的哨兵：
// 对发布方而言两者都是「这个场景现在发不出去」，但错误文案要区分，
// 否则运营会在模板列表里找不到那个「明明存在」的模板。
func (s *TemplateService) Resolve(ctx context.Context, channel Channel, code string) (*Template, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: TemplateService 未初始化（必须用 NewTemplateService 构造）")
	}
	if !channel.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "模板渠道非法：%q", channel)
	}
	if !validToken(code) {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "模板编码非法：%q", code)
	}
	t, err := s.repo.GetByCode(ctx, channel, code)
	if err != nil {
		if errors.Is(err, ErrTemplateNotFound) {
			return nil, errs.Newf(errs.CodeNTFTemplateNotFound,
				"模板 %s/%s 不存在", channel, code)
		}
		return nil, fmt.Errorf("notification: 读取模板 %s/%s 失败: %w", channel, code, err)
	}
	if t == nil {
		return nil, errs.Newf(errs.CodeNTFTemplateNotFound, "模板 %s/%s 不存在", channel, code)
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	if t.Channel != channel {
		// 适配器按错误键返回了别的渠道：说明 WHERE 条件漏了 channel，
		// 用错误渠道的模板渲染会得到空主题或超长短信。
		return nil, errs.Newf(errs.CodeNTFDeliveryFailed,
			"模板 %s/%s 的渠道为 %q（适配器查询条件错误）", channel, code, t.Channel)
	}
	if t.ID == 0 {
		return nil, errs.Newf(errs.CodeNTFTemplateNotFound,
			"模板 %s/%s 缺少主键（适配器未填充 ID）", channel, code)
	}
	if !t.Enabled {
		return nil, errs.Newf(errs.CodeNTFTemplateNotFound,
			"模板 %s/%s 已停用", channel, code)
	}
	return t, nil
}

// ResolveForScene 解析场景在某渠道下的首选模板。
//
// 多模板候选是旧系统的事实（一个场景可以有多个同渠道模板，按 sort_order 选），
// 但本项目**只取第一条**：自动 fallback 到第二个模板会让「发的到底是哪套文案」
// 变得不可预期，且渠道失败时换模板重发等于对用户发两条不同内容。
// 需要真正切换时应显式停用前一个。
func (s *TemplateService) ResolveForScene(
	ctx context.Context,
	audience Audience,
	sceneCode string,
	channel Channel,
) (*Template, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"notification: TemplateService 未初始化（必须用 NewTemplateService 构造）")
	}
	if !audience.ValidForScene() {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"场景受众只能是 customer/admin，实际 %q", audience)
	}
	if !validToken(sceneCode) {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "场景编码非法：%q", sceneCode)
	}
	if !channel.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "模板渠道非法：%q", channel)
	}
	items, err := s.repo.ListEnabledForScene(ctx, audience, sceneCode, channel)
	if err != nil {
		return nil, fmt.Errorf("notification: 读取场景 %s 的模板失败: %w", sceneCode, err)
	}
	candidates := make([]*Template, 0, len(items))
	for _, t := range items {
		if t == nil || !t.Enabled || t.Channel != channel {
			continue
		}
		if t.SceneCode != nil && *t.SceneCode != sceneCode {
			// 关联表按 scene_code 查，若返回的行标着另一个场景，
			// 说明 join 条件写错了；静默过滤会把配置错误藏起来。
			return nil, errs.Newf(errs.CodeNTFDeliveryFailed,
				"模板 %s 的场景为 %q，与查询场景 %q 不符（适配器查询条件错误）",
				t.Code, *t.SceneCode, sceneCode)
		}
		if verr := t.Validate(); verr != nil {
			return nil, verr
		}
		candidates = append(candidates, t)
	}
	if len(candidates) == 0 {
		return nil, errs.Newf(errs.CodeNTFTemplateNotFound,
			"场景 %s 在渠道 %s 下没有启用模板", sceneCode, channel)
	}
	// 稳定排序：适配器承诺有序，但服务层不信任「承诺」——
	// 数据库默认顺序不可依赖，同一配置两次解析出不同模板会让人抓不到规律。
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].SortOrder != candidates[j].SortOrder {
			return candidates[i].SortOrder < candidates[j].SortOrder
		}
		return candidates[i].Code < candidates[j].Code
	})
	return candidates[0], nil
}

// Render 渲染模板。
//
// vars 必须覆盖模板声明的全部变量，且**不允许多余键里出现未声明的占位符**：
// 正文里出现未声明变量即视为模板配置错误（拼写/漏登记），拒绝渲染。
// 所有值必须是字符串——金额、时间等格式化由调用方完成，避免本域对
// 展示格式产生第二次口径。
func (s *TemplateService) Render(t *Template, vars map[string]string) (*Rendered, error) {
	if t == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "notification: 模板不能为 nil")
	}
	if err := t.Validate(); err != nil {
		return nil, err
	}
	declared := make(map[string]struct{}, len(t.Variables))
	for _, name := range t.Variables {
		declared[name] = struct{}{}
	}
	for _, name := range t.Variables {
		if _, ok := vars[name]; !ok {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s 缺少变量 %q 的取值", t.Code, name)
		}
	}
	content, err := renderPlaceholders(t.Code, "正文", t.Content, declared, vars)
	if err != nil {
		return nil, err
	}
	if len(content) > maxRenderedContent {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"渲染后的正文 %d 字节超过上限 %d", len(content), maxRenderedContent)
	}
	out := &Rendered{TemplateID: t.ID, Content: content}
	if t.Subject != nil {
		subject, serr := renderPlaceholders(t.Code, "主题", *t.Subject, declared, vars)
		if serr != nil {
			return nil, serr
		}
		if len(subject) > maxRenderedSubject {
			return nil, errs.Newf(errs.CodePLTValidationFailed,
				"渲染后的主题 %d 字节超过上限 %d", len(subject), maxRenderedSubject)
		}
		out.Subject = subject
	}
	return out, nil
}

// renderPlaceholders 单遍扫描替换 `{{name}}`。
//
// 单遍而不是 `strings.ReplaceAll` 逐变量替换：
//   - ReplaceAll 会把「变量值里恰好含另一个占位符」二次替换（模板注入）；
//   - 单遍可以顺便检测未声明的占位符，并且 O(n) 与变量个数无关。
//
// 未闭合的 `{{` 视为模板语法错误：静默保留会让用户看到裸花括号，
// 而错误发生在渲染期能准确定位到模板编码与字段。
func renderPlaceholders(
	code, field, src string,
	declared map[string]struct{},
	vars map[string]string,
) (string, error) {
	var b strings.Builder
	b.Grow(len(src))
	for {
		start := strings.Index(src, "{{")
		if start < 0 {
			b.WriteString(src)
			break
		}
		b.WriteString(src[:start])
		rest := src[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s 的%s存在未闭合的占位符（起始位置 %d）", code, field, start)
		}
		name := strings.TrimSpace(rest[:end])
		if !validVarName(name) {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s 的%s包含非法占位符 %q", code, field, name)
		}
		if _, ok := declared[name]; !ok {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s 的%s使用了未声明的变量 %q（请在 variables 中登记）", code, field, name)
		}
		value, ok := vars[name]
		if !ok {
			return "", errs.Newf(errs.CodePLTValidationFailed,
				"模板 %s 的%s缺少变量 %q 的取值", code, field, name)
		}
		b.WriteString(value)
		src = rest[end+2:]
	}
	return b.String(), nil
}

// ClockNow 是给适配器用的便捷时钟（UTC），避免各适配器各写一份 time.Now().UTC()。
//
// 放在本域而不是 platform：它只是本域对「时间一律 UTC」的落地，
// 不属于跨域契约。
func ClockNow() time.Time { return time.Now().UTC() }
