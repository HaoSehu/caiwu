package notification

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// fakeTemplateRepo 是模板仓储替身。
type fakeTemplateRepo struct {
	byCode   map[string]*Template
	scene    map[string][]*Template
	codeErr  error
	sceneErr error
}

func (f *fakeTemplateRepo) GetByCode(_ context.Context, channel Channel, code string) (*Template, error) {
	if f.codeErr != nil {
		return nil, f.codeErr
	}
	t, ok := f.byCode[string(channel)+"/"+code]
	if !ok {
		return nil, ErrTemplateNotFound
	}
	return t, nil
}

func (f *fakeTemplateRepo) ListEnabledForScene(
	_ context.Context, audience Audience, sceneCode string, channel Channel,
) ([]*Template, error) {
	if f.sceneErr != nil {
		return nil, f.sceneErr
	}
	return f.scene[string(audience)+"/"+sceneCode+"/"+string(channel)], nil
}

func newTemplateService(t *testing.T, repo *fakeTemplateRepo) *TemplateService {
	t.Helper()
	s, err := NewTemplateService(repo)
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	return s
}

// smsTemplate 是短信模板：无主题、有供应商模板号。
func smsTemplate() *Template {
	pid := "SMS_10086"
	return &Template{
		ID:                 11,
		Channel:            ChannelSMS,
		Code:               "verify.code",
		Name:               "验证码",
		Audience:           AudienceCustomer,
		Content:            "您的验证码是 {{code}}，{{minutes}} 分钟内有效。",
		Variables:          []string{"code", "minutes"},
		ProviderTemplateID: &pid,
		Enabled:            true,
	}
}

// ── 构造器 ──

func TestNewTemplateServiceFailClosed(t *testing.T) {
	if _, err := NewTemplateService(nil); err == nil {
		t.Fatal("nil 仓储应被拒绝")
	}
}

// ── Resolve ──

func TestResolveSuccess(t *testing.T) {
	tpl := validTemplate()
	repo := &fakeTemplateRepo{byCode: map[string]*Template{
		"email/invoice.paid": tpl,
	}}
	s := newTemplateService(t, repo)
	got, err := s.Resolve(context.Background(), ChannelEmail, "invoice.paid")
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if got.ID != tpl.ID {
		t.Errorf("ID = %d，期望 %d", got.ID, tpl.ID)
	}
}

func TestResolveNotFound(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{}})
	_, err := s.Resolve(context.Background(), ChannelEmail, "nope")
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
}

func TestResolveDisabled(t *testing.T) {
	tpl := validTemplate()
	tpl.Enabled = false
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{
		"email/invoice.paid": tpl,
	}})
	_, err := s.Resolve(context.Background(), ChannelEmail, "invoice.paid")
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
	if !strings.Contains(errs.As(err).Detail, "停用") {
		t.Errorf("停用模板的错误文案应说明停用，实际 %q", errs.As(err).Detail)
	}
}

func TestResolveChannelMismatch(t *testing.T) {
	tpl := validTemplate() // email 模板
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{
		// 适配器按错误键返回了 email 模板
		"sms/invoice.paid": tpl,
	}})
	_, err := s.Resolve(context.Background(), ChannelSMS, "invoice.paid")
	assertCode(t, err, errs.CodeNTFDeliveryFailed)
}

func TestResolveMissingID(t *testing.T) {
	tpl := validTemplate()
	tpl.ID = 0
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{
		"email/invoice.paid": tpl,
	}})
	_, err := s.Resolve(context.Background(), ChannelEmail, "invoice.paid")
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
}

func TestResolveNilRow(t *testing.T) {
	// 适配器返回 nil,nil：必须按不存在处理，不能解引用。
	s, err := NewTemplateService(&nilTemplateRepo{})
	if err != nil {
		t.Fatalf("构造失败：%v", err)
	}
	_, err = s.Resolve(context.Background(), ChannelEmail, "invoice.paid")
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
}

type nilTemplateRepo struct{}

func (n *nilTemplateRepo) GetByCode(context.Context, Channel, string) (*Template, error) {
	return nil, nil
}
func (n *nilTemplateRepo) ListEnabledForScene(context.Context, Audience, string, Channel) ([]*Template, error) {
	return nil, nil
}

func TestResolveInvalidRow(t *testing.T) {
	tpl := validTemplate()
	tpl.Name = "" // 脏行
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{
		"email/invoice.paid": tpl,
	}})
	_, err := s.Resolve(context.Background(), ChannelEmail, "invoice.paid")
	assertCode(t, err, errs.CodePLTValidationFailed)
}

