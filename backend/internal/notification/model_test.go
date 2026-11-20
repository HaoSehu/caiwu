package notification

import (
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

var baseTime = time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

// validUUID 是一个固定请求键，避免每个用例重复粘贴长串。
const validUUID = "0f8fad5b-d9cb-469f-a165-70867728950e"

// assertCode 断言错误链里的业务错误码。
func assertCode(t *testing.T, err error, want errs.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("期望错误码 %s，实际 nil", want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望业务错误码 %s，实际非业务错误：%v", want, err)
	}
	if e.Code != want {
		t.Fatalf("错误码 = %s，期望 %s（detail=%s）", e.Code, want, e.Detail)
	}
}

// ── 枚举 ──

func TestEnumsValid(t *testing.T) {
	for _, c := range []Channel{ChannelMessage, ChannelEmail, ChannelSMS} {
		if !c.Valid() {
			t.Errorf("渠道 %q 应合法", c)
		}
	}
	if Channel("mail").Valid() {
		t.Error("mail 不是合法渠道别名")
	}
	if Channel("").Valid() {
		t.Error("空渠道不应合法")
	}

	for _, p := range []Purpose{PurposeNotification, PurposeSystem, PurposeVerification} {
		if !p.Valid() {
			t.Errorf("用途 %q 应合法", p)
		}
	}
	if Purpose("marketing").Valid() {
		t.Error("marketing 不是合法用途")
	}

	for _, a := range []Audience{AudienceUser, AudienceCustomer, AudienceAdmin} {
		if !a.Valid() {
			t.Errorf("受众 %q 应合法", a)
		}
	}
	if Audience("root").Valid() {
		t.Error("root 不是合法受众")
	}
	// user 是模板存量值，不能作为场景受众。
	if AudienceUser.ValidForScene() {
		t.Error("user 不应能作为场景受众")
	}
	if !AudienceCustomer.ValidForScene() || !AudienceAdmin.ValidForScene() {
		t.Error("customer/admin 应能作为场景受众")
	}
}

func TestDeliveryStatusSemantics(t *testing.T) {
	if !DeliveryPending.Valid() || DeliveryFailed.Valid() == false {
		t.Fatal("已声明状态应合法")
	}
	if DeliveryStatus("sent").Valid() {
		t.Error("sent 不是合法状态")
	}
	for _, s := range []DeliveryStatus{DeliveryAccepted, DeliveryDelivered, DeliveryFailed, DeliveryUnknown} {
		if !s.Terminal() {
			t.Errorf("%q 应是终态", s)
		}
	}
	for _, s := range []DeliveryStatus{DeliveryPending, DeliveryProcessing} {
		if s.Terminal() {
			t.Errorf("%q 不应是终态", s)
		}
	}
	if DeliveryStatus("bogus").Terminal() {
		t.Error("未知状态不应算终态")
	}
	if !DeliveryAccepted.Success() || !DeliveryDelivered.Success() {
		t.Error("accepted/delivered 应是成功")
	}
	for _, s := range []DeliveryStatus{DeliveryPending, DeliveryProcessing, DeliveryFailed, DeliveryUnknown} {
		if s.Success() {
			t.Errorf("%q 不应算成功", s)
		}
	}
}

func TestAttemptStatusAndResult(t *testing.T) {
	for _, s := range []AttemptStatus{AttemptProcessing, AttemptSuccess, AttemptFailed, AttemptUnknown} {
		if !s.Valid() {
			t.Errorf("%q 应合法", s)
		}
	}
	if AttemptStatus("done").Valid() {
		t.Error("done 不是合法尝试状态")
	}
	for _, r := range []AttemptResult{ResultSuccess, ResultFailed} {
		if !r.Valid() {
			t.Errorf("%q 应合法", r)
		}
	}
	if AttemptResult("unknown").Valid() {
		t.Error("旧口径只有 success/failed")
	}
}

// ── 模板校验 ──

func validTemplate() *Template {
	sub := "订单支付成功"
	return &Template{
		ID:        1,
		Channel:   ChannelEmail,
		Code:      "invoice.paid",
		Name:      "支付成功通知",
		Audience:  AudienceCustomer,
		Subject:   &sub,
		Content:   "您的订单 {{order_no}} 已支付 {{amount}} 元。",
		Variables: []string{"order_no", "amount"},
		Enabled:   true,
	}
}

func TestTemplateValidateAcceptsValid(t *testing.T) {
	if err := validTemplate().Validate(); err != nil {
		t.Fatalf("合法模板被拒绝：%v", err)
	}
}

func TestTemplateValidateRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Template)
	}{
		{"nil", nil},
		{"空渠道", func(x *Template) { x.Channel = "" }},
		{"渠道别名", func(x *Template) { x.Channel = "mail" }},
		{"code 为空", func(x *Template) { x.Code = "" }},
		{"code 含空格", func(x *Template) { x.Code = "invoice paid" }},
		{"code 超长", func(x *Template) { x.Code = strings.Repeat("a", maxTokenLen+1) }},
		{"名称为空", func(x *Template) { x.Name = "  " }},
		{"名称超长", func(x *Template) { x.Name = strings.Repeat("名", maxNameLen+1) }},
		{"描述超长", func(x *Template) { x.Description = strings.Repeat("x", maxDescriptionLen+1) }},
		{"非法受众", func(x *Template) { x.Audience = "root" }},
		{"非法场景", func(x *Template) { sc := "bad scene"; x.SceneCode = &sc }},
		{"正文为空", func(x *Template) { x.Content = "   " }},
		{"邮件缺主题", func(x *Template) { x.Subject = nil }},
		{"邮件空主题", func(x *Template) { s := " "; x.Subject = &s }},
		{"邮件主题超长", func(x *Template) { s := strings.Repeat("主", maxSubjectLen+1); x.Subject = &s }},
		{"短信带主题", func(x *Template) {
			s := "主题"
			x.Channel = ChannelSMS
			x.Subject = &s
		}},
		{"站内信带主题", func(x *Template) {
			s := "主题"
			x.Channel = ChannelMessage
			x.Subject = &s
		}},
		{"变量名非法", func(x *Template) { x.Variables = []string{"order no"} }},
		{"变量名以数字开头", func(x *Template) { x.Variables = []string{"1abc"} }},
		{"变量重复", func(x *Template) { x.Variables = []string{"a", "a"} }},
		{"供应商映射变量非法", func(x *Template) {
			x.ProviderVariables = map[string]string{"bad name": "up"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tpl *Template
			if tc.mutate != nil {
				tpl = validTemplate()
				tc.mutate(tpl)
			}
			if err := tpl.Validate(); err == nil {
				t.Fatal("应拒绝非法模板")
			}
		})
	}
}

