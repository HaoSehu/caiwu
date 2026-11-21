package sms

// 第四批（租户签名 / 模板 CRUD 7 条端点）的**守卫**测试。
//
// # 本文件为什么只测守卫
//
// 7 条端点的「happy path + 状态机」在 `write_test.go` 已覆盖（那批把 CRUD
// 骨架一起交付了）。本批新增的是两条会让那套骨架跑出安全问题的规则：
//
//  1. **模板的 signature_id 必须属于同一租户**（或平台预留）。
//     漏了 = A 租户能绑 B 的签名发信。
//  2. **删除签名前必须确认没有被模板引用**。
//     漏了 = 模板指向不存在的签名，发送时才失败。
//
// 因此本文件的用例全部围绕这两条，外加「守卫未装配必须 500 而不是放行」。
//
// # 四类覆盖（任务要求）
//
//	成功     TestCreateTemplateWithOwnSignature / TestDeleteSignatureWithoutRefs
//	401      TestClientWriteGuardsRequireIdentity
//	403      TestClientWriteGuardsRejectWrongTokenType
//	404 同形 TestClientWriteGuardsCrossTenantIs422（模板）/
//	         TestDeleteSignatureCrossTenant404（删除）
//	500      TestClientWriteGuardsMissingFails500 /
//	         TestClientWriteGuardsRepositoryFailureIs500
//
// # 为什么模板的越权是 422 而不是 404
//
// 契约 `clientCreateSmsTemplate` / `clientUpdateSmsTemplate` **只声明**
// 201/200 + 422（create 另有 429），没有 404。而越权的体现在 `signature_id`
// 这个**请求字段**上，不是被寻址的资源——被寻址的模板/RUL 归属已由
// `GetOwnedTemplateForWrite` 收敛成 404。字段级问题的正确形状是 422 +
// `errors[].field = "signature_id"`。
//
// 两种情形（签名不存在 / 属于他人）**返回完全相同的 422 体**：否则就等于
// 提供签名 ID 的存在性预言机。

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 守卫替身
// ─────────────────────────────────────────────────────────────

// memClientWriteGuards 是 ClientWriteGuards 的内存替身。
//
// 直接读写 fixture 的 `sigs` / `tpls`：守卫与被守卫的数据必须是**同一份**，
// 否则「种子了一条签名 → 守卫却说没有」这类假失败会掩盖真实缺陷。
type memClientWriteGuards struct {
	sigs *memSignatureWriteRepo
	tpls *memTemplateWriteRepo
	// bindable 是额外的「可绑定签名」夹具（不落进 sigs.rows）。
	//
	// 为什么需要它：既有用例里有「遍历 sigs.rows 断言每条签名」的写法
	// （TestCreateSignatureSuccess），而既有模板用例都写 signature_id=9001。
	// 把 9001 塞进 sigs.rows 会让那些遍历型断言假失败；放进这里则只有
	// 守卫看得到它。
	bindable map[uint64]*SignatureBindRecord
	// err 若非 nil，所有方法都返回它（模拟仓储故障）。
	err error
	// gotBindUserID / gotBindSignatureID 记录最近一次绑定校验的参数（断言用）。
	gotBindUserID      uint64
	gotBindSignatureID uint64
	gotCountSignature  uint64
}

func (m *memClientWriteGuards) GetBindableSignature(
	_ context.Context, userID, signatureID uint64,
) (*SignatureBindRecord, error) {
	if m.err != nil {
		return nil, m.err
	}
	m.gotBindUserID, m.gotBindSignatureID = userID, signatureID
	if rec, ok := m.bindable[signatureID]; ok {
		cp := *rec
		return &cp, nil
	}
	row, ok := m.sigs.rows[signatureID]
	if !ok {
		return nil, ErrSignatureBindNotFound
	}
	platform := row.IsPlatform && row.UserID == 0
	owned := !row.IsPlatform && row.UserID == userID
	if !platform && !owned {
		// 属于他人：与「不存在」返回同一个错误（不提供存在性预言机）。
		return nil, ErrSignatureBindNotFound
	}
	return &SignatureBindRecord{
		ID: row.ID, UserID: row.UserID, IsPlatform: row.IsPlatform, Status: row.Status,
	}, nil
}

