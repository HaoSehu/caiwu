package billing

import (
	"context"
	"testing"
)

// TestIsRealGatewayTable 钉死 C-BIL-003 的通道边界。
//
// 这张表是七个资金路径共同的门禁（`payment.go`、`callback.go`、
// `callback_settlement.go`、`mix_payment.go`、`recharge.go`×2、
// `payment_model.go`）。任何一项翻转都会让对应链路整体放行或整体拒绝，
// 所以逐值断言，而不是只测「余额为假」。
func TestIsRealGatewayTable(t *testing.T) {
	cases := []struct {
		channel PaymentChannel
		want    bool
	}{
		{ChannelAlipay, true},
		{ChannelWechat, true},
		// 易支付：生产唯一实际网关，必须在白名单内。
		// 漏掉它会让支付/混付/充值/回调入账全部在 ValidateForInsert 被拒。
		{ChannelYipay, true},

		{ChannelBalance, false},
		{ChannelFree, false},
		{ChannelManual, false},

		// 未登记的取值一律判假：白名单式判定，未知值不得蒙混过关。
		{PaymentChannel("stripe"), false},
		{PaymentChannel("alipay_f2f"), false},
		{PaymentChannel(""), false},
		{PaymentChannel("YIPAY"), false},
	}

	for _, tc := range cases {
		if got := tc.channel.IsRealGateway(); got != tc.want {
			t.Errorf("IsRealGateway(%q) = %v, want %v", tc.channel, got, tc.want)
		}
	}
}

// TestValidateForInsertAcceptsYipay 保证 yipay 能写入 payments。
//
// 这是阶段 0 的核心验收点：如果只改了 IsRealGateway 而 ValidateForInsert
// 走了别的分支，问题仍会在写库前一步暴露。
func TestValidateForInsertAcceptsYipay(t *testing.T) {
	p := &Payment{
		InvoiceID:   42,
		UserID:      7,
		Channel:     ChannelYipay,
		Status:      PaymentPending,
		AmountCents: 10000,
	}
	if err := p.ValidateForInsert(); err != nil {
		t.Fatalf("yipay 支付记录应通过校验，实际: %v", err)
	}
}

// TestValidateForInsertRejectsBalance 确认余额不会混进 payments。
func TestValidateForInsertRejectsBalance(t *testing.T) {
	p := &Payment{
		InvoiceID:   42,
		UserID:      7,
		Channel:     ChannelBalance,
		Status:      PaymentPending,
		AmountCents: 10000,
	}
	if err := p.ValidateForInsert(); err == nil {
		t.Fatal("余额通道不得写入 payments（C-BIL-003）")
	}
}

// TestNormalizeGatewayKey 钉死历史别名归一规则。
//
// 渠道列表与下单客户端共用这一个函数：两处归一结果不一致会表现为
// 「列表里能选、下单说通道不存在」。
func TestNormalizeGatewayKey(t *testing.T) {
	cases := map[string]string{
		"yi_pay":     "yipay",
		"ali_pay":    "alipay",
		"YI_PAY":     "yipay",
		"  yi_pay ":  "yipay",
		"yipay":      "yipay",
		"alipay":     "alipay",
		"wechat":     "wechat",
		"alipay_f2f": "alipay_f2f",
		// 未知值原样返回（只做小写去空格），由白名单在上层拒绝。
		"Stripe": "stripe",
		"":       "",
	}
	for in, want := range cases {
		if got := NormalizeGatewayKey(in); got != want {
			t.Errorf("NormalizeGatewayKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// ── 渠道五维展开（2026-11-29 补齐） ─────────────────────────────────────

type fakeChannelReader struct {
	items []RechargeChannel
}

func (f *fakeChannelReader) ListRechargeChannels(context.Context) ([]RechargeChannel, error) {
	return f.items, nil
}

// TestChannelListExpandsPaymentTypes 同一插件两个支付方式必须展开成两行。
//
// 去重键若只用 `code`，`yipay:alipay` 与 `yipay:wxpay` 会被并成一行，
// 用户就永远选不到第二个。
func TestChannelListExpandsPaymentTypes(t *testing.T) {
	svc, err := NewRechargeChannelService(&fakeChannelReader{items: []RechargeChannel{
		{Code: "yipay", Name: "易支付", PluginName: "易支付", Enabled: true,
			PaymentTypes: []string{"alipay", "wxpay"}},
	}})
	if err != nil {
		t.Fatalf("NewRechargeChannelService: %v", err)
	}
	got, lerr := svc.List(context.Background())
	if lerr != nil {
		t.Fatalf("List: %v", lerr)
	}
	if len(got) != 2 {
		t.Fatalf("应展开为 2 行，实际 %d：%+v", len(got), got)
	}
	if got[0].PaymentType != "alipay" || got[0].OptionKey() != "yipay:alipay" {
		t.Fatalf("第一行不对: %+v", got[0])
	}
	if got[1].PaymentType != "wxpay" || got[1].OptionKey() != "yipay:wxpay" {
		t.Fatalf("第二行不对: %+v", got[1])
	}
	// 用户端只能看到渠道名，插件名不得混进来。
	if got[0].ChannelName != "支付宝" || got[1].ChannelName != "微信支付" {
		t.Fatalf("渠道展示名不对: %q / %q", got[0].ChannelName, got[1].ChannelName)
	}
}

// TestChannelListSingleGatewayNoPaymentTypes 无支付方式时退化成单行。
func TestChannelListSingleGatewayNoPaymentTypes(t *testing.T) {
	svc, _ := NewRechargeChannelService(&fakeChannelReader{items: []RechargeChannel{
		{Code: "alipay", Name: "支付宝", Enabled: true},
	}})
	got, _ := svc.List(context.Background())
	if len(got) != 1 {
		t.Fatalf("应为 1 行，实际 %d", len(got))
	}
	if got[0].OptionKey() != "alipay" {
		t.Fatalf("option_key 应回落到网关本身，实际 %q", got[0].OptionKey())
	}
	if got[0].ChannelName != "支付宝" {
		t.Fatalf("渠道名不对: %q", got[0].ChannelName)
	}
}

// TestChannelListSkipsUnknownGateway 契约枚举外的插件跳过（不影响其余）。
func TestChannelListSkipsUnknownGateway(t *testing.T) {
	svc, _ := NewRechargeChannelService(&fakeChannelReader{items: []RechargeChannel{
		{Code: "bogus", Name: "Bogus", Enabled: true},
		{Code: "yi_pay", Name: "易支付", Enabled: true, PaymentTypes: []string{"alipay"}},
	}})
	got, _ := svc.List(context.Background())
	if len(got) != 1 || got[0].Code != "yipay" {
		t.Fatalf("应只剩归一后的 yipay，实际 %+v", got)
	}
}