func TestTemplateValidateRejectionHasValidationCode(t *testing.T) {
	tpl := validTemplate()
	tpl.Name = ""
	assertCode(t, tpl.Validate(), errs.CodePLTValidationFailed)
}

// ── 消息流水 ──

func validMessage() *Message {
	return &Message{
		EventKey:     strings.Repeat("a", 64),
		Scene:        "invoice.paid",
		Purpose:      PurposeNotification,
		BusinessType: "invoice",
		BusinessID:   42,
		CreatedAt:    baseTime,
	}
}

func TestMessageValidate(t *testing.T) {
	if err := validMessage().Validate(); err != nil {
		t.Fatalf("合法消息被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Message)
	}{
		{"nil", nil},
		{"摘要过短", func(m *Message) { m.EventKey = strings.Repeat("a", 63) }},
		{"摘要非十六进制", func(m *Message) { m.EventKey = strings.Repeat("z", 64) }},
		{"场景为空", func(m *Message) { m.Scene = "" }},
		{"场景含非法字符", func(m *Message) { m.Scene = "invoice paid" }},
		{"用途非法", func(m *Message) { m.Purpose = "promo" }},
		{"业务类型为空", func(m *Message) { m.BusinessType = "" }},
		{"业务 ID 为 0", func(m *Message) { m.BusinessID = 0 }},
		{"时间为零值", func(m *Message) { m.CreatedAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var msg *Message
			if tc.mutate != nil {
				msg = validMessage()
				tc.mutate(msg)
			}
			if err := msg.Validate(); err == nil {
				t.Fatal("应拒绝非法消息")
			}
		})
	}
}

// ── 投递行校验 ──

func pendingDelivery() *Delivery {
	return &Delivery{
		ID:               7,
		RecipientID:      3,
		RequestKey:       validUUID,
		Channel:          ChannelEmail,
		ChannelName:      "主邮件通道",
		PayloadEncrypted: "ciphertext",
		Status:           DeliveryPending,
		NextAttemptAt:    baseTime,
		QueueAfter:       baseTime,
		CreatedAt:        baseTime,
		UpdatedAt:        baseTime,
	}
}

func TestDeliveryValidate(t *testing.T) {
	if err := pendingDelivery().Validate(); err != nil {
		t.Fatalf("合法 pending 投递被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Delivery)
	}{
		{"nil", nil},
		{"ID 为 0", func(d *Delivery) { d.ID = 0 }},
		{"接收对象为 0", func(d *Delivery) { d.RecipientID = 0 }},
		{"请求键非 UUID", func(d *Delivery) { d.RequestKey = "abc" }},
		{"渠道非法", func(d *Delivery) { d.Channel = "wechat" }},
		{"通道名称超长", func(d *Delivery) { d.ChannelName = strings.Repeat("x", maxChannelNameLen+1) }},
		{"载荷为空", func(d *Delivery) { d.PayloadEncrypted = "" }},
		{"状态非法", func(d *Delivery) { d.Status = "sent" }},
		{"next_attempt 为零值", func(d *Delivery) { d.NextAttemptAt = time.Time{} }},
		{"queue_after 为零值", func(d *Delivery) { d.QueueAfter = time.Time{} }},
		{"错误码非法字符", func(d *Delivery) { d.ErrorCode = "vendor said: bad" }},
		{"processing 无租约", func(d *Delivery) { d.Status = DeliveryProcessing }},
		{"processing 无截止时间", func(d *Delivery) {
			d.Status = DeliveryProcessing
			d.LeaseKey = "worker-1"
		}},
		{"pending 持有租约", func(d *Delivery) { d.LeaseKey = "worker-1" }},
		{"pending 有租约截止时间", func(d *Delivery) {
			until := baseTime.Add(time.Minute)
			d.LeaseUntil = &until
		}},
		{"终态但零尝试", func(d *Delivery) {
			d.Status = DeliveryDelivered
		}},
		{"成功状态带错误码", func(d *Delivery) {
			d.Status = DeliveryDelivered
			d.Attempts = 1
			d.ErrorCode = "boom"
		}},
		{"失败状态无错误码", func(d *Delivery) {
			d.Status = DeliveryFailed
			d.Attempts = 1
		}},
		{"unknown 无错误码", func(d *Delivery) {
			d.Status = DeliveryUnknown
			d.Attempts = 1
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d *Delivery
			if tc.mutate != nil {
				d = pendingDelivery()
				tc.mutate(d)
			}
			if err := d.Validate(); err == nil {
				t.Fatal("应拒绝非法投递行")
			}
		})
	}
}

func TestDeliveryValidateUppercaseUUID(t *testing.T) {
	d := pendingDelivery()
	d.RequestKey = "0F8FAD5B-D9CB-469F-A165-70867728950E"
	if err := d.Validate(); err != nil {
		t.Fatalf("大写十六进制 UUID 应合法：%v", err)
	}
}

func TestDeliveryValidateProcessingWithLease(t *testing.T) {
	d := pendingDelivery()
	d.Status = DeliveryProcessing
	d.Attempts = 1
	d.LeaseKey = "worker-1"
	until := baseTime.Add(time.Minute)
	d.LeaseUntil = &until
	if err := d.Validate(); err != nil {
		t.Fatalf("持有租约的 processing 投递应合法：%v", err)
	}
}

// ── 领取状态机 ──

func TestCanClaim(t *testing.T) {
	d := pendingDelivery()
	if d.CanClaim(baseTime) != true {
		t.Error("到达 next_attempt_at 应可领取")
	}
	if d.CanClaim(baseTime.Add(-time.Second)) {
		t.Error("未到 time 不应可领取")
	}
	d.Status = DeliveryProcessing
	if d.CanClaim(baseTime) {
		t.Error("非 pending 不应可领取")
	}
	var nilDelivery *Delivery
	if nilDelivery.CanClaim(baseTime) {
		t.Error("nil 不应可领取")
	}
}

func TestClaimTransitions(t *testing.T) {
	d := pendingDelivery()
	if err := d.Claim("worker-1", baseTime, time.Minute); err != nil {
		t.Fatalf("合法领取被拒绝：%v", err)
	}
	if d.Status != DeliveryProcessing || d.Attempts != 1 || d.LeaseKey != "worker-1" {
		t.Fatalf("领取后状态错误：%+v", d)
	}
	if d.LeaseUntil == nil || !d.LeaseUntil.Equal(baseTime.Add(time.Minute)) {
		t.Fatal("租约截止时间不正确")
	}
}

func TestDeliveryClaimRejections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Delivery)
		lease   string
		now     time.Time
		ttl     time.Duration
		wantErr bool
	}{
		{"nil", nil, "w", baseTime, time.Minute, true},
		{"租约为空", func(*Delivery) {}, "", baseTime, time.Minute, true},
		{"租约含空格", func(*Delivery) {}, "worker 1", baseTime, time.Minute, true},
		{"租约超长", func(*Delivery) {}, strings.Repeat("w", maxTokenLen+1), baseTime, time.Minute, true},
		{"租约时长为 0", func(*Delivery) {}, "w", baseTime, 0, true},
		{"尚未到时间", func(d *Delivery) { d.NextAttemptAt = baseTime.Add(time.Hour) }, "w", baseTime, time.Minute, true},
		{"队列租约未到期", func(d *Delivery) { d.QueueAfter = baseTime.Add(time.Hour) }, "w", baseTime, time.Minute, true},
		{"已 processing", func(d *Delivery) { d.Status = DeliveryProcessing }, "w", baseTime, time.Minute, true},
		{"已 delivered", func(d *Delivery) { d.Status = DeliveryDelivered }, "w", baseTime, time.Minute, true},
		{"尝试次数溢出", func(d *Delivery) { d.Attempts = ^uint32(0) }, "w", baseTime, time.Minute, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d *Delivery
			if tc.mutate != nil {
				d = pendingDelivery()
				tc.mutate(d)
			}
			err := d.Claim(tc.lease, tc.now, tc.ttl)
			if tc.wantErr && err == nil {
				t.Fatal("应拒绝")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("不应拒绝：%v", err)
			}
		})
	}
}

