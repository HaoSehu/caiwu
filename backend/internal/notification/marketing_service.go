package notification

// 营销与场景配置的用例层（见 marketing.go 的「覆盖端点」与三处契约错配说明）。
//
// # 本文件负责什么
//
//   - 入参归一（星期排序去重、`HH:mm:ss` → `HH:mm`、名称派生）；
//   - 跨字段的一致性校验（场景渠道与配置密文必须同时给出）；
//   - 把仓储的「已存在 / 不存在」翻译成域语义 —— 但**不**把已存在当错误以外的
//     处理方式（创建场景撞唯一键就是 409，不静默转成更新）。
//
// # 本文件不负责什么
//
//   - SQL：全部在 `cmd/adapter/notification_marketing.go`；
//   - 加密：密文由 HTTP 层用注入的 `SceneCipher` 产出（本域不持密钥）；
//   - 身份：claims / HMAC 身份由 HTTP 层解析后传入。
//
// # 为什么构造函数全部 fail-closed
//
// 三个 Store 为 nil 时，真正的失败会推迟到第一个请求（nil interface 调用 panic，
// 被 Recover 中间件兜成 500）。那会把「装配漏了」伪装成「服务端 bug」，
// 排障方向完全跑偏——与 `NewTemplateService` / `NewHandler` 的处理一致。

import (
	"context"
	"encoding/json"
	"errors"

	"caiwu/reconstruction/internal/platform/errs"
)

// SceneCipher 是场景配置的加密能力（装配层用 `APP_KEY` 构造）。
//
// 只暴露 `Encrypt`：本域回读时**不解密**（密文只透传，见本域红线）。
// 解密能力留给将来真正需要读取接收组的投递链路，届时单独评审。
type SceneCipher interface {
	Encrypt(plaintext string) (string, error)
}

// MarketingServiceDeps 是营销用例层的依赖集合，任一为 nil 即拒绝构造。
type MarketingServiceDeps struct {
	Scenes      SceneStore
	Campaigns   CouponCampaignStore
	Ambassadors AmbassadorStore
	Receipts    ReceiptStore
	Cipher      SceneCipher
}

// MarketingService 是「场景 / 发券活动 / 推广大使 / 渠道回执」的用例层。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 `NewMarketingService` 构造。
type MarketingService struct {
	scenes      SceneStore
	campaigns   CouponCampaignStore
	ambassadors AmbassadorStore
	receipts    ReceiptStore
	cipher      SceneCipher
}

// NewMarketingService 构造用例层；任一依赖为 nil 即拒绝。
//
// deps 按指针传入：结构体 80 字节，按值传递会触发 gocritic 的 hugeParam；
// 与 NewHandler / NewNoticeHandler 的 deps 口径一致也更利于将来加依赖。
func NewMarketingService(deps *MarketingServiceDeps) (*MarketingService, error) {
	if deps == nil {
		return nil, errors.New("notification: MarketingServiceDeps 不能为 nil（服务装配缺失）")
	}
	switch {
	case deps.Scenes == nil:
		return nil, errors.New("notification: MarketingServiceDeps.Scenes 不能为 nil（服务装配缺失）")
	case deps.Campaigns == nil:
		return nil, errors.New("notification: MarketingServiceDeps.Campaigns 不能为 nil（服务装配缺失）")
	case deps.Ambassadors == nil:
		return nil, errors.New("notification: MarketingServiceDeps.Ambassadors 不能为 nil（服务装配缺失）")
	case deps.Receipts == nil:
		return nil, errors.New("notification: MarketingServiceDeps.Receipts 不能为 nil（服务装配缺失）")
	case deps.Cipher == nil:
		// 没有加密器就无法创建场景配置；允许 nil 会让创建端点 500 而不是启动失败。
		return nil, errors.New("notification: MarketingServiceDeps.Cipher 不能为 nil（场景配置必须加密存储）")
	}
	return &MarketingService{
		scenes:      deps.Scenes,
		campaigns:   deps.Campaigns,
		ambassadors: deps.Ambassadors,
		receipts:    deps.Receipts,
		cipher:      deps.Cipher,
	}, nil
}

// ready 报告服务是否已构造（zerr 语义与 adapter 的 `ready()` 对齐）。
func (s *MarketingService) ready() error {
	if s == nil || s.scenes == nil || s.campaigns == nil ||
		s.ambassadors == nil || s.receipts == nil || s.cipher == nil {
		return errs.New(errs.CodePLTInternal,
			"notification: MarketingService 未初始化（必须用 NewMarketingService 构造）")
	}
	return nil
}