func TestResolveRejections(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{byCode: map[string]*Template{}})
	if _, err := s.Resolve(context.Background(), Channel("mail"), "x"); err == nil {
		t.Error("非法渠道应被拒绝")
	}
	if _, err := s.Resolve(context.Background(), ChannelEmail, ""); err == nil {
		t.Error("空编码应被拒绝")
	}
	if _, err := s.Resolve(context.Background(), ChannelEmail, "bad code"); err == nil {
		t.Error("含空格的编码应被拒绝")
	}
	if _, err := (&TemplateService{}).Resolve(context.Background(), ChannelEmail, "x"); err == nil {
		t.Error("零值服务应被拒绝")
	}
}

func TestResolveRepositoryError(t *testing.T) {
	repo := &fakeTemplateRepo{codeErr: errors.New("db down")}
	s := newTemplateService(t, repo)
	if _, err := s.Resolve(context.Background(), ChannelEmail, "x"); err == nil {
		t.Fatal("仓储错误应上抛")
	}
}

// ── ResolveForScene ──

func TestResolveForSceneOrdersBySortOrder(t *testing.T) {
	first := smsTemplate()
	first.SortOrder = 2
	second := smsTemplate()
	second.Code = "verify.code.v2"
	second.SortOrder = 1
	// 适配器返回顺序与 sort_order 相反：服务层必须自己排序
	repo := &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {first, second},
	}}
	s := newTemplateService(t, repo)
	got, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if got.Code != second.Code {
		t.Errorf("应取 sort_order 最小的模板，实际 %q", got.Code)
	}
}

func TestResolveForSceneTieBreaksByCode(t *testing.T) {
	a := smsTemplate()
	a.Code = "b.code"
	b := smsTemplate()
	b.Code = "a.code"
	repo := &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {a, b},
	}}
	s := newTemplateService(t, repo)
	got, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	if err != nil {
		t.Fatal(err)
	}
	if got.Code != "a.code" {
		t.Errorf("同 sort_order 必须按 code 升序，实际 %q", got.Code)
	}
}

func TestResolveForSceneRejections(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{scene: map[string][]*Template{}})
	if _, err := s.ResolveForScene(context.Background(), AudienceUser, "verify", ChannelSMS); err == nil {
		t.Error("user 受众应被拒绝")
	}
	if _, err := s.ResolveForScene(context.Background(), AudienceCustomer, "", ChannelSMS); err == nil {
		t.Error("空场景应被拒绝")
	}
	if _, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", Channel("push")); err == nil {
		t.Error("非法渠道应被拒绝")
	}
	if _, err := (&TemplateService{}).ResolveForScene(context.Background(), AudienceCustomer, "x", ChannelSMS); err == nil {
		t.Error("零值服务应被拒绝")
	}
}

func TestResolveForSceneNoCandidates(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{scene: map[string][]*Template{}})
	_, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
}

func TestResolveForSceneFiltersDisabledAndMismatch(t *testing.T) {
	disabled := smsTemplate()
	disabled.Enabled = false
	otherChannel := smsTemplate()
	otherChannel.Channel = ChannelEmail
	s := newTemplateService(t, &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {disabled, otherChannel},
	}})
	_, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	assertCode(t, err, errs.CodeNTFTemplateNotFound)
}

func TestResolveForSceneSceneMismatch(t *testing.T) {
	// 关联表返回了标着另一个场景的行：这是 join 条件错误，必须暴露。
	wrong := smsTemplate()
	other := "other.scene"
	wrong.SceneCode = &other
	repo := &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {wrong},
	}}
	s := newTemplateService(t, repo)
	_, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	assertCode(t, err, errs.CodeNTFDeliveryFailed)
}

func TestResolveForSceneInvalidRow(t *testing.T) {
	bad := smsTemplate()
	bad.Name = ""
	repo := &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {bad},
	}}
	s := newTemplateService(t, repo)
	_, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	assertCode(t, err, errs.CodePLTValidationFailed)
}

func TestResolveForSceneRepositoryError(t *testing.T) {
	repo := &fakeTemplateRepo{sceneErr: errors.New("db down")}
	s := newTemplateService(t, repo)
	if _, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS); err == nil {
		t.Fatal("仓储错误应上抛")
	}
}

func TestResolveForSceneAcceptsNilAndSceneLessRows(t *testing.T) {
	// SceneCode 为 nil 的行允许通过（模板尚未绑定场景，靠关联表定位）。
	noScene := smsTemplate()
	repo := &fakeTemplateRepo{scene: map[string][]*Template{
		"customer/verify/sms": {nil, noScene},
	}}
	s := newTemplateService(t, repo)
	got, err := s.ResolveForScene(context.Background(), AudienceCustomer, "verify", ChannelSMS)
	if err != nil {
		t.Fatalf("应接受无场景字段的模板：%v", err)
	}
	if got.Code != noScene.Code {
		t.Errorf("模板 = %q，期望 %q", got.Code, noScene.Code)
	}
}

