package identity

// admin_ops_test.go —— 管理端服务列表与实名审核的传输层断言。
//
// 只测 HTTP 层的行为：路由存在、鉴权缺失、参数白名单、脱敏字段形状、
// 以及「审核是状态机（只有 pending 可操作）」在 handler 链路上确实生效。
// 状态机的完整边集由 levels_test.go 覆盖，这里不重复。
//
// 响应 DTO 直接解码成 handler 的 admin*DTO 类型：字段改名会立刻让用例失败，
// 这正是「契约形状」要被钉住的地方。

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 管理端：会员服务列表 ────────────────────────────────────────────────

// TestAdminListUserServices 服务列表按会员 ID 透传分页与状态过滤。
func TestAdminListUserServices(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	exp := nowTime()
	f.services.rows = []UserServiceSummary{{
		ID: 9001, ProductID: 300, Name: "香港 CN2", Domain: "hk.example.com",
		BillingCycle: "monthly", AmountCents: 5990, Status: "active",
		ExpiresAt: &exp, AutoRenew: true, CreatedAt: &exp,
	}}
	f.services.total = 1

	w := f.do(t, http.MethodGet,
		"/admin/identity/users/508/services?page=2&page_size=10&status=active", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.services.user != 508 {
		t.Fatalf("会员 ID 未透传：%d", f.services.user)
	}
	if f.services.got.Status != "active" || f.services.got.Limit != 10 || f.services.got.Offset != 10 {
		t.Fatalf("查询条件错误：%+v", f.services.got)
	}
	var page struct {
		Data []adminUserServiceDTO `json:"data"`
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	decodeBody(t, w, &page)
	if len(page.Data) != 1 || page.Data[0].ID != "9001" || page.Data[0].AmountCents != 5990 {
		t.Fatalf("服务行映射错误：%+v", page.Data)
	}
	if page.Meta.Total != 1 {
		t.Fatalf("总数错误：%d", page.Meta.Total)
	}
}

// TestAdminListUserServicesUnknownUser 不存在的会员是 404，而不是空列表。
func TestAdminListUserServicesUnknownUser(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users/777/services", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d", w.Code)
	}
}

// TestAdminListUserServicesBadStatus 非白名单状态是 422（不得静默不过滤）。
func TestAdminListUserServicesBadStatus(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/users/508/services?status=bogus", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
}

// ── 管理端：实名审核 ────────────────────────────────────────────────────

