package validate

import (
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// 一个用于测试的请求结构。json tag 决定对外字段名。
type sampleReq struct {
	Account  string `json:"account" validate:"required,email"`
	AmountC  int64  `json:"amount_cents" validate:"required,cents"`
	Nickname string `json:"nickname" validate:"max=8"`
	Channel  string `json:"channel" validate:"oneof=balance alipay mix"`
	Note     string `json:"note"`
}

func TestStructPasses(t *testing.T) {
	ok := sampleReq{Account: "a@b.com", AmountC: 100, Nickname: "ok", Channel: "balance"}
	if err := Struct(ok); err != nil {
		t.Fatalf("应通过校验: %v", err)
	}
}

func TestStructReportsFieldErrors(t *testing.T) {
	bad := sampleReq{Account: "not-an-email", AmountC: 0, Nickname: strings.Repeat("x", 9), Channel: "wechat"}
	err := Struct(bad)
	if err == nil {
		t.Fatal("应校验失败")
	}

	e := errs.As(err)
	if e == nil {
		t.Fatalf("应为 *errs.Error，实际 %T", err)
	}
	if e.Code != errs.CodePLTValidationFailed {
		t.Errorf("code = %s，期望 %s", e.Code, errs.CodePLTValidationFailed)
	}
	if got := errs.Status(e.Code); got != 422 {
		t.Errorf("status = %d，期望 422", got)
	}

	// 4 个字段都应报错，且字段名是 json tag（snake_case）
	got := map[string]string{}
	for _, f := range e.Fields {
		got[f.Field] = f.Message
	}
	for _, want := range []string{"account", "amount_cents", "nickname", "channel"} {
		if _, ok := got[want]; !ok {
			t.Errorf("缺少字段 %q 的错误，实际 %v", want, got)
		}
	}
	// 字段名不得是 Go 字段名
	if _, ok := got["AmountC"]; ok {
		t.Error("字段名应使用 json tag（amount_cents），而非 Go 名")
	}
}

func TestMessagesAreChinese(t *testing.T) {
	bad := sampleReq{Account: "", AmountC: -5, Nickname: strings.Repeat("x", 20), Channel: "x"}
	e := errs.As(Struct(bad))
	if e == nil {
		t.Fatal("应校验失败")
	}
	for _, f := range e.Fields {
		if f.Message == "" {
			t.Errorf("字段 %s 的错误文案为空", f.Field)
		}
		// 不得出现原始 tag 名（不泄露内部实现）
		for _, tag := range []string{"required", "cents", "max=", "oneof="} {
			if strings.Contains(f.Message, tag) {
				t.Errorf("字段 %s 的文案泄露了 tag %q: %q", f.Field, tag, f.Message)
			}
		}
		// 必须是中文
		if !containsHan(f.Message) {
			t.Errorf("字段 %s 的文案不含中文: %q", f.Field, f.Message)
		}
	}
}

func containsHan(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// TestCentsRejectsZeroAndNegative 锁定「金额必须为正」的领域规则。
func TestCentsRejectsZeroAndNegative(t *testing.T) {
	for _, amt := range []int64{0, -1, -100} {
		req := sampleReq{Account: "a@b.com", AmountC: amt, Channel: "balance"}
		if err := Struct(req); err == nil {
			t.Errorf("金额 %d 应被拒（最小货币单位必须 > 0）", amt)
		}
	}
	if err := Struct(sampleReq{Account: "a@b.com", AmountC: 1, Channel: "balance"}); err != nil {
		t.Errorf("金额 1 分应通过: %v", err)
	}
}

// TestNonStructInput 传入非结构体时不得 panic，也不泄露内部错误。
func TestNonStructInput(t *testing.T) {
	err := Struct("not a struct")
	if err == nil {
		t.Fatal("非结构体应报错")
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("应为 *errs.Error，实际 %T", err)
	}
	if e.Code != errs.CodePLTValidationFailed {
		t.Errorf("code = %s", e.Code)
	}
	// detail 不得包含 validator 的内部类型信息
	if strings.Contains(e.Detail, "validator") || strings.Contains(e.Detail, "struct") {
		t.Errorf("detail 泄露内部信息: %q", e.Detail)
	}
}

// TestUnknownTagFallsBack 未登记的 tag 不得泄露 tag 名。
func TestUnknownTagFallsBack(t *testing.T) {
	type unknown struct {
		X string `json:"x" validate:"alpha"`
	}
	e := errs.As(Struct(unknown{X: "123"}))
	if e == nil {
		t.Fatal("应校验失败")
	}
	if len(e.Fields) == 0 {
		t.Fatal("应有字段错误")
	}
	if msg := e.Fields[0].Message; strings.Contains(msg, "alpha") {
		t.Errorf("未登记 tag 的文案泄露了 tag 名: %q", msg)
	}
}

// TestStructIsReusable 共享 validator 实例不应串味（并发安全的前置检查）。
func TestStructIsReusable(t *testing.T) {
	good := sampleReq{Account: "a@b.com", AmountC: 1, Channel: "balance"}
	bad := sampleReq{}
	for i := 0; i < 50; i++ {
		if err := Struct(good); err != nil {
			t.Fatalf("第 %d 次：好输入应通过: %v", i, err)
		}
		if err := Struct(bad); err == nil {
			t.Fatalf("第 %d 次：坏输入应失败", i)
		}
	}
}

// TestErrorMessageIsProblem 错误应能直接交给 WriteProblem 渲染。
func TestErrorMessageIsProblem(t *testing.T) {
	e := errs.As(Struct(sampleReq{}))
	if e == nil {
		t.Fatal("应校验失败")
	}
	if errors.Unwrap(e) == nil && e.Cause() != nil {
		t.Errorf("cause 行为不一致")
	}
	if !strings.Contains(e.Error(), "参数校验失败") {
		t.Errorf("Error() 应含中文摘要: %q", e.Error())
	}
}

// TestMessageForAllTags 覆盖 messageFor 的全部 tag 分支。
//
// 这些分支决定用户看到的文案；未覆盖意味着某个字段校验失败时会落到
// default 的「格式不正确」，用户不知道具体哪里错了。
func TestMessageForAllTags(t *testing.T) {
	type req struct {
		Email  string `json:"email" validate:"email"`
		URL    string `json:"url" validate:"url"`
		MinLen string `json:"min_len" validate:"min=3"`
		MaxLen string `json:"max_len" validate:"max=2"`
		Len    string `json:"len" validate:"len=4"`
		Gte    int    `json:"gte" validate:"gte=5"`
		Lte    int    `json:"lte" validate:"lte=4"`
		UUID   string `json:"uuid" validate:"uuid"`
		E164   string `json:"e164" validate:"e164"`
	}
	bad := req{
		Email: "x", URL: "not a url",
		MinLen: "a", MaxLen: "long", Len: "abc",
		Gte: 1, Lte: 10,
		UUID: "not-uuid", E164: "123",
	}
	e := errs.As(Struct(bad))
	if e == nil {
		t.Fatal("应校验失败")
	}
	seen := map[string]string{}
	for _, f := range e.Fields {
		seen[f.Field] = f.Message
	}
	// 每个字段都应有独立文案，且不是 default 的「格式不正确」
	for field, msg := range seen {
		if msg == "格式不正确" {
			t.Errorf("字段 %s 落到了 default 文案，说明该 tag 未在 messageFor 登记", field)
		}
		if msg == "" {
			t.Errorf("字段 %s 文案为空", field)
		}
	}
	// 抽查具体文案
	if m := seen["min_len"]; !strings.Contains(m, "3") {
		t.Errorf("min 文案应含参数 3: %q", m)
	}
	if m := seen["uuid"]; m != "ID 格式不正确" {
		t.Errorf("uuid 文案 = %q", m)
	}
}

// TestCentsUnsignedKinds 覆盖 validateCents 的 uint 分支。
func TestCentsUnsignedKinds(t *testing.T) {
	type cents struct {
		A uint64 `json:"a" validate:"cents"`
	}
	if err := Struct(cents{A: 1}); err != nil {
		t.Errorf("uint 金额 1 应通过: %v", err)
	}
	if err := Struct(cents{A: 0}); err == nil {
		t.Error("uint 金额 0 应被拒")
	}
}

// TestCentsRejectsNonIntegerKind 覆盖 validateCents 的 default 分支。
//
// 金额字段声明成字符串/浮点时，cents 规则必须**拒绝**而非放行——
// 否则「金额一律整数最小单位」的红线会在类型层面被绕过。
func TestCentsRejectsNonIntegerKind(t *testing.T) {
	type bad struct {
		A string `json:"a" validate:"cents"`
	}
	if err := Struct(bad{A: "100"}); err == nil {
		t.Error("非整数类型的 cents 字段必须被拒（金额不得用字符串/浮点）")
	}
}