// ── 场景 ────────────────────────────────────────────────────────────────

// ListScenes 列出消息场景。
func (s *MarketingService) ListScenes(ctx context.Context, q *SceneQuery) ([]MessageScene, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if q == nil {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "场景列表查询条件不能为 nil")
	}
	if q.Audience != nil && !q.Audience.ValidForScene() {
		return nil, 0, errs.Newf(errs.CodePLTValidationFailed,
			"场景受众只能是 customer/admin，实际 %q", *q.Audience)
	}
	if q.Limit <= 0 || q.Offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页参数非法")
	}
	items, total, err := s.scenes.ListScenes(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		if verr := items[i].Validate(); verr != nil {
			// 适配器返回了脏数据（受众 / 场景编码不合法）：报错而不是把脏行塞进响应。
			return nil, 0, verr
		}
	}
	return items, total, nil
}

// CreateScene 创建一条场景配置。
//
// # 流程
//
//  1. 归一（校验名称/编码/渠道/变量）；
//  2. 序列化明文载荷 → 加密 → 填进 `ConfigurationEncrypted`；
//  3. 写配置行 + 场景↔模板关联（适配器在同一事务内完成）；
//  4. 返回进程内视图（名称、接收组、变量都可读，因为刚由我们加密）。
//
// 第 4 步的视图**只在本进程内可信**：同样的行从库里读回时名称会回落为编码
// （密文不可解）。这个差异是 schema 决定的，已在 marketing.go 文件头记录。
func (s *MarketingService) CreateScene(
	ctx context.Context, in *MessageSceneCreate,
) (*MessageScene, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if verr := in.Validate(); verr != nil {
		return nil, verr
	}
	plain, err := MarshalSceneConfiguration(in)
	if err != nil {
		return nil, err
	}
	sealed, err := s.cipher.Encrypt(string(plain))
	if err != nil {
		// 加密失败必须显式 500：**绝不**回落成明文入库（P0 R-23 的旧事故形态）。
		return nil, errs.New(errs.CodePLTInternal, "场景配置加密失败，已拒绝创建").WithCause(err)
	}
	in.ConfigurationEncrypted = sealed
	if verr := in.ValidateSealed(); verr != nil {
		return nil, verr
	}

	created, err := s.scenes.CreateScene(ctx, in)
	if err != nil {
		return nil, err
	}
	if created == nil {
		// 契约要求成功时返回场景；返回 nil 是适配器缺陷。
		return nil, errs.New(errs.CodePLTInternal, "场景创建未返回数据（实现缺陷）")
	}
	// 用入参补齐不可从库回读的字段（名称/接收组/变量）。
	created.Name = in.Name
	created.Variables = append([]string(nil), in.Variables...)
	if in.RecipientGroup != nil {
		group := *in.RecipientGroup
		created.RecipientGroup = &group
	}
	if len(created.Channels) == 0 {
		// 适配器未回填渠道：按入参渲染，避免创建响应里 channels 为空
		// （契约 required 含 channels，空数组会让前端以为「没有渠道」）。
		created.Channels = make([]SceneChannel, 0, len(in.Channels))
		for _, ch := range in.Channels {
			if sc, ok := sceneChannelOf(ch); ok {
				created.Channels = append(created.Channels, sc)
			}
		}
	}
	created.SecretsConfigured = true
	if verr := created.Validate(); verr != nil {
		return nil, verr
	}
	return created, nil
}

// ── 发券活动 ────────────────────────────────────────────────────────────

// ListCouponCampaigns 列出/翻页发券活动。
func (s *MarketingService) ListCouponCampaigns(
	ctx context.Context, q *CouponCampaignQuery,
) ([]CouponCampaign, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if q == nil {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "活动列表查询条件不能为 nil")
	}
	if q.Limit <= 0 || q.Offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页参数非法")
	}
	items, total, err := s.campaigns.ListCouponCampaigns(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		if verr := items[i].Validate(); verr != nil {
			return nil, 0, verr
		}
	}
	return items, total, nil
}