// ── 完成状态机 ──

func processingDelivery() *Delivery {
	d := pendingDelivery()
	d.Status = DeliveryProcessing
	d.Attempts = 1
	d.LeaseKey = "worker-1"
	until := baseTime.Add(time.Minute)
	d.LeaseUntil = &until
	return d
}

func TestFinishSuccess(t *testing.T) {
	d := processingDelivery()
	if err := d.FinishSuccess(DeliveryDelivered, baseTime); err != nil {
		t.Fatalf("成功落定被拒绝：%v", err)
	}
	if d.Status != DeliveryDelivered || d.LeaseKey != "" || d.LeaseUntil != nil {
		t.Fatalf("成功落定后状态错误：%+v", d)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("落定后应仍为合法行：%v", err)
	}
}

func TestFinishSuccessRejections(t *testing.T) {
	d := processingDelivery()
	if err := d.FinishSuccess(DeliveryFailed, baseTime); err == nil {
		t.Error("failed 不能作为成功终态")
	}
	d.Status = DeliveryPending
	if err := d.FinishSuccess(DeliveryDelivered, baseTime); err == nil {
		t.Error("非 processing 不能完成")
	}
	var nilDelivery *Delivery
	if err := nilDelivery.FinishSuccess(DeliveryDelivered, baseTime); err == nil {
		t.Error("nil 应被拒绝")
	}
}

