package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memCallbacks 是 CallbackRepository 的内存实现。
//
// 刻意复刻真实实现必须满足的两条语义：
//   - 只有 Verified=true 且有流水号的行参与唯一性（失败凭证可重复落库）；
//   - 唯一键冲突返回包装了 ErrCallbackDuplicate 的错误，而不是静默成功。
type memCallbacks struct {
	rows    []*CallbackRecord
	inserts int
	// failNext 让下一次 Insert 返回存储故障，用于验证 fail-closed。
	failNext error
}

func (m *memCallbacks) Insert(_ context.Context, rec *CallbackRecord) (uint64, error) {
	if m.failNext != nil {
		err := m.failNext
		m.failNext = nil
		return 0, err
	}
	// 复制入参：服务层之后可能不再持有该对象，仓储必须自己保存一份。
	c := *rec
	c.RawBody = cloneBytes(rec.RawBody)
	if c.Verified && c.GatewayTradeNo != "" {
		for _, r := range m.rows {
			if r.Verified && r.Channel == c.Channel && r.GatewayTradeNo == c.GatewayTradeNo {
				return 0, fmt.Errorf("memCallbacks: 唯一键冲突: %w", ErrCallbackDuplicate)
			}
		}
	}
	m.rows = append(m.rows, &c)
	m.inserts++
	return uint64(len(m.rows)), nil
}

// stubVerifier 是 CallbackVerifier 的可编程实现。
type stubVerifier struct {
	err   error
	calls int
	// sawBody 记录最后一次验签收到的报文，用于断言服务把原始字节透传给验签器。
	sawBody []byte
	sawCh   PaymentChannel
}

func (v *stubVerifier) Verify(_ context.Context, channel PaymentChannel, _ http.Header, body []byte) error {
	v.calls++
	v.sawCh = channel
	v.sawBody = cloneBytes(body)
	return v.err
}

func newCallbackSvc(t *testing.T, repo CallbackRepository, verifier CallbackVerifier) *CallbackService {
	t.Helper()
	s, err := NewCallbackService(repo, verifier)
	if err != nil {
		t.Fatalf("NewCallbackService: %v", err)
	}
	// 固定时间，避免审计时间戳依赖真实时钟。
	s.now = func() time.Time { return time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC) }
	return s
}

func jsonCallback(tradeNo string) []byte {
	b, err := json.Marshal(map[string]any{
		"gateway_trade_no": tradeNo,
		"out_trade_no":     "PAY20261117001",
		"trade_status":     "TRADE_SUCCESS",
		"total_amount":     "99.00",
		"amount":           map[string]any{"total": 9900},
	})
	if err != nil {
		panic(err)
	}
	return b
}

// TestNewCallbackServiceRejectsNil 依赖缺失必须构造期失败（fail-closed）。
func TestNewCallbackServiceRejectsNil(t *testing.T) {
	if _, err := NewCallbackService(nil, &stubVerifier{}); err == nil {
		t.Fatal("nil 仓储应报错")
	}
	if _, err := NewCallbackService(&memCallbacks{}, nil); err == nil {
		t.Fatal("nil 验签器应报错（否则任意伪造回调都会被接受）")
	}
}

// TestHandleCallbackRejectsNonGatewayChannel C-BIL-013：非第三方网关编码直接拒绝，
// **不验签、不落审计**——这类请求在进入未认证处理链路前就该消失。
func TestHandleCallbackRejectsNonGatewayChannel(t *testing.T) {
	for _, ch := range []PaymentChannel{ChannelBalance, ChannelFree, ChannelManual, "ali_pay", ""} {
		repo := &memCallbacks{}
		ver := &stubVerifier{}
		s := newCallbackSvc(t, repo, ver)

		_, err := s.HandleCallback(context.Background(), ch, http.Header{}, jsonCallback("T1"))
		if err == nil {
			t.Fatalf("通道 %q 应被拒绝", ch)
		}
		if got := errs.As(err); got == nil || got.Code != errs.CodeBILPaymentGatewayDisabled {
			t.Fatalf("通道 %q 应返回 BIL_PAYMENT_GATEWAY_DISABLED，实际 %v", ch, err)
		}
		if ver.calls != 0 {
			t.Errorf("通道 %q 不得进入验签，实际调用 %d 次", ch, ver.calls)
		}
		if repo.inserts != 0 {
			t.Errorf("通道 %q 不得写审计，实际写 %d 行", ch, repo.inserts)
		}
	}
}