// TestAdminListVerifications 实名列表映射 status 白名单与脱敏字段。
func TestAdminListVerifications(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	verified := nowTime()
	f.verifDir.rows = []VerificationSummary{{
		UserID: 601, DisplayName: "老王", RealName: "王某某",
		PhoneMasked: ptr("138****5678"), VerificationStatus: VerificationVerified,
		VerifiedAt: &verified, CreatedAt: verified,
	}}
	f.verifDir.total = 1

	w := f.do(t, http.MethodGet, "/admin/identity/verifications?status=approved", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.verifDir.got.Status == nil || *f.verifDir.got.Status != VerificationVerified {
		t.Fatalf("status 过滤未翻译为 verified：%+v", f.verifDir.got)
	}
	var page struct {
		Data []adminVerificationDTO `json:"data"`
	}
	decodeBody(t, w, &page)
	if len(page.Data) != 1 {
		t.Fatalf("应有 1 行，得到 %d", len(page.Data))
	}
	row := page.Data[0]
	if row.ID != "601" || row.VerificationStatus != "approved" || row.RealName != "王某某" {
		t.Fatalf("实名行映射错误：%+v", row)
	}
	if row.IDCardMasked != nil {
		t.Fatalf("证件号必须恒为 null（密文不可回显），得到 %v", *row.IDCardMasked)
	}
}

// TestAdminListVerificationsBadStatus 未知状态是 422。
func TestAdminListVerificationsBadStatus(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()

	w := f.do(t, http.MethodGet, "/admin/identity/verifications?status=done", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d", w.Code)
	}
}

// TestAdminApproveVerification 只有 pending 能通过；重复审核是 422。
func TestAdminApproveVerification(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.users.users[508].VerificationStatus = VerificationPending

	w := f.do(t, http.MethodPost, "/admin/identity/verifications/508/approve", `{"message":"材料齐全"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.users.users[508].VerificationStatus != VerificationVerified {
		t.Fatalf("状态未推进：%d", f.users.users[508].VerificationStatus)
	}
	if f.users.users[508].VerificationMessage != "材料齐全" {
		t.Fatalf("审核说明未写入：%q", f.users.users[508].VerificationMessage)
	}

	// 已认证是终态：再次审核必须被状态机拒绝（CAS 以当前状态为条件）。
	w = f.do(t, http.MethodPost, "/admin/identity/verifications/508/approve", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("重复审核期望 422，得到 %d", w.Code)
	}
}

// TestAdminApproveVerificationEmptyBodyUsesDefault 空请求体落默认说明。
func TestAdminApproveVerificationEmptyBodyUsesDefault(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.users.users[508].VerificationStatus = VerificationPending

	w := f.do(t, http.MethodPost, "/admin/identity/verifications/508/approve", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.users.users[508].VerificationMessage != defaultApproveMessage {
		t.Fatalf("应落默认说明，得到 %q", f.users.users[508].VerificationMessage)
	}
}

// TestAdminApproveVerificationRejectsNonPending 非 pending 不得通过。
func TestAdminApproveVerificationRejectsNonPending(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	// 默认 fixture 的用户是 verified 状态，直接审核必须被拒。
	w := f.do(t, http.MethodPost, "/admin/identity/verifications/508/approve", "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非 pending 期望 422，得到 %d", w.Code)
	}
}

// TestAdminRejectVerificationRequiresReason 驳回必须给原因。
func TestAdminRejectVerificationRequiresReason(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.users.users[508].VerificationStatus = VerificationPending

	w := f.do(t, http.MethodPost, "/admin/identity/verifications/508/reject", `{}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空原因期望 422，得到 %d", w.Code)
	}
	if code := problemCode(t, w); code != errs.CodePLTValidationFailed {
		t.Fatalf("期望 PLT_VALIDATION_FAILED，得到 %s", code)
	}
	// 状态不得被改动。
	if f.users.users[508].VerificationStatus != VerificationPending {
		t.Fatal("驳回失败不得改变状态")
	}

	w = f.do(t, http.MethodPost, "/admin/identity/verifications/508/reject", `{"message":"证件模糊"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("期望 204，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	u := f.users.users[508]
	if u.VerificationStatus != VerificationFailed || u.VerificationMessage != "证件模糊" {
		t.Fatalf("驳回未落库：status=%d msg=%q", u.VerificationStatus, u.VerificationMessage)
	}
}

// TestAdminRejectReasonTooLong 说明超 255 字符是 422。
func TestAdminRejectReasonTooLong(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.users.users[508].VerificationStatus = VerificationPending

	body := `{"message":"` + strings.Repeat("字", maxRejectReasonRunes+1) + `"}`
	w := f.do(t, http.MethodPost, "/admin/identity/verifications/508/reject", body)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长原因期望 422，得到 %d", w.Code)
	}
}

// TestAdminVerificationLabelMapping 审核枚举与会员视图枚举互不相同。
func TestAdminVerificationLabelMapping(t *testing.T) {
	cases := map[VerificationStatus]string{
		VerificationNone:     labelNone,
		VerificationPending:  "pending",
		VerificationVerified: "approved",
		VerificationFailed:   "rejected",
	}
	for in, want := range cases {
		if got := adminVerificationLabel(in); got != want {
			t.Fatalf("%d → %q，期望 %q", in, got, want)
		}
	}
}

// TestAdminGetUserDetailFields 详情接口必须带出运营字段（admin_note / 推广大使）。
//
// 这两列不在 User 的 25 列契约里，由 AdminUserDetailReader 单独读取；
// 断言它们真的落到响应上，而不是「接口存在但字段恒为 null」。
func TestAdminGetUserDetailFields(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	note := "已电话核实"
	amb := uint64(77)
	f.userDetail.detail = &AdminUserDetail{AdminNote: &note, PromotionAmbassadorID: &amb}

	w := f.do(t, http.MethodGet, "/admin/identity/users/508", "")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	var body map[string]any
	decodeBody(t, w, &body)
	if body["admin_note"] != "已电话核实" {
		t.Fatalf("admin_note 未带出：%v", body["admin_note"])
	}
	if body["promotion_ambassador_id"] != "77" {
		t.Fatalf("promotion_ambassador_id 未带出：%v", body["promotion_ambassador_id"])
	}
	// 证件号仍然绝不出现（无论是否实名）。
	if _, ok := body["id_card_encrypted"]; ok {
		t.Fatal("详情绝不能含证件号密文")
	}
}

// TestAdminGetUserDetailReadError 补充字段读失败不得返回半份详情。
func TestAdminGetUserDetailReadError(t *testing.T) {
	f := newHTTPFixture(t, "###00000000000000000000000000000000")
	f.asAdmin()
	f.userDetail.err = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/identity/users/508", "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
}