// CreateCouponCampaign 创建发券活动。
func (s *MarketingService) CreateCouponCampaign(
	ctx context.Context, in *CouponCampaignCreate,
) (*CouponCampaign, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if verr := in.Validate(); verr != nil {
		return nil, verr
	}
	created, err := s.campaigns.CreateCouponCampaign(ctx, in)
	if err != nil {
		return nil, err
	}
	if created == nil {
		return nil, errs.New(errs.CodePLTInternal, "活动创建未返回数据（实现缺陷）")
	}
	if created.CouponID == 0 {
		// 刚创建的活动还没有券，适配器无法反推 coupon_id；用入参补齐，
		// 保证创建响应里 coupon_id 与请求一致（否则前端会以为保存丢了）。
		created.CouponID = in.CouponID
	}
	if created.Audience == "" {
		created.Audience = couponCampaignAudienceAll
	}
	if verr := created.Validate(); verr != nil {
		return nil, verr
	}
	return created, nil
}

// couponCampaignAudienceAll 是活动人群的固定取值。
//
// 库表 `billing_coupon_campaigns` 没有任何人群定向列（weekdays/trigger_time 之外
// 只有券的面额与适用范围），因此「人群」只有一种真实取值。契约声明了
// all/new_users/churned/specific 四值，本实现只接受 all：
// 接受 specific 却不落库等于静默丢弃定向条件，那会让运营以为定向生效了。
const couponCampaignAudienceAll = "all"

// ── 推广大使 ────────────────────────────────────────────────────────────

// ListPromotionAmbassadors 列出/翻页推广大使档位。
func (s *MarketingService) ListPromotionAmbassadors(
	ctx context.Context, q *AmbassadorQuery,
) ([]PromotionAmbassador, int64, error) {
	if err := s.ready(); err != nil {
		return nil, 0, err
	}
	if q == nil {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "大使列表查询条件不能为 nil")
	}
	if q.Limit <= 0 || q.Offset < 0 {
		return nil, 0, errs.New(errs.CodePLTValidationFailed, "分页参数非法")
	}
	items, total, err := s.ambassadors.ListPromotionAmbassadors(ctx, q)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		if verr := items[i].Validate(); verr != nil {
			return nil, 0, verr
		}
	}
	return items, total, nil
}

// CreatePromotionAmbassador 创建推广大使档位。
//
// 名称由 `user_id` 指向会员的显示名/账号派生（表里没有 user_id 列，
// 见 marketing.go 文件头）：调用方**不**能直接指定名称，避免出现
// 「名称写着张三、实际没指派给任何人」的孤儿档位。
func (s *MarketingService) CreatePromotionAmbassador(
	ctx context.Context, in *AmbassadorCreate,
) (*PromotionAmbassador, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if verr := in.Validate(); verr != nil {
		return nil, verr
	}
	created, err := s.ambassadors.CreatePromotionAmbassador(ctx, in)
	if err != nil {
		return nil, err
	}
	if created == nil {
		return nil, errs.New(errs.CodePLTInternal, "大使档位创建未返回数据（实现缺陷）")
	}
	if verr := created.Validate(); verr != nil {
		return nil, verr
	}
	return created, nil
}

// ── 渠道回执 ────────────────────────────────────────────────────────────

// ApplyReceipt 应用一条渠道回执。
//
// 幂等与「不倒退」由 `ReceiptStore` 的契约保证（见 interface 注释），
// 本方法只做入参校验与错误归一。返回的 outcome 供审计与单测断言，
// HTTP 层一律 204（契约如此）。
func (s *MarketingService) ApplyReceipt(
	ctx context.Context, in *ReceiptInput,
) (ReceiptOutcome, error) {
	if err := s.ready(); err != nil {
		return ReceiptIgnored, err
	}
	if verr := in.Validate(); verr != nil {
		return ReceiptIgnored, verr
	}
	return s.receipts.ApplyReceipt(ctx, in)
}

// DecodeSceneConfiguration 解析（已解密的）场景配置载荷。
//
// 仅供测试与将来的投递链路使用：生产读路径不解密，因此本函数当前**没有
// 生产调用方**。写在这里而不是适配器，是为了让载荷的字段名与
// `MarshalSceneConfiguration` 成对维护——两处各写一份 JSON 结构体，
// 加字段时必然漏改一处。
func DecodeSceneConfiguration(plain []byte) (*SceneConfigurationPayload, error) {
	if len(plain) == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "场景配置载荷为空")
	}
	var payload SceneConfigurationPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "场景配置载荷不是合法 JSON")
	}
	return &payload, nil
}
