// 验证码投递适配器：实现 `identity.VerificationCodeSender`。
//
// # 职责
//
// 把「生成 + 落库 + 投递」串起来，并保证**三步的顺序与失败语义**：
//
//	① 生成码并写挑战行（带过期时间）
//	② 投递（短信 / 邮件）
//	③ 投递失败 → 把该挑战置 expired（不回滚删除，保留「发过码」的审计痕迹）
//
// # 为什么要区分投递渠道
//
// SMS 走已存在的 `sms.TestSender`（HTTP 网关，`SMS_GATEWAY_URL`）；
// Email 走本文件内的 SMTP 客户端（`SMTP_*`）。两者都是「把一段文本发出去」，
// 但鉴权、限流与失败原因完全不同，混成一个接口会让错误信息无法指向配置项。
package adapter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/sms"
)

// codeChannelSMS / codeChannelEmail 与 identity 域的渠道常量逐字一致。
const (
	codeChannelSMS   = "sms"
	codeChannelEmail = "email"
)

// CodeDeliverySender 实现 identity.VerificationCodeSender。
//
// 无内部可变状态，可并发共享；零值不可用。
type CodeDeliverySender struct {
	challenges *VerificationChallengeRepo
	// sms 为 nil 表示短信渠道未接入（发码端点会以「未接入」拒绝）。
	sms sms.TestSender
	// email 为 nil 表示邮件渠道未接入。
	email EmailCodeSender
	// smsSignature 是短信签名（多数网关要求）；为空时由网关决定。
	smsSignature string
	// binding 是挑战的会话绑定值。当前实现取空串（不与会话绑定），
	// 与「验证码只按 (purpose, channel, target) 命中」的校验口径一致。
	binding string
}

// CodeDeliveryDeps 是构造依赖。
type CodeDeliveryDeps struct {
	Challenges   *VerificationChallengeRepo
	SMS          sms.TestSender
	Email        EmailCodeSender
	SMSSignature string
}

// NewCodeDeliverySender 构造。
//
// **至少一个渠道**必须可用，否则发码永远是「未接入」——那种情况下装配层
// 不应构造本对象（它会让装配层误以为能力已就绪）。
func NewCodeDeliverySender(deps CodeDeliveryDeps) (*CodeDeliverySender, error) {
	if deps.Challenges == nil {
		return nil, errors.New("adapter: VerificationChallengeRepo 不能为 nil")
	}
	if deps.SMS == nil && deps.Email == nil {
		return nil, errors.New(
			"adapter: 短信与邮件渠道至少需要一个（都不接入时发码永远失败）")
	}
	return &CodeDeliverySender{
		challenges:   deps.Challenges,
		sms:          deps.SMS,
		email:        deps.Email,
		smsSignature: strings.TrimSpace(deps.SMSSignature),
	}, nil
}

var _ identity.VerificationCodeSender = (*CodeDeliverySender)(nil)

// EmailCodeSender 是邮件投递能力（验证码正文由本适配器生成）。
type EmailCodeSender interface {
	SendCodeEmail(ctx context.Context, to, purpose, code string) error
}

// SendCode 生成并投递一条验证码。
//
// 返回的错误**不含验证码与目标号码**：错误会进 problem 的 cause 与日志。
func (s *CodeDeliverySender) SendCode(ctx context.Context, channel, target, purpose string) error {
	if s == nil || s.challenges == nil {
		return errors.New("adapter: CodeDeliverySender 未初始化")
	}
	channel = strings.TrimSpace(channel)
	purpose = strings.TrimSpace(purpose)

	switch channel {
	case codeChannelSMS:
		if s.sms == nil {
			return fmt.Errorf("%w: 短信渠道未接入", identity.ErrAuthCapabilityUnwired)
		}
	case codeChannelEmail:
		if s.email == nil {
			return fmt.Errorf("%w: 邮件渠道未接入", identity.ErrAuthCapabilityUnwired)
		}
	default:
		return errors.New("adapter: 未知验证码渠道")
	}

	code, err := s.challenges.IssueChallenge(ctx, purpose, channel, target, s.binding)
	if err != nil {
		return err
	}

	// 投递失败：把挑战置 expired（不回滚删除，保留审计痕迹）。
	if derr := s.deliver(ctx, channel, target, purpose, code); derr != nil {
		if eerr := s.challenges.ExpireChallenge(ctx, purpose, channel, target); eerr != nil {
			// 作废失败只告警：投递已经失败，用户拿不到码，多一条 active 行
			// 也不会被误用（它同样过期）。但不能静默——记下来便于排查。
			slog.WarnContext(ctx, "作废投递失败的验证码挑战失败",
				slog.String("channel", channel), slog.String("error", eerr.Error()))
		}
		return fmt.Errorf("adapter: 验证码投递失败: %w", derr)
	}
	return nil
}

// deliver 按渠道投递。
func (s *CodeDeliverySender) deliver(ctx context.Context, channel, target, purpose, code string) error {
	switch channel {
	case codeChannelSMS:
		_, err := s.sms.SendTest(ctx, sms.TestSendRequest{
			Phones:       []string{target},
			Signature:    s.smsSignature,
			Content:      smsCodeContent(code, purpose),
			TemplateCode: "",
		})
		return err
	case codeChannelEmail:
		return s.email.SendCodeEmail(ctx, target, purpose, code)
	}
	return errors.New("adapter: 未知验证码渠道")
}

// codePurposeLabel 把用途翻成中文短语（用户看到的是短信正文）。
func codePurposeLabel(purpose string) string {
	switch purpose {
	case identity.PurposeRegister:
		return "注册"
	case identity.PurposeLogin:
		return "登录"
	case identity.PurposeResetPassword:
		return "重置密码"
	case identity.PurposeBindPhone, identity.PurposeBindEmail:
		return "绑定"
	default:
		// 未知用途不暴露内部标识，给中性描述。
		return "身份验证"
	}
}

// smsCodeContent 组装短信正文。
//
// 不含任何内部标识（purpose 原值、challenge_id）：短信可能被转发或截图。
func smsCodeContent(code, purpose string) string {
	return fmt.Sprintf("您的%s验证码是 %s，%d 分钟内有效。请勿转发给他人。",
		codePurposeLabel(purpose), code, int(verificationCodeTTL.Minutes()))
}