// ── Render ──

func TestRenderSuccess(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()
	out, err := s.Render(tpl, map[string]string{
		"order_no": "INV-2026-0001",
		"amount":   "199.00",
	})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if !strings.Contains(out.Content, "INV-2026-0001") || !strings.Contains(out.Content, "199.00") {
		t.Errorf("渲染结果缺少变量：%q", out.Content)
	}
	if out.Subject != "订单支付成功" {
		t.Errorf("主题 = %q", out.Subject)
	}
	if out.TemplateID != tpl.ID {
		t.Error("渲染结果应带模板 ID")
	}
}

func TestRenderAllowsWhitespaceInsidePlaceholder(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()
	tpl.Content = "编号 {{ order_no }}"
	tpl.Variables = []string{"order_no"}
	out, err := s.Render(tpl, map[string]string{"order_no": "X"})
	if err != nil {
		t.Fatalf("带空白的占位符应被接受：%v", err)
	}
	if out.Content != "编号 X" {
		t.Errorf("渲染结果 = %q", out.Content)
	}
}

func TestRenderSMSWithoutSubject(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	out, err := s.Render(smsTemplate(), map[string]string{
		"code":    "123456",
		"minutes": "5",
	})
	if err != nil {
		t.Fatalf("短信渲染失败：%v", err)
	}
	if out.Subject != "" {
		t.Error("短信不应产生主题")
	}
	if !strings.Contains(out.Content, "123456") {
		t.Error("验证码未渲染")
	}
}

func TestRenderRejections(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()

	cases := []struct {
		name string
		tpl  *Template
		vars map[string]string
	}{
		{"nil 模板", nil, nil},
		{"缺变量", tpl, map[string]string{"order_no": "X"}},
		{"空变量集合", tpl, map[string]string{}},
		{"未声明的占位符", func() *Template {
			t := validTemplate()
			t.Content = "编号 {{orderno}}" // 拼错
			t.Variables = []string{"order_no", "amount"}
			return t
		}(), map[string]string{"order_no": "A", "amount": "B"}},
		{"未闭合占位符", func() *Template {
			t := validTemplate()
			t.Content = "编号 {{order_no"
			t.Variables = []string{"order_no", "amount"}
			return t
		}(), map[string]string{"order_no": "A", "amount": "B"}},
		{"占位符名非法", func() *Template {
			t := validTemplate()
			t.Content = "编号 {{ order no }}"
			return t
		}(), map[string]string{"order_no": "A", "amount": "B"}},
		{"渲染正文超长", func() *Template {
			t := validTemplate()
			return t
		}(), map[string]string{"order_no": strings.Repeat("x", maxRenderedContent+1), "amount": "1"}},
		{"脏模板", func() *Template {
			t := validTemplate()
			t.Name = ""
			return t
		}(), map[string]string{"order_no": "A", "amount": "B"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.Render(tc.tpl, tc.vars); err == nil {
				t.Fatal("应拒绝渲染")
			}
		})
	}
}

func TestRenderSubjectPlaceholders(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()
	sub := "订单 {{order_no}} 支付成功"
	tpl.Subject = &sub
	tpl.Variables = []string{"order_no"}
	tpl.Content = "金额 {{order_no}}"
	out, err := s.Render(tpl, map[string]string{"order_no": "INV-1"})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if out.Subject != "订单 INV-1 支付成功" {
		t.Errorf("主题渲染错误：%q", out.Subject)
	}
}

func TestRenderSubjectRejectsUndeclared(t *testing.T) {
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()
	sub := "订单 {{ghost}}"
	tpl.Subject = &sub
	if _, err := s.Render(tpl, map[string]string{"order_no": "A", "amount": "B"}); err == nil {
		t.Fatal("主题里的未声明变量应被拒绝")
	}
}

func TestRenderNoRecursiveExpansion(t *testing.T) {
	// 变量值里含占位符时必须原样输出（防模板注入）。
	s := newTemplateService(t, &fakeTemplateRepo{})
	tpl := validTemplate()
	tpl.Content = "备注：{{order_no}}"
	tpl.Variables = []string{"order_no"}
	out, err := s.Render(tpl, map[string]string{"order_no": "{{amount}}"})
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if out.Content != "备注：{{amount}}" {
		t.Errorf("不得递归展开，实际 %q", out.Content)
	}
}