func TestFinishFailureRetriesThenTerminal(t *testing.T) {
	d := processingDelivery()
	// attempts=1，上限 3 → 可重试
	retry, err := d.FinishFailure("smtp_timeout", baseTime, 3, time.Minute, time.Hour)
	if err != nil {
		t.Fatalf("失败记录被拒绝：%v", err)
	}
	if !retry || d.Status != DeliveryPending {
		t.Fatalf("应退回 pending，实际 retry=%v status=%s", retry, d.Status)
	}
	if d.ErrorCode != "smtp_timeout" {
		t.Error("失败原因应保留")
	}
	if d.NextAttemptAt != baseTime.Add(time.Minute) {
		t.Errorf("退避时间 = %s，期望 %s", d.NextAttemptAt, baseTime.Add(time.Minute))
	}
	if d.LeaseKey != "" || d.LeaseUntil != nil {
		t.Error("退回 pending 必须清空租约")
	}

	// 再领取一次并失败：attempts=2 < 3 → 仍可重试，退避翻倍
	secondAt := d.NextAttemptAt
	if claimErr := d.Claim("worker-2", secondAt, time.Minute); claimErr != nil {
		t.Fatalf("二次领取失败：%v", claimErr)
	}
	retry, err = d.FinishFailure("smtp_timeout", secondAt, 3, time.Minute, time.Hour)
	if err != nil || !retry {
		t.Fatalf("第二次应仍可重试：retry=%v err=%v", retry, err)
	}
	if want := secondAt.Add(2 * time.Minute); !d.NextAttemptAt.Equal(want) {
		t.Errorf("第二次退避应翻倍：得到 %s，期望 %s", d.NextAttemptAt, want)
	}

	// 第三次失败：attempts=3 == 上限 → 终态 failed
	thirdAt := d.NextAttemptAt
	if claimErr := d.Claim("worker-3", thirdAt, time.Minute); claimErr != nil {
		t.Fatalf("三次领取失败：%v", claimErr)
	}
	retry, err = d.FinishFailure("smtp_timeout", thirdAt, 3, time.Minute, time.Hour)
	if err != nil {
		t.Fatalf("第三次记录失败被拒绝：%v", err)
	}
	if retry || d.Status != DeliveryFailed {
		t.Fatalf("尝试耗尽应落 failed，实际 retry=%v status=%s", retry, d.Status)
	}
	if d.LeaseKey != "" {
		t.Error("终态必须清空租约")
	}
}