func (m *memClientWriteGuards) CountTemplatesBySignature(
	_ context.Context, signatureID uint64,
) (int64, error) {
	if m.err != nil {
		return 0, m.err
	}
	m.gotCountSignature = signatureID
	var n int64
	for _, tpl := range m.tpls.rows {
		if tpl.SignatureID != nil && *tpl.SignatureID == signatureID {
			n++
		}
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────
// 成功路径
// ─────────────────────────────────────────────────────────────

// TestCreateTemplateWithOwnSignature 绑定自己的签名 → 201。
func TestCreateTemplateWithOwnSignature(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "验证码", "content": "验证码 {code}", "signature_id": "9001",
		"category": "verification",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("绑定自有签名应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.guards.gotBindSignatureID != 9001 || f.guards.gotBindUserID != 508 {
		t.Fatalf("守卫应以 (user=508, signature=9001) 调用，实际 (%d, %d)",
			f.guards.gotBindUserID, f.guards.gotBindSignatureID)
	}
}

// TestCreateTemplateWithPlatformSignature 绑定平台预留签名（user_id=0）→ 201。
//
// 表注释写明平台签名「全租户可选用」；拒绝绑定等于这条能力无法使用。
func TestCreateTemplateWithPlatformSignature(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.rows[9100] = &SignatureWriteRecord{
		ID: 9100, UserID: 0, IsPlatform: true, Name: "平台签名",
		NormalizedName: "平台签名", Status: SignatureApproved,
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "通知", "content": "您好 {name}", "signature_id": "9100",
		"category": "notification",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("绑定平台签名应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestCreateTemplateWithPendingSignature pending / rejected 允许绑定。
//
// 模板与签名一起提审；要求绑定时已 approved 会形成死锁。
func TestCreateTemplateWithPendingSignature(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.rows[9101] = &SignatureWriteRecord{
		ID: 9101, UserID: 508, Name: "审核中", NormalizedName: "审核中",
		Status: SignaturePending,
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "通知", "content": "您好", "signature_id": "9101",
		"category": "notification",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("绑定审核中的签名应 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestUpdateTemplateRebindsOwnSignature 改模板时改绑自己的另一个签名 → 200。
func TestUpdateTemplateRebindsOwnSignature(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(600, 508, templateStatusDraft)
	f.sigs.rows[9002] = &SignatureWriteRecord{
		ID: 9002, UserID: 508, Name: "第二个", NormalizedName: "第二个",
		Status: SignatureApproved,
	}
	rec := doJSON(t, f.router(t), http.MethodPatch, "/client/sms/templates/600", map[string]any{
		"name": "改绑", "content": "新内容", "signature_id": "9002",
		"category": "notification",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("改绑自有签名应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.guards.gotBindSignatureID != 9002 {
		t.Fatalf("守卫应校验新签名 9002，实际 %d", f.guards.gotBindSignatureID)
	}
}

// TestDeleteSignatureWithoutRefs 无模板引用 → 204，且真的删掉。
func TestDeleteSignatureWithoutRefs(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(20, 508, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/20", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("无引用应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.sigs.rows[20]; ok {
		t.Fatal("删除后签名行应消失")
	}
	if f.guards.gotCountSignature != 20 {
		t.Fatalf("引用计数应对签名 20 执行，实际 %d", f.guards.gotCountSignature)
	}
}

// ─────────────────────────────────────────────────────────────
// 422 / 409：守卫拒绝
// ─────────────────────────────────────────────────────────────

// TestCreateTemplateCrossTenantSignatureIs422 绑定他人签名 → 422 且指名字段。
//
// 本批最重要的一条：漏了它就能用别人的企业签名发信。
func TestCreateTemplateCrossTenantSignatureIs422(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.rows[9200] = &SignatureWriteRecord{
		ID: 9200, UserID: 999, Name: "别人的签名", NormalizedName: "别人的签名",
		Status: SignatureApproved,
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "越权", "content": "内容", "signature_id": "9200",
		"category": "notification",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("绑定他人签名应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "signature_id") {
		t.Fatalf("422 应指名字段 signature_id，实际：%s", rec.Body.String())
	}
}

// TestCreateTemplateMissingSignatureIs422 不存在的签名 → 422。
//
// 与「他人签名」**同形**：两者都不含任何能区分它们的文本。
func TestCreateTemplateMissingSignatureIs422(t *testing.T) {
	f := newWriteFixture(t)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "不存在", "content": "内容", "signature_id": "888888",
		"category": "notification",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("不存在的签名应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestTemplateCrossTenantAndMissingShareResponse 两种情形响应体同形。
//
// 若不同形，攻击者可以逐个 ID 探测「这个签名属于谁 / 是否存在」。
func TestTemplateCrossTenantAndMissingShareResponse(t *testing.T) {
	body := func(f *writeFixture, sigID string) string {
		rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
			"name": "探测", "content": "内容", "signature_id": sigID,
			"category": "notification",
		})
		// 去掉 instance / request_id 等每次都不同的字段：只比较稳定部分。
		raw := rec.Body.String()
		for _, key := range []string{`"instance":"`, `"request_id":"`} {
			for {
				start := strings.Index(raw, key)
				if start < 0 {
					break
				}
				end := strings.Index(raw[start+len(key):], `"`)
				if end < 0 {
					break
				}
				raw = raw[:start] + raw[start+len(key)+end+1:]
			}
		}
		return raw
	}

	f1 := newWriteFixture(t)
	f1.sigs.rows[9300] = &SignatureWriteRecord{
		ID: 9300, UserID: 999, Name: "他人", NormalizedName: "他人", Status: SignatureApproved,
	}
	crossTenant := body(f1, "9300")

	f2 := newWriteFixture(t)
	missing := body(f2, "9301")

	if crossTenant != missing {
		t.Fatalf("越权与不存在必须同形：\n他人=%s\n不存在=%s", crossTenant, missing)
	}
}

// TestCreateTemplateOfflineSignatureIs422 绑定已下线的签名 → 422。
//
// offline 是终态：绑上去等于创建「永远发不出去」的模板。
func TestCreateTemplateOfflineSignatureIs422(t *testing.T) {
	f := newWriteFixture(t)
	f.sigs.rows[9400] = &SignatureWriteRecord{
		ID: 9400, UserID: 508, Name: "已下线", NormalizedName: "已下线",
		Status: SignatureOffline,
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "下线", "content": "内容", "signature_id": "9400",
		"category": "notification",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("绑定已下线签名应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "下线") {
		t.Fatalf("422 详情应说明「已下线」，实际：%s", rec.Body.String())
	}
}

// TestUpdateTemplateCrossTenantSignatureIs422 改模板时改绑他人签名 → 422。
//
// 只在创建时校验、漏掉更新，等于留了一条绕过通道。
func TestUpdateTemplateCrossTenantSignatureIs422(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(601, 508, templateStatusDraft)
	f.sigs.rows[9500] = &SignatureWriteRecord{
		ID: 9500, UserID: 999, Name: "他人", NormalizedName: "他人", Status: SignatureApproved,
	}
	rec := doJSON(t, f.router(t), http.MethodPatch, "/client/sms/templates/601", map[string]any{
		"name": "越权改绑", "content": "内容", "signature_id": "9500",
		"category": "notification",
	})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("改绑他人签名应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 校验失败时**不得**改动任何字段。
	if f.tpls.rows[601].Name != "测试模板" {
		t.Fatalf("422 后模板名称不该被改，实际 %q", f.tpls.rows[601].Name)
	}
}

// TestDeleteSignatureReferencedByTemplateIs409 被模板引用 → 409。
//
// 库无外键：硬删会让模板指向不存在的签名，发送时才失败。
func TestDeleteSignatureReferencedByTemplateIs409(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(30, 508, SignatureDraft)
	f.seedTemplate(602, 508, templateStatusDraft) // signature_id = 9001
	f.tpls.rows[602].SignatureID = ptrUint64(30)

	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/30", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("被模板引用应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.sigs.rows[30]; !ok {
		t.Fatal("409 时签名不能被删掉")
	}
	if !strings.Contains(rec.Body.String(), "1") {
		t.Fatalf("409 详情应带引用数，实际：%s", rec.Body.String())
	}
}

// TestDeleteSignatureReferencedByOtherTenantIs409 跨租户引用也拦。
//
// 引用计数**不加租户过滤**：否则租户删掉自己的签名会让别人的模板悬空。
func TestDeleteSignatureReferencedByOtherTenantIs409(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(31, 508, SignatureDraft)
	// 999 的模板引用了 508 的签名 31（历史脏数据能造出这种行）。
	f.seedTemplate(603, 999, templateStatusDraft)
	f.tpls.rows[603].SignatureID = ptrUint64(31)

	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/31", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("跨租户引用也应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 详情不得泄露引用方租户。
	if strings.Contains(rec.Body.String(), "999") {
		t.Fatalf("409 详情不得泄露他人租户 ID：%s", rec.Body.String())
	}
}

// TestDeleteSignatureOtherTenantIs404 删他人签名 → 404（不是 409）。
//
// 越权必须 404：409 会泄露「这个签名存在但你不该动」。
func TestDeleteSignatureOtherTenantIs404(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(32, 999, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/32", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("删除他人签名应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.guards.gotCountSignature == 32 {
		t.Fatal("越权时不该走到引用计数（归属在读仓储层已收敛）")
	}
}

// ─────────────────────────────────────────────────────────────
// 401 / 403
// ─────────────────────────────────────────────────────────────

// TestClientWriteGuardsRequireIdentity 7 条端点全部 401。
func TestClientWriteGuardsRequireIdentity(t *testing.T) {
	f := newWriteFixture(t)
	f.claimsOK = false
	cases := []struct{ method, path string }{
		{http.MethodPost, "/client/sms/signatures"},
		{http.MethodPatch, "/client/sms/signatures/1"},
		{http.MethodDelete, "/client/sms/signatures/1"},
		{http.MethodPost, "/client/sms/signatures/1/offline"},
		{http.MethodPost, "/client/sms/templates"},
		{http.MethodPatch, "/client/sms/templates/1"},
		{http.MethodDelete, "/client/sms/templates/1"},
	}
	for _, c := range cases {
		rec := doJSON(t, f.router(t), c.method, c.path, map[string]any{})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 应 401，实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// TestClientWriteGuardsRejectWrongTokenType admin 令牌打会员端 → 403。
func TestClientWriteGuardsRejectWrongTokenType(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "x", "content": "y", "signature_id": "9001", "category": "notification",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin 打会员端应 403，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 500：装配缺失 / 仓储故障
// ─────────────────────────────────────────────────────────────

// TestClientWriteGuardsMissingFails500 守卫未装配时**拒绝执行**，不是放行。
//
// 这是本批的 fail-closed 声明：漏装配的部署不能静默接受跨租户签名。
// 两条依赖守卫的端点返回 500；不依赖的端点（创建/改签名、下线、删模板）
// 照常可用——避免一个装配缺口拖垮整个域。
func TestClientWriteGuardsMissingFails500(t *testing.T) {
	f := newWriteFixture(t)
	f.noGuards = true
	f.svc = f.mustService(t)

	// 依赖守卫：创建模板 → 500。
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
		"name": "缺守卫", "content": "内容", "signature_id": "9001",
		"category": "notification",
	})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("守卫缺失时创建模板应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 500 的 detail 按平台口径**不外泄**（errs.WriteProblem 对 PLT_INTERNAL
	// 清空 detail），因此这里断言行为而不是文本：模板不得落库。
	for _, tpl := range f.tpls.rows {
		if tpl.Name == "缺守卫" {
			t.Fatal("守卫缺失时不该写入模板")
		}
	}

	// 依赖守卫：删签名 → 500。
	f.seedSignature(40, 508, SignatureDraft)
	rec = doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/40", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("守卫缺失时删签名应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.sigs.rows[40]; !ok {
		t.Fatal("500 时签名不能被删掉")
	}

	// 不依赖守卫：改签名 / 下线仍可用。
	f.seedSignature(41, 508, SignatureApproved)
	rec = doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/41/offline", nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("不依赖守卫的下线应 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	rec = doJSON(t, f.router(t), http.MethodPatch, "/client/sms/signatures/41", map[string]any{
		"name": "改名", "source_type": "app",
	})
	if rec.Code == http.StatusInternalServerError {
		t.Fatalf("改签名不依赖守卫，不该 500：%s", rec.Body.String())
	}
}

// TestClientWriteGuardsRepositoryFailureIs500 守卫仓储故障 → 5xx，不得放行。
func TestClientWriteGuardsRepositoryFailureIs500(t *testing.T) {
	t.Run("模板绑定校验故障", func(t *testing.T) {
		f := newWriteFixture(t)
		f.guards.err = errors.New("db down")
		rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates", map[string]any{
			"name": "故障", "content": "内容", "signature_id": "9001",
			"category": "notification",
		})
		if rec.Code < 500 {
			t.Fatalf("守卫故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
		}
		// 故障时不能留下半成品模板。
		for _, tpl := range f.tpls.rows {
			if tpl.Name == "故障" {
				t.Fatal("守卫故障时不该写入模板")
			}
		}
	})

	t.Run("引用计数故障", func(t *testing.T) {
		f := newWriteFixture(t)
		f.seedSignature(50, 508, SignatureDraft)
		f.guards.err = errors.New("db down")
		rec := doJSON(t, f.router(t), http.MethodDelete, "/client/sms/signatures/50", nil)
		if rec.Code < 500 {
			t.Fatalf("引用计数故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
		}
		if _, ok := f.sigs.rows[50]; !ok {
			t.Fatal("计数故障时不能删除（宁可 500 也不能放过可能被引用的签名）")
		}
	})
}

// TestClientWriteGuardsNilRecordIs500 适配器返回 (nil, nil) → 500（实现缺陷）。
func TestClientWriteGuardsNilRecordIs500(t *testing.T) {
	svc, err := NewWriteService(WriteDeps{
		Signatures: &memSignatureWriteRepo{rows: map[uint64]*SignatureWriteRecord{}},
		Templates:  newMemTemplateWriteRepo(),
		Channels:   newMemChannelWriteRepo(),
		Grants:     &memGrantRepo{},
		Accounts:   newMemAccountWriteRepo(508),
		Pricing:    &memPricingWriteRepo{},
		Guards:     nilRecordGuards{},
		Clock:      func() time.Time { return timeZero },
	})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	if err := svc.assertSignatureBindable(context.Background(), 508, 9001); err == nil {
		t.Fatal("(nil, nil) 必须报错，不能当成校验通过")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("应为 PLT_INTERNAL 的 *errs.Error，实际 %T %v", err, err)
	}
}

// nilRecordGuards 永远返回 (nil, nil)。
type nilRecordGuards struct{}

func (nilRecordGuards) GetBindableSignature(context.Context, uint64, uint64) (*SignatureBindRecord, error) {
	return nil, nil
}

func (nilRecordGuards) CountTemplatesBySignature(context.Context, uint64) (int64, error) {
	return 0, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// ptrUint64 返回指向 v 的新指针。
func ptrUint64(v uint64) *uint64 { return &v }

// timeZero 是固定时钟（nilRecordGuards 用例用）。
var timeZero = func() time.Time { return time.Unix(0, 0).UTC() }()