// TestHandleCallbackSignatureFailureRecordsOnlyAudit C-BIL-011 + C-BIL-014：
// 验签失败只写 verified=false 的凭证并返回 ErrCallbackUnauthorized，
// 不产生任何业务凭据（Outcome 必须为 nil）。
func TestHandleCallbackSignatureFailureRecordsOnlyAudit(t *testing.T) {
	repo := &memCallbacks{}
	ver := &stubVerifier{err: errors.New("sign mismatch")}
	s := newCallbackSvc(t, repo, ver)
	body := jsonCallback("T-SHOULD-NOT-BIND")

	out, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, body)
	if !errors.Is(err, ErrCallbackUnauthorized) {
		t.Fatalf("应为 ErrCallbackUnauthorized，实际 %v", err)
	}
	if out != nil {
		t.Fatalf("验签失败不得返回业务凭据，实际 %+v", out)
	}
	if ver.calls != 1 {
		t.Fatalf("验签应被调用 1 次，实际 %d", ver.calls)
	}
	if repo.inserts != 1 || len(repo.rows) != 1 {
		t.Fatalf("应恰好写 1 行审计，实际 inserts=%d rows=%d", repo.inserts, len(repo.rows))
	}
	rec := repo.rows[0]
	if rec.Verified {
		t.Error("审计的 verified 应为 false")
	}
	if !strings.Contains(rec.Reason, "sign mismatch") {
		t.Errorf("审计 reason 应记录验签失败原因，实际 %q", rec.Reason)
	}
	if rec.GatewayTradeNo != "" {
		t.Errorf("失败凭证不得写流水号（否则可被用来占位），实际 %q", rec.GatewayTradeNo)
	}
	if !bytes.Equal(rec.RawBody, body) {
		t.Error("审计必须保存收到的原始报文")
	}
	if !rec.ReceivedAt.Equal(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("审计时间应由服务端时钟决定，实际 %v", rec.ReceivedAt)
	}
}

// TestHandleCallbackFailureDoesNotOccupyTradeNo 失败凭证不参与幂等占位：
// 攻击者可以先发一条坏签名的回调抢占真实流水号，若失败凭证入去重账本，
// 真正的回调就会被当成重复而丢弃（无需密钥的拒付攻击）。
func TestHandleCallbackFailureDoesNotOccupyTradeNo(t *testing.T) {
	repo := &memCallbacks{}
	bad := &stubVerifier{err: errors.New("bad sign")}
	sBad := newCallbackSvc(t, repo, bad)

	body := jsonCallback("T-REAL-1")
	if _, err := sBad.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, body); !errors.Is(err, ErrCallbackUnauthorized) {
		t.Fatalf("坏签名应先失败，实际 %v", err)
	}

	// 真回调到达：验签通过且必须被视为首次处理，而不是重复。
	good := &stubVerifier{}
	sGood := newCallbackSvc(t, repo, good)
	out, err := sGood.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, body)
	if err != nil {
		t.Fatalf("真回调不应被拒，实际 %v", err)
	}
	if out == nil || out.Duplicate {
		t.Fatalf("真回调应为首次处理，实际 %+v", out)
	}
	if out.GatewayTradeNo != "T-REAL-1" || out.RecordID == 0 {
		t.Errorf("应返回流号与凭证 ID，实际 %+v", out)
	}
}

// TestHandleCallbackIdempotent 幂等：同一流水号重复到达只处理一次，
// 但重复必须是 nil error（网关需要 2xx 才会停止重试）。
func TestHandleCallbackIdempotent(t *testing.T) {
	repo := &memCallbacks{}
	ver := &stubVerifier{}
	s := newCallbackSvc(t, repo, ver)
	body := jsonCallback("T-DUP")

	first, err := s.HandleCallback(context.Background(), ChannelWechat, http.Header{}, body)
	if err != nil {
		t.Fatalf("首次回调: %v", err)
	}
	if first.Duplicate || first.RecordID == 0 {
		t.Fatalf("首次回调应被受理，实际 %+v", first)
	}

	second, err := s.HandleCallback(context.Background(), ChannelWechat, http.Header{}, body)
	if err != nil {
		t.Fatalf("重复回调必须返回 nil error（否则网关无限重试），实际 %v", err)
	}
	if second == nil || !second.Duplicate {
		t.Fatalf("重复回调应标记 Duplicate，实际 %+v", second)
	}
	if second.RecordID != 0 {
		t.Errorf("重复回调不得返回新凭证 ID，实际 %d", second.RecordID)
	}
	if repo.inserts != 1 {
		t.Errorf("同一流水号只应落 1 行审计，实际 %d", repo.inserts)
	}
}

