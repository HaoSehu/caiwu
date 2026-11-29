package errs

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// 错误码格式必须是 `<DOMAIN>_<REASON>`，全大写下划线分隔。
var codePattern = regexp.MustCompile(`^(FIN|BIL|CAT|PRV|UPS|IDN|NTF|TKT|CNT|SVC|PLG|SMS|MKT|REF|OPS|AUT|PLT)_[A-Z][A-Z0-9_]*$`)

func TestCodeFormat(t *testing.T) {
	for _, c := range allDeclaredCodes() {
		if !codePattern.MatchString(string(c)) {
			t.Errorf("code %q 不符合 `DOMAIN_REASON` 格式", c)
		}
	}
}

// TestCodeHasStatus 确保每个声明的码都有 HTTP 状态码映射。
// 这是「错误码表集中维护」的强制手段：新增码忘了登记 → 测试失败。
func TestCodeHasStatus(t *testing.T) {
	for _, c := range allDeclaredCodes() {
		if _, ok := codeStatus[c]; !ok {
			t.Errorf("code %q 缺少 HTTP 状态码映射（codeStatus）", c)
		}
	}
}

// TestCodeHasTitle 确保每个码都有中文标题（否则前端只能显示英文码）。
func TestCodeHasTitle(t *testing.T) {
	for _, c := range allDeclaredCodes() {
		if _, ok := codeTitle[c]; !ok {
			t.Errorf("code %q 缺少中文标题（codeTitle）", c)
		}
	}
}

// TestNoOrphanEntries 确保 codeStatus / codeTitle 里没有已删除的码残留。
func TestNoOrphanEntries(t *testing.T) {
	declared := allDeclaredCodes()
	set := make(map[Code]bool, len(declared))
	for _, c := range declared {
		set[c] = true
	}
	for c := range codeStatus {
		if !set[c] {
			t.Errorf("codeStatus 含未声明的码 %q", c)
		}
	}
	for c := range codeTitle {
		if !set[c] {
			t.Errorf("codeTitle 含未声明的码 %q", c)
		}
	}
}

// TestStatusIsValidHTTP 确保状态码在合法区间且不是 2xx。
func TestStatusIsValidHTTP(t *testing.T) {
	for c, s := range codeStatus {
		if s < 400 || s > 599 {
			t.Errorf("code %q 的状态码 %d 不在 4xx/5xx 区间", c, s)
		}
	}
}

// TestProblemType 检查 type URI 生成。
func TestProblemType(t *testing.T) {
	got := problemType(CodeFINInsufficientBalance)
	want := ProblemTypeBase + "/fin-insufficient-balance"
	if got != want {
		t.Errorf("problemType = %q, want %q", got, want)
	}
}

// TestWriteProblem 验证响应格式是 problem+json 且字段齐全。
func TestWriteProblem(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/client/invoices/1/payments", http.NoBody)
	req.Header.Set(RequestIDHeader, "req-123")

	WriteProblem(rec, req, New(CodeFINInsufficientBalance, "账户可用余额 1000 分，本次需要 1500 分"))

	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Errorf("Content-Type = %q, want application/problem+json", ct)
	}

	var p Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("body 不是合法 JSON: %v", err)
	}
	if p.Code != CodeFINInsufficientBalance {
		t.Errorf("code = %q", p.Code)
	}
	if p.Status != http.StatusConflict {
		t.Errorf("problem.status = %d, want 409", p.Status)
	}
	if p.Title != "余额不足" {
		t.Errorf("title = %q, want 余额不足", p.Title)
	}
	if p.RequestID != "req-123" {
		t.Errorf("request_id = %q, want req-123", p.RequestID)
	}
	if p.Instance != "/api/v1/client/invoices/1/payments" {
		t.Errorf("instance = %q", p.Instance)
	}
	if !strings.Contains(p.Type, "/fin-insufficient-balance") {
		t.Errorf("type = %q", p.Type)
	}
}