func TestFinishFailureRejections(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(*Delivery)
		errCode     string
		maxAttempts uint32
		base        time.Duration
		max         time.Duration
	}{
		{"nil", nil, "x", 1, time.Minute, time.Hour},
		{"非 processing", func(d *Delivery) { d.Status = DeliveryPending }, "x", 1, time.Minute, time.Hour},
		{"空错误码", func(*Delivery) {}, "", 1, time.Minute, time.Hour},
		{"错误码含空格", func(*Delivery) {}, "vendor down", 1, time.Minute, time.Hour},
		{"错误码超长", func(*Delivery) {}, strings.Repeat("e", maxTokenLen+1), 1, time.Minute, time.Hour},
		{"上限为 0", func(*Delivery) {}, "x", 0, time.Minute, time.Hour},
		{"退避 base 为 0", func(*Delivery) {}, "x", 1, 0, time.Hour},
		{"退避 max < base", func(*Delivery) {}, "x", 1, time.Hour, time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d *Delivery
			if tc.mutate != nil {
				d = processingDelivery()
				tc.mutate(d)
			}
			if _, err := d.FinishFailure(tc.errCode, baseTime, tc.maxAttempts, tc.base, tc.max); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestFailPermanently(t *testing.T) {
	d := processingDelivery()
	if err := d.FailPermanently("invalid_address", baseTime); err != nil {
		t.Fatalf("不可重试失败被拒绝：%v", err)
	}
	if d.Status != DeliveryFailed || d.LeaseKey != "" {
		t.Fatalf("失败终态状态错误：%+v", d)
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("落定后应为合法行：%v", err)
	}

	again := processingDelivery()
	again.Status = DeliveryPending
	if err := again.FailPermanently("x", baseTime); err == nil {
		t.Error("非 processing 不能标记失败")
	}
	again = processingDelivery()
	if err := again.FailPermanently("", baseTime); err == nil {
		t.Error("空错误码应被拒绝")
	}
	var nilDelivery *Delivery
	if err := nilDelivery.FailPermanently("x", baseTime); err == nil {
		t.Error("nil 应被拒绝")
	}
}

func TestMarkUnknownIsTerminal(t *testing.T) {
	d := processingDelivery()
	if err := d.MarkUnknown("gateway_timeout", baseTime); err != nil {
		t.Fatalf("unknown 被拒绝：%v", err)
	}
	if d.Status != DeliveryUnknown {
		t.Fatalf("状态 = %s，期望 unknown", d.Status)
	}
	if !d.Status.Terminal() {
		t.Error("unknown 必须是终态")
	}
	if err := d.Validate(); err != nil {
		t.Fatalf("落定后应为合法行：%v", err)
	}
	// unknown 不得被重新领取
	if err := d.Claim("worker-9", baseTime.Add(time.Hour), time.Minute); err == nil {
		t.Error("终态投递不应能再被领取")
	}

	pending := pendingDelivery()
	if err := pending.MarkUnknown("x", baseTime); err == nil {
		t.Error("非 processing 不能标记 unknown")
	}
	noCode := processingDelivery()
	if err := noCode.MarkUnknown("", baseTime); err == nil {
		t.Error("空错误码应被拒绝")
	}
	var nilDelivery *Delivery
	if err := nilDelivery.MarkUnknown("x", baseTime); err == nil {
		t.Error("nil 应被拒绝")
	}
}

// ── 租约回收 ──

func TestRecoverExpiredLeaseRetries(t *testing.T) {
	d := processingDelivery() // attempts=1, lease until baseTime+1m
	before := baseTime.Add(30 * time.Second)
	if _, err := d.RecoverExpiredLease(before, 3, time.Minute, time.Hour); err == nil {
		t.Error("租约未到期不应回收")
	}
	now := baseTime.Add(2 * time.Minute)
	retry, err := d.RecoverExpiredLease(now, 3, time.Minute, time.Hour)
	if err != nil {
		t.Fatalf("回收被拒绝：%v", err)
	}
	if !retry || d.Status != DeliveryPending {
		t.Fatalf("应退回 pending：retry=%v status=%s", retry, d.Status)
	}
	if d.ErrorCode != LeaseExpiredCode {
		t.Errorf("错误码 = %q，期望 %q", d.ErrorCode, LeaseExpiredCode)
	}
	if !d.NextAttemptAt.After(now) {
		t.Error("回收后必须安排未来重试时间")
	}
	if d.LeaseKey != "" || d.LeaseUntil != nil {
		t.Error("回收后必须清空租约")
	}
}

func TestRecoverExpiredLeaseExhausted(t *testing.T) {
	d := processingDelivery()
	d.Attempts = 3
	now := baseTime.Add(2 * time.Minute)
	retry, err := d.RecoverExpiredLease(now, 3, time.Minute, time.Hour)
	if err != nil {
		t.Fatalf("回收被拒绝：%v", err)
	}
	if retry || d.Status != DeliveryFailed {
		t.Fatalf("预算耗尽应落 failed：retry=%v status=%s", retry, d.Status)
	}
}

func TestRecoverExpiredLeaseRejections(t *testing.T) {
	now := baseTime.Add(2 * time.Minute)
	cases := []struct {
		name    string
		mutate  func(*Delivery)
		max     uint32
		base    time.Duration
		retryAt time.Duration
	}{
		{"nil", nil, 3, time.Minute, time.Hour},
		{"非 processing", func(d *Delivery) { d.Status = DeliveryPending }, 3, time.Minute, time.Hour},
		{"无租约截止", func(d *Delivery) { d.LeaseUntil = nil }, 3, time.Minute, time.Hour},
		{"attempts 为 0", func(d *Delivery) { d.Attempts = 0 }, 3, time.Minute, time.Hour},
		{"上限为 0", func(*Delivery) {}, 0, time.Minute, time.Hour},
		{"base 为 0", func(*Delivery) {}, 3, 0, time.Hour},
		{"max < base", func(*Delivery) {}, 3, time.Hour, time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d *Delivery
			if tc.mutate != nil {
				d = processingDelivery()
				tc.mutate(d)
			}
			if _, err := d.RecoverExpiredLease(now, tc.max, tc.base, tc.retryAt); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

// ── 退避 ──

func TestRetryBackoff(t *testing.T) {
	base := time.Minute
	ceiling := 10 * time.Minute
	cases := []struct {
		attempt uint32
		want    time.Duration
	}{
		{0, 0},
		{1, time.Minute},
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{4, 8 * time.Minute},
		{5, 10 * time.Minute},
		{100, 10 * time.Minute},
	}
	for _, tc := range cases {
		if got := RetryBackoff(tc.attempt, base, ceiling); got != tc.want {
			t.Errorf("RetryBackoff(%d) = %s，期望 %s", tc.attempt, got, tc.want)
		}
	}
	if got := RetryBackoff(3, 0, ceiling); got != 0 {
		t.Error("base 为 0 应返回 0")
	}
	if got := RetryBackoff(3, base, 0); got != 0 {
		t.Error("max 为 0 应返回 0")
	}
	// 大 base 与 max 相等时必须直接返回 max（防溢出/长循环）
	if got := RetryBackoff(50, ceiling, ceiling); got != ceiling {
		t.Errorf("base=ceiling 时应恒为 ceiling，实际 %s", got)
	}
}

// ── 尝试日志 ──

func processingAttempt() *AttemptLog {
	return &AttemptLog{
		DeliveryID: 9,
		AttemptNo:  1,
		Status:     AttemptProcessing,
		CreatedAt:  baseTime,
	}
}

func TestAttemptLogValidate(t *testing.T) {
	if err := processingAttempt().Validate(); err != nil {
		t.Fatalf("processing 尝试应合法：%v", err)
	}
	finished := baseTime.Add(time.Second)
	done := processingAttempt()
	done.Status = AttemptSuccess
	done.FinishedAt = &finished
	if err := done.Validate(); err != nil {
		t.Fatalf("成功尝试应合法：%v", err)
	}

	cases := []struct {
		name   string
		mutate func(*AttemptLog)
	}{
		{"nil", nil},
		{"投递 ID 为 0", func(l *AttemptLog) { l.DeliveryID = 0 }},
		{"序号为 0", func(l *AttemptLog) { l.AttemptNo = 0 }},
		{"状态非法", func(l *AttemptLog) { l.Status = "queued" }},
		{"错误码非法", func(l *AttemptLog) { l.ErrorCode = "bad code" }},
		{"开始时间为零", func(l *AttemptLog) { l.CreatedAt = time.Time{} }},
		{"processing 有结束时间", func(l *AttemptLog) { l.FinishedAt = &finished }},
		{"已结束但无结束时间", func(l *AttemptLog) { l.Status = AttemptSuccess }},
		{"结束早于开始", func(l *AttemptLog) {
			l.Status = AttemptFailed
			l.ErrorCode = "boom"
			early := baseTime.Add(-time.Second)
			l.FinishedAt = &early
		}},
		{"成功带错误码", func(l *AttemptLog) {
			l.Status = AttemptSuccess
			l.ErrorCode = "boom"
			l.FinishedAt = &finished
		}},
		{"失败无错误码", func(l *AttemptLog) {
			l.Status = AttemptFailed
			l.FinishedAt = &finished
		}},
		{"unknown 无错误码", func(l *AttemptLog) {
			l.Status = AttemptUnknown
			l.FinishedAt = &finished
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var l *AttemptLog
			if tc.mutate != nil {
				l = processingAttempt()
				tc.mutate(l)
			}
			if err := l.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestAttemptLogFinish(t *testing.T) {
	l := processingAttempt()
	if err := l.Finish(AttemptFailed, "smtp_550", 120, baseTime.Add(2*time.Second)); err != nil {
		t.Fatalf("关闭尝试被拒绝：%v", err)
	}
	if l.Status != AttemptFailed || l.DurationMS != 120 || l.FinishedAt == nil {
		t.Fatalf("关闭后状态错误：%+v", l)
	}
	// 重复关闭必须拒绝（否则审计事实会被覆盖）
	if err := l.Finish(AttemptSuccess, "", 0, baseTime.Add(3*time.Second)); err == nil {
		t.Error("重复关闭应被拒绝")
	}
}

func TestAttemptLogFinishRejections(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*AttemptLog)
		status AttemptStatus
		at     time.Time
	}{
		{"nil", nil, AttemptSuccess, baseTime},
		{"关闭成 processing", func(*AttemptLog) {}, AttemptProcessing, baseTime.Add(time.Second)},
		{"关闭成未知状态", func(*AttemptLog) {}, AttemptStatus("done"), baseTime.Add(time.Second)},
		{"结束早于开始", func(*AttemptLog) {}, AttemptSuccess, baseTime.Add(-time.Second)},
		{"非 processing", func(l *AttemptLog) { l.Status = AttemptSuccess }, AttemptSuccess, baseTime.Add(time.Second)},
		{"失败缺错误码", func(*AttemptLog) {}, AttemptFailed, baseTime.Add(time.Second)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var l *AttemptLog
			if tc.mutate != nil {
				l = processingAttempt()
				tc.mutate(l)
			}
			if err := l.Finish(tc.status, "", 0, tc.at); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
	// 成功但带错误码 → Finish 内部 Validate 拒绝
	l := processingAttempt()
	if err := l.Finish(AttemptSuccess, "oops", 1, baseTime.Add(time.Second)); err == nil {
		t.Error("成功尝试带错误码应被拒绝")
	}
}

// ── 旧口径尝试记录 ──

func validAttemptRecord() *AttemptRecord {
	return &AttemptRecord{
		MessageLogID: 3,
		AttemptNo:    1,
		Result:       ResultFailed,
		ErrorCode:    "smtp_550",
		ErrorMsg:     "收件地址被拒收",
		DurationMS:   80,
		CreatedAt:    baseTime,
		FinishedAt:   baseTime.Add(time.Second),
	}
}

func TestAttemptRecordValidate(t *testing.T) {
	if err := validAttemptRecord().Validate(); err != nil {
		t.Fatalf("合法记录被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*AttemptRecord)
	}{
		{"nil", nil},
		{"日志 ID 为 0", func(r *AttemptRecord) { r.MessageLogID = 0 }},
		{"序号为 0", func(r *AttemptRecord) { r.AttemptNo = 0 }},
		{"结果非法", func(r *AttemptRecord) { r.Result = "unknown" }},
		{"错误码非法", func(r *AttemptRecord) { r.ErrorCode = "bad code" }},
		{"摘要超长", func(r *AttemptRecord) { r.ErrorMsg = strings.Repeat("错", maxErrorMsgLen+1) }},
		{"开始为零", func(r *AttemptRecord) { r.CreatedAt = time.Time{} }},
		{"结束为零", func(r *AttemptRecord) { r.FinishedAt = time.Time{} }},
		{"结束早于开始", func(r *AttemptRecord) { r.FinishedAt = baseTime.Add(-time.Second) }},
		{"成功带错误信息", func(r *AttemptRecord) { r.Result = ResultSuccess }},
		{"失败无错误码", func(r *AttemptRecord) { r.ErrorCode = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var r *AttemptRecord
			if tc.mutate != nil {
				r = validAttemptRecord()
				tc.mutate(r)
			}
			if err := r.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestAttemptRecordSuccess(t *testing.T) {
	r := validAttemptRecord()
	r.Result = ResultSuccess
	r.ErrorCode = ""
	r.ErrorMsg = ""
	if err := r.Validate(); err != nil {
		t.Fatalf("成功记录应合法：%v", err)
	}
}

// ── 场景配置与乐观锁 ──

func validConfig() *MessageConfiguration {
	return &MessageConfiguration{
		Audience:               AudienceCustomer,
		MessageType:            "invoice.paid",
		ConfigurationEncrypted: "cipher",
		Revision:               3,
	}
}

func TestMessageConfigurationValidate(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("合法配置被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*MessageConfiguration)
	}{
		{"nil", nil},
		{"受众 user", func(c *MessageConfiguration) { c.Audience = AudienceUser }},
		{"受众非法", func(c *MessageConfiguration) { c.Audience = "root" }},
		{"场景为空", func(c *MessageConfiguration) { c.MessageType = "" }},
		{"场景含空格", func(c *MessageConfiguration) { c.MessageType = "invoice paid" }},
		{"密文为空", func(c *MessageConfiguration) { c.ConfigurationEncrypted = "" }},
		{"revision 为 0", func(c *MessageConfiguration) { c.Revision = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var c *MessageConfiguration
			if tc.mutate != nil {
				c = validConfig()
				tc.mutate(c)
			}
			if err := c.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

func TestNextRevision(t *testing.T) {
	c := validConfig()
	got, err := c.NextRevision(3)
	if err != nil || got != 4 {
		t.Fatalf("NextRevision(3) = %d, %v；期望 4", got, err)
	}
	if _, err := c.NextRevision(0); err == nil {
		t.Error("未带 revision 应被拒绝")
	}
	if _, err := c.NextRevision(2); err == nil {
		t.Error("revision 冲突应被拒绝")
	}
	c.Revision = ^uint32(0)
	if _, err := c.NextRevision(^uint32(0)); err == nil {
		t.Error("revision 溢出应被拒绝")
	}
	// 非法配置在算版本前就应被拒绝
	bad := validConfig()
	bad.Audience = AudienceUser
	if _, err := bad.NextRevision(3); err == nil {
		t.Error("非法配置应被拒绝")
	}
}

// ── 场景模板关联 ──

func validSceneTemplate() *SceneTemplate {
	return &SceneTemplate{
		Audience:     AudienceCustomer,
		SceneCode:    "invoice.paid",
		Channel:      ChannelEmail,
		TemplateCode: "invoice.paid",
	}
}

func TestSceneTemplateValidate(t *testing.T) {
	if err := validSceneTemplate().Validate(); err != nil {
		t.Fatalf("合法关联被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*SceneTemplate)
	}{
		{"nil", nil},
		{"受众 user", func(s *SceneTemplate) { s.Audience = AudienceUser }},
		{"受众非法", func(s *SceneTemplate) { s.Audience = "x" }},
		{"场景含空格", func(s *SceneTemplate) { s.SceneCode = "bad scene" }},
		{"渠道非法", func(s *SceneTemplate) { s.Channel = "push" }},
		{"模板编码为空", func(s *SceneTemplate) { s.TemplateCode = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s *SceneTemplate
			if tc.mutate != nil {
				s = validSceneTemplate()
				tc.mutate(s)
			}
			if err := s.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

// ── 公告已读 ──

func TestNoticeReadValidate(t *testing.T) {
	ok := &NoticeRead{UserID: 1, ArticleID: 2, ReadAt: baseTime}
	if err := ok.Validate(); err != nil {
		t.Fatalf("合法已读被拒绝：%v", err)
	}
	cases := []struct {
		name   string
		mutate func(*NoticeRead)
	}{
		{"nil", nil},
		{"用户为 0", func(n *NoticeRead) { n.UserID = 0 }},
		{"公告为 0", func(n *NoticeRead) { n.ArticleID = 0 }},
		{"时间为零值", func(n *NoticeRead) { n.ReadAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var n *NoticeRead
			if tc.mutate != nil {
				n = &NoticeRead{UserID: 1, ArticleID: 2, ReadAt: baseTime}
				tc.mutate(n)
			}
			if err := n.Validate(); err == nil {
				t.Fatal("应拒绝")
			}
		})
	}
}

// ── 变量 JSON 解析 ──

func TestParseTemplateVariables(t *testing.T) {
	names, err := ParseTemplateVariables([]byte(`["order_no","amount"]`))
	if err != nil {
		t.Fatalf("合法变量被拒绝：%v", err)
	}
	if len(names) != 2 || names[0] != "order_no" {
		t.Fatalf("解析结果错误：%v", names)
	}
	// 空输入视为「没有变量」
	empty, err := ParseTemplateVariables(nil)
	if err != nil || empty != nil {
		t.Fatalf("空输入应返回 nil,nil；实际 %v,%v", empty, err)
	}
	if _, err := ParseTemplateVariables([]byte(`{"a":"b"}`)); err == nil {
		t.Error("对象类型应被拒绝")
	}
	if _, err := ParseTemplateVariables([]byte(`["bad name"]`)); err == nil {
		t.Error("非法变量名应被拒绝")
	}
	if _, err := ParseTemplateVariables([]byte(`["a","a"]`)); err == nil {
		t.Error("重复变量应被拒绝")
	}
}

// ── 其他工具契约 ──

func TestClockNowIsUTC(t *testing.T) {
	if loc := ClockNow().Location(); loc != time.UTC {
		t.Fatalf("ClockNow 必须返回 UTC，实际 %v", loc)
	}
}

func TestClockFunc(t *testing.T) {
	fixed := ClockFunc(func() time.Time { return baseTime })
	if !fixed.Now().Equal(baseTime) {
		t.Error("ClockFunc 未工作")
	}
}

func TestRetryPolicyValidate(t *testing.T) {
	if err := DefaultRetryPolicy().Validate(); err != nil {
		t.Fatalf("默认策略应合法：%v", err)
	}
	if err := (RetryPolicy{}).Validate(); err == nil {
		t.Error("零值策略应被拒绝")
	}
	if err := (RetryPolicy{MaxAttempts: 1, Base: time.Minute, Max: time.Second}).Validate(); err == nil {
		t.Error("max < base 应被拒绝")
	}
}

func TestErrSentinelsDistinct(t *testing.T) {
	sentinels := []error{ErrDeliveryNotFound, ErrNoDueDelivery, ErrLeaseLost,
		ErrDeliveryExists, ErrTemplateNotFound}
	for i, a := range sentinels {
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				t.Fatalf("哨兵错误重复：%v 与 %v", a, b)
			}
		}
	}
}