// TestHandleCallbackIdempotentPerChannel 幂等键含通道维度：
// 不同网关的流水号空间独立，同号不构成重复。
func TestHandleCallbackIdempotentPerChannel(t *testing.T) {
	repo := &memCallbacks{}
	s := newCallbackSvc(t, repo, &stubVerifier{})

	if _, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, jsonCallback("T-SAME")); err != nil {
		t.Fatal(err)
	}
	out, err := s.HandleCallback(context.Background(), ChannelWechat, http.Header{}, jsonCallback("T-SAME"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Duplicate {
		t.Fatal("不同通道的同号流水号不应视为重复")
	}
}

// TestHandleCallbackMissingTradeNo 验签通过但缺流水号：必须拒绝（无法保证幂等），
// 且仍要留痕（C-BIL-014）。
func TestHandleCallbackMissingTradeNo(t *testing.T) {
	repo := &memCallbacks{}
	s := newCallbackSvc(t, repo, &stubVerifier{})

	_, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, []byte(`{"out_trade_no":"PAY1"}`))
	if err == nil {
		t.Fatal("缺流水号应拒绝")
	}
	if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应返回 PLT_VALIDATION_FAILED，实际 %v", err)
	}
	if repo.inserts != 1 {
		t.Fatalf("验签通过但拒绝处理的回调仍须审计，实际 %d 行", repo.inserts)
	}
	if !repo.rows[0].Verified {
		t.Error("该行 verified 应为 true（验签确实通过了），拒绝原因写在 reason")
	}
	if repo.rows[0].Reason == "" {
		t.Error("应在 reason 中说明拒绝原因")
	}
}

// TestHandleCallbackVerifierSawRawBody 验签器必须收到原始报文字节（验签依赖原文）。
func TestHandleCallbackVerifierSawRawBody(t *testing.T) {
	ver := &stubVerifier{}
	s := newCallbackSvc(t, &memCallbacks{}, ver)
	body := []byte(`{"gateway_trade_no":"T-RAW","out_trade_no":"PAY-RAW-1","total_amount":"99.00"}`)

	if _, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, body); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ver.sawBody, body) {
		t.Errorf("验签器收到的报文不符：%q", ver.sawBody)
	}
	if ver.sawCh != ChannelAlipay {
		t.Errorf("验签器收到的通道 = %q", ver.sawCh)
	}
}

// TestHandleCallbackVerifierFailureStillUsesServerClock 审计时间不能取自报文。
func TestHandleCallbackVerifierFailureStillUsesServerClock(t *testing.T) {
	repo := &memCallbacks{}
	s := newCallbackSvc(t, repo, &stubVerifier{err: errors.New("expired")})

	payload := []byte(`{"gateway_trade_no":"T1","timestamp":"1999-01-01T00:00:00Z"}`)
	if _, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, payload); err == nil {
		t.Fatal("应验签失败")
	}
	if got := repo.rows[0].ReceivedAt.Year(); got != 2026 {
		t.Errorf("审计时间应取服务端时钟，实际 %d 年", got)
	}
}

// TestHandleCallbackFailsClosedOnAuditError 验签通过但审计/占位写失败：
// 必须返回错误（fail-closed），否则会出现「无痕且无幂等」的业务授权。
func TestHandleCallbackFailsClosedOnAuditError(t *testing.T) {
	repo := &memCallbacks{failNext: errors.New("db down")}
	s := newCallbackSvc(t, repo, &stubVerifier{})

	out, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, jsonCallback("T-FAIL"))
	if err == nil {
		t.Fatal("审计写入失败必须拒绝，否则幂等与审计都失效")
	}
	if out != nil {
		t.Fatalf("不得返回业务凭据，实际 %+v", out)
	}
}

// TestHandleCallbackSignatureFailureAuditErrorStillUnauthorized 验签失败且审计失败时，
// 主错误仍是 ErrCallbackUnauthorized（handler 应回 401，而不是把存储故障暴露成 500）。
func TestHandleCallbackSignatureFailureAuditErrorStillUnauthorized(t *testing.T) {
	repo := &memCallbacks{failNext: errors.New("db down")}
	s := newCallbackSvc(t, repo, &stubVerifier{err: errors.New("bad sign")})

	_, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, jsonCallback("T1"))
	if !errors.Is(err, ErrCallbackUnauthorized) {
		t.Fatalf("主错误应为 ErrCallbackUnauthorized，实际 %v", err)
	}
	if !strings.Contains(err.Error(), "db down") {
		t.Errorf("审计失败原因应保留在错误链里供人工补记，实际 %v", err)
	}
}