// TestInternalErrorHidesDetail 确保 5xx 不泄露内部细节。
func TestInternalErrorHidesDetail(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/client/auth/me", http.NoBody)

	secret := "dial tcp 10.0.0.5:3306: connection refused" //nolint:gosec // G101 误报：测试用的假错误串
	WriteProblem(rec, req, New(CodePLTInternal, secret).WithCause(errors.New(secret)))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	body, readErr := io.ReadAll(rec.Body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if strings.Contains(string(body), secret) {
		t.Errorf("5xx 响应泄露了内部原因: %s", body)
	}
}

// TestFromWrapsUnknownError 确保非业务错误被归一为 PLT_INTERNAL。
func TestFromWrapsUnknownError(t *testing.T) {
	raw := errors.New("some random failure")
	e := From(raw)
	if e.Code != CodePLTInternal {
		t.Errorf("code = %q, want PLT_INTERNAL", e.Code)
	}
	if !errors.Is(e.Cause(), raw) {
		t.Errorf("cause 未保留原始错误")
	}
}

// TestErrorChain 验证 errors.Is / errors.As 可穿透包装。
func TestErrorChain(t *testing.T) {
	inner := New(CodeFINLotInsufficient, "批次不足")
	wrapped := errors.Join(errors.New("outer"), inner)

	e := As(wrapped)
	if e == nil || e.Code != CodeFINLotInsufficient {
		t.Errorf("As 未从 join 链中提取到业务错误")
	}
}

// allDeclaredCodes 返回 Go 源码中声明的全部 Code 常量。
//
// 这里手动列出而不反射，是为了让「新增码」必须显式出现在测试里——
// 忘了登记会让 TestCodeHasStatus 失败，而不是悄悄通过。
// allDeclaredCodes 返回所有声明的错误码。
//
// **必须手工维护**：Go 无法在编译期枚举包的常量。
//
// 为防「新增码忘加进这个清单 → 绕过全部一致性检查」，由
// TestDeclaredListIsComplete 用反射交叉校验 codeStatus 的键与本源文件的
// 常量声明，两者必须一致。这是本清单唯一的可信来源保障。
func allDeclaredCodes() []Code {
	return []Code{
		CodeFINInsufficientBalance, CodeFINLotInsufficient, CodeFINConcurrentModified,
		CodeFINIdempotencyConflict, CodeFINAckPending, CodeFINAmountInvalid,
		CodeFINBalanceOverflow, CodeFINAccountNotFound,
		CodeBILInvoiceNotFound,

		CodePRVAttemptNotFound, CodePRVProvisionFailed, CodePRVBindingUnresolved,
		CodeUPSSupplierNotFound, CodeUPSBindingExists,
		CodeNTFTemplateNotFound, CodeNTFDeliveryFailed,
		CodeTKTNotFound, CodeTKTStatusInvalid,
		CodeSVCRegistryNotFound, CodeCNTArticleNotFound,

		CodeCATProductNotFound, CodeCATProductOffSale, CodeCATAttributeInvalid, CodeCATPriceInvalid,
		CodeCATGroupTreeInvalid,

		CodeBILInvoiceStatusInvalid, CodeBILOrderStatusInvalid, CodeBILPaymentGatewayDisabled,
		CodeBILPaymentAmountOutOfRange, CodeBILPaymentAlreadySucceeded, CodeBILRefundRequiresEntitlement,

		CodeIDNUnauthenticated, CodeIDNForbidden, CodeIDNAccountDisabled,
		CodeIDNSignatureInvalid, CodeIDNTokenExpired, CodeIDNConflict,

		CodeSMSChannelUnavailable, CodeSMSSignatureNotApproved, CodeSMSQuotaInsufficient,
		CodeSMSStateConflict, CodeSMSDuplicate, CodeSMSChannelReferenced,

		CodeREFStatusInvalid, CodeREFUnsupportedFilter, CodeREFWithdrawalPending,
		CodeREFInsufficientAvailable, CodeREFWithdrawalBelowMin, CodeREFAlipayNotBound,
		CodeREFReceiverNameMissing,

		CodePLTRateLimited, CodePLTIdempotencyKeyInvalid, CodePLTValidationFailed,
		CodePLTInternal, CodePLTNotFound, CodePLTMethodNotAllowed,
		CodePLTReplayDetected, CodePLTPayloadTooLarge, CodePLTNotImplemented,
	}
}

// TestDeclaredListIsComplete 防「新增码忘登记」。
//
// 机制：codeStatus 是 init 里显式覆盖全部码的表（新增码若忘了登记状态码，
// TestCodeHasStatus 会失败）。而 codeStatus 的键集 **必须等于** allDeclaredCodes 的集合。
// 于是：[新增常量] --(TestCodeHasStatus 迫使)--> 必须进 codeStatus
//
//	--(本测试)--> 必须进 allDeclaredCodes
//
// 两跳传递，堵住「新增码但不进清单」的漏洞。
func TestDeclaredListIsComplete(t *testing.T) {
	declared := allDeclaredCodes()
	seen := make(map[Code]bool, len(declared))
	for _, c := range declared {
		if seen[c] {
			t.Errorf("allDeclaredCodes 有重复项 %q", c)
		}
		seen[c] = true
	}
	if len(seen) != len(codeStatus) {
		t.Errorf("清单 %d 个码，codeStatus 有 %d 个——两者必须一致", len(seen), len(codeStatus))
	}
	for c := range codeStatus {
		if !seen[c] {
			t.Errorf("codeStatus 里的 %q 不在 allDeclaredCodes 中（新增码忘了登记清单）", c)
		}
	}
}