// TestExtractGatewayTradeNo 报文解析：JSON / form，以及不应被误取的形态。
func TestExtractGatewayTradeNo(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"JSON 统一字段", `{"gateway_trade_no":"G1","trade_no":"T1"}`, "G1"},
		{"JSON trade_no", `{"trade_no":"T1"}`, "T1"},
		{"JSON 微信 transaction_id", `{"transaction_id":"WX1"}`, "WX1"},
		{"JSON resource 平铺", `{"resource":{"transaction_id":"WX2"}}`, "WX2"},
		{"form 编码", `trade_no=ALI1&trade_status=TRADE_SUCCESS`, "ALI1"},
		{"前后空白", `  {"trade_no":"  T2  "}  `, "T2"},
		// 数字型流水号在 JSON 中会丢前导零，等值比较不可靠 → 必须不取。
		{"数字流水号不取", `{"trade_no":123456}`, ""},
		{"缺字段", `{"out_trade_no":"PAY1"}`, ""},
		{"坏 JSON", `{"trade_no":`, ""},
		{"空报文", ``, ""},
		{"纯空白", "  \n\t ", ""},
	}
	for _, c := range cases {
		if got := extractGatewayTradeNo([]byte(c.body)); got != c.want {
			t.Errorf("%s: 提取到 %q，期望 %q", c.name, got, c.want)
		}
	}
}

// TestExtractGatewayTradeNoDoesNotGuess 报文里只有商户订单号时不得猜成网关流水号。
func TestExtractGatewayTradeNoDoesNotGuess(t *testing.T) {
	if got := extractGatewayTradeNo([]byte(`{"out_trade_no":"PAY2026"}`)); got != "" {
		t.Fatalf("不得用商户订单号充当网关流水号，实际 %q", got)
	}
}

// TestExtractGatewayTradeNoIgnoresBlank 空串字段不得让后续候选字段被跳过。
func TestExtractGatewayTradeNoIgnoresBlank(t *testing.T) {
	body := []byte(`{"gateway_trade_no":"   ","trade_no":"T-FALLBACK"}`)
	if got := extractGatewayTradeNo(body); got != "T-FALLBACK" {
		t.Fatalf("应回退到 trade_no，实际 %q", got)
	}
	form := []byte(`gateway_trade_no=&trade_no=T2`)
	if got := extractGatewayTradeNo(form); got != "T2" {
		t.Fatalf("表单空值应回退，实际 %q", got)
	}
}

// TestHandleCallbackClonesBody 审计凭证与调用方不得共享底层数组。
func TestHandleCallbackClonesBody(t *testing.T) {
	repo := &memCallbacks{}
	s := newCallbackSvc(t, repo, &stubVerifier{})

	body := jsonCallback("T-CLONE")
	if _, err := s.HandleCallback(context.Background(), ChannelAlipay, http.Header{}, body); err != nil {
		t.Fatal(err)
	}
	// 调用方复用缓冲区（HTTP 框架常见的 buffer pooling）。
	for i := range body {
		body[i] = 'x'
	}
	if !strings.Contains(string(repo.rows[0].RawBody), "T-CLONE") {
		t.Fatal("审计凭证的报文被调用方改写污染了")
	}
}

// TestExtractAmountCentsYipay 易支付回调的金额字段是 `money`（元）。
//
// 修复前 extractAmountCents 只认 alipay/wechat，yipay 落到 default 分支
// 返回「不支持的支付通道」——整条易支付回调链路在解析金额处就断了，
// 表现为「验签通过但 422」，而钱已经在网关。
func TestExtractAmountCentsYipay(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int64
	}{
		{"表单 money", "money=99.00&out_trade_no=PY-1&trade_status=TRADE_SUCCESS", 9900},
		{"表单 整数元", "money=100&out_trade_no=PY-1", 10000},
		{"表单 一分", "money=0.01&out_trade_no=PY-1", 1},
		{"JSON money", `{"money":"12.34","out_trade_no":"PY-1"}`, 1234},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := extractAmountCents(ChannelYipay, []byte(c.body))
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if got != c.want {
				t.Fatalf("金额 = %d，期望 %d", got, c.want)
			}
		})
	}

	// 缺字段必须拒绝（不能默认 0 入账）。
	if _, err := extractAmountCents(ChannelYipay, []byte("out_trade_no=PY-1")); err == nil {
		t.Fatal("缺 money 必须拒绝")
	}
}
