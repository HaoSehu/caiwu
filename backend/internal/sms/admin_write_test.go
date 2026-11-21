package sms

// sms 域**管理端写状态机**（第二批 14 个端点）的测试。
//
// # 四类覆盖按端点逐条断言
//
//	成功 / 401（缺 claims）/ 403（client 令牌打管理端）/ 404（不存在与越权同形）/ 500（仓储故障不返回零值）
//
// 为什么不挑代表：这 14 个端点的鉴权与错误映射经过五个不同的骨架函数
// （decideSignature / decideTemplate / 通道三兄弟 / 发放 / 账户 / 路由 / 定价），
// 任何一条漏挂鉴权都是一个**独立的越权入口**，抽样覆盖不到。
//
// # 额外钉死的两条硬规则
//
//   - **状态机非法迁移是 409 不是 422**：422 是参数错，409 是状态冲突。
//     混用会让前端把「先等审核通过」误报成「字段格式错」；
//   - **响应不含 PII 与凭据**：完整手机号、完整邮箱、渠道凭据、上游密钥
//     一个都不许出现，用成功路径的真实响应体逐端点扫描。
//
// # 替身与 fixture
//
// 复用 `write_test.go` 的 `writeFixture` 与全部内存替身（同包同测试二进制）。
// 不另建一套：两套 fixture 迟早会在「默认租户 ID」「时钟」这类细节上分叉，
// 而那种分叉会让「同一个端点在两个测试里行为不同」成为难查的问题。

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// ─────────────────────────────────────────────────────────────
// 第二批 14 个 admin 写端点的四类矩阵
// ─────────────────────────────────────────────────────────────
//
// 任务要求的四类覆盖（成功 / 401 / 403 / 404 / 500）在这里**按端点**逐条
// 断言，而不是只挑代表。原因：这 14 个端点的鉴权与错误映射各自经过不同
// 的骨架函数（decideSignature / decideTemplate / 通道三兄弟 / 发放 / 账户 /
// 路由 / 定价），任何一条漏挂鉴权都是一个独立的越权入口，靠「抽样代表」
// 覆盖不到。

// adminWriteEndpoint 描述第二批的一个 admin 写端点。
//
// body 用 `map[string]any` 而不是预序列化字符串：请求体需要能按用例改写
// （例如把 code 改成已存在的），而 `nil` 表示「不传 body」。
type adminWriteEndpoint struct {
	name   string
	method string
	path   string
	body   map[string]any
	// seed 在发请求前准备数据；返回 false 表示该端点的前置条件不适用于本用例。
	seed func(t *testing.T, f *writeFixture) bool
	// wantSuccess 是成功路径的期望状态码。
	wantSuccess int
}

// adminWriteEndpoints 是第二批 14 个端点的完整清单（与任务描述逐字对应）。
//
// 顺序与契约里的分组一致：签名审核 3 → 模板审核 2 → 通道 3 →
// 路由 3 → 发放 1 → 账户 1 → 定价 1。
func adminWriteEndpoints() []adminWriteEndpoint {
	reviewBody := func(reason string) map[string]any {
		return map[string]any{"reason": reason, "note": reason}
	}
	return []adminWriteEndpoint{
		{
			name: "adminApproveSmsSignature", method: http.MethodPost,
			path: "/admin/sms/signatures/60/approve", body: reviewBody("资料齐全"),
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedSignature(60, 508, SignaturePending)
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminRejectSmsSignature", method: http.MethodPost,
			path: "/admin/sms/signatures/61/reject", body: reviewBody("资质不符要求"),
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedSignature(61, 508, SignaturePending)
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminOfflineSmsSignature", method: http.MethodPost,
			path: "/admin/sms/signatures/62/offline", body: reviewBody("上游要求撤回"),
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedSignature(62, 508, SignatureApproved)
				return true
			},
			wantSuccess: http.StatusNoContent,
		},
		{
			name: "adminApproveSmsTemplate", method: http.MethodPost,
			path: "/admin/sms/templates/504/approve", body: reviewBody("模板合规"),
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedTemplate(504, 508, templateStatusPendingDB)
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminRejectSmsTemplate", method: http.MethodPost,
			path: "/admin/sms/templates/505/reject", body: reviewBody("模板内容不合规"),
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedTemplate(505, 508, templateStatusPendingDB)
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminCreateSmsChannel", method: http.MethodPost,
			path:        "/admin/sms/channels",
			body:        map[string]any{"code": "matrix-main", "name": "主通道", "driver": "aliyun"},
			seed:        func(_ *testing.T, _ *writeFixture) bool { return true },
			wantSuccess: http.StatusCreated,
		},
		{
			name: "adminUpdateSmsChannel", method: http.MethodPatch,
			path: "/admin/sms/channels/970",
			body: map[string]any{"code": "matrix-main", "name": "改名", "driver": "aliyun"},
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedChannel(970, true)
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminDeleteSmsChannel", method: http.MethodDelete,
			path: "/admin/sms/channels/971", body: nil,
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedChannel(971, true)
				return true
			},
			wantSuccess: http.StatusNoContent,
		},
		{
			name: "adminCreateSmsChannelRoute", method: http.MethodPost,
			path: "/admin/sms/channel_routes",
			body: map[string]any{"scope": "global", "channel_id": "972", "priority": 5},
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedChannel(972, true)
				return true
			},
			wantSuccess: http.StatusCreated,
		},
		{
			name: "adminUpdateSmsChannelRoute", method: http.MethodPatch,
			path: "/admin/sms/channel_routes/730",
			body: map[string]any{"scope": "global", "channel_id": "973", "priority": 6},
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.seedChannel(973, true)
				f.channels.routes[730] = &ChannelRoute{ID: 730, ChannelID: 973, Priority: 5, Enabled: true}
				return true
			},
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminDeleteSmsChannelRoute", method: http.MethodDelete,
			path: "/admin/sms/channel_routes/731", body: nil,
			seed: func(_ *testing.T, f *writeFixture) bool {
				f.channels.routes[731] = &ChannelRoute{ID: 731, ChannelID: 999, Priority: 5, Enabled: true}
				return true
			},
			wantSuccess: http.StatusNoContent,
		},
		{
			name: "adminGrantSmsPackage", method: http.MethodPost,
			path:        "/admin/sms/accounts/508/package_grants",
			body:        map[string]any{"sku_id": "77", "count": 2, "reason": "新客户赠送体验"},
			seed:        func(_ *testing.T, _ *writeFixture) bool { return true },
			wantSuccess: http.StatusCreated,
		},
		{
			name: "adminUpdateSmsAccount", method: http.MethodPatch,
			path:        "/admin/sms/accounts/508",
			body:        map[string]any{"payg_enabled": true, "reason": "客户升级"},
			seed:        func(_ *testing.T, _ *writeFixture) bool { return true },
			wantSuccess: http.StatusOK,
		},
		{
			name: "adminUpdateSmsPricing", method: http.MethodPut,
			path:        "/admin/sms/pricing",
			body:        map[string]any{"default_price_cents": 5, "observation_days": 7},
			seed:        func(_ *testing.T, _ *writeFixture) bool { return true },
			wantSuccess: http.StatusOK,
		},
	}
}

// TestAdminWriteEndpointsSuccess 14 个端点的成功路径。
func TestAdminWriteEndpointsSuccess(t *testing.T) {
	for _, ep := range adminWriteEndpoints() {
		t.Run(ep.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			if !ep.seed(t, f) {
				t.Skip("前置条件不适用")
			}
			rec := doJSON(t, f.router(t), ep.method, ep.path, ep.body)
			if rec.Code != ep.wantSuccess {
				t.Fatalf("应 %d，实际 %d：%s", ep.wantSuccess, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAdminWriteEndpointsRequireAuth 14 个端点在缺 claims 时必须 401。
//
// **逐个端点**断言：鉴权骨架分散在五个不同的函数里，抽一个代表
// 挡不住「新增端点忘了挂 requireAdmin」。
func TestAdminWriteEndpointsRequireAuth(t *testing.T) {
	for _, ep := range adminWriteEndpoints() {
		t.Run(ep.name, func(t *testing.T) {
			f := newWriteFixture(t)
			f.claimsOK = false
			rec := doJSON(t, f.router(t), ep.method, ep.path, ep.body)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("缺 claims 应 401，实际 %d：%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAdminWriteEndpointsRejectClientToken client 令牌打管理端必须 403。
func TestAdminWriteEndpointsRejectClientToken(t *testing.T) {
	for _, ep := range adminWriteEndpoints() {
		t.Run(ep.name, func(t *testing.T) {
			// 默认 fixture 就是 client 身份；这里不给 seed——
			// 鉴权必须在触达仓储之前拦下。
			f := newWriteFixture(t)
			rec := doJSON(t, f.router(t), ep.method, ep.path, ep.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("client 令牌应 403，实际 %d：%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAdminWriteEndpointsNotFoundAre404 目标不存在时一律 404（越权同形）。
//
// 不带 seed：所有端点都在一个「什么都没有」的 fixture 上打不存在的主键。
// 排除理由分三类：
//   - 创建类（channel / channel_route）：没有「目标」概念；
//   - 全局配置（pricing）：无对象维度；
//   - 发放（package_grants）：sku 不存在是 422（请求参数不可满足），
//     不是 404（该端点已由 TestGrantPackageSKUNotFound 覆盖）。
//
// `adminUpdateSmsAccount` 的默认 fixture 租户 508 **是有账户的**，
// 因此这里显式覆盖路径为不存在的 999。
func TestAdminWriteEndpointsNotFoundAre404(t *testing.T) {
	noTarget := map[string]bool{
		"adminCreateSmsChannel":      true,
		"adminCreateSmsChannelRoute": true,
		"adminGrantSmsPackage":       true,
		"adminUpdateSmsPricing":      true,
	}
	for _, ep := range adminWriteEndpoints() {
		if noTarget[ep.name] {
			continue
		}
		t.Run(ep.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			path := ep.path
			if ep.name == "adminUpdateSmsAccount" {
				path = "/admin/sms/accounts/999"
			}
			rec := doJSON(t, f.router(t), ep.method, path, ep.body)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("目标不存在应 404，实际 %d：%s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestAdminWriteEndpointsRepositoryFailureIs500 仓储故障必须是 5xx。
//
// 每个端点都注入一次仓储故障，断言：
//   - 状态码 ≥ 500（不得被误映射成 404/409/422）；
//   - 响应体不含零值成功的形状（`"code":0`）。
func TestAdminWriteEndpointsRepositoryFailureIs500(t *testing.T) {
	dbDown := errors.New("db down")
	for _, ep := range adminWriteEndpoints() {
		t.Run(ep.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			ep.seed(t, f)
			// 只让**目标仓储**故障：seed 已经写过内存状态，
			// 各替身的 err 一旦设置，后续读写全部失败。
			f.sigs.err = dbDown
			f.tpls.err = dbDown
			f.channels.err = dbDown
			f.grants.err = dbDown
			f.accounts.err = dbDown
			f.pricing.err = dbDown
			rec := doJSON(t, f.router(t), ep.method, ep.path, ep.body)
			if rec.Code < 500 {
				t.Fatalf("仓储故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
			}
			var env struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err == nil && env.Code == 0 {
				t.Fatalf("5xx 响应不得是成功信封：%s", rec.Body.String())
			}
		})
	}
}

// TestAdminWriteEndpointsNoPIINorSecrets 14 个端点的响应都不得含 PII 或凭据。
//
// 检查项取自任务硬规则：完整手机号、完整邮箱、渠道凭据、上游密钥。
// 用**成功路径**的真实响应体扫描——错误响应由 errs 统一构造，不含这些。
func TestAdminWriteEndpointsNoPIINorSecrets(t *testing.T) {
	for _, ep := range adminWriteEndpoints() {
		t.Run(ep.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			if !ep.seed(t, f) {
				t.Skip("前置条件不适用")
			}
			rec := doJSON(t, f.router(t), ep.method, ep.path, ep.body)
			body := rec.Body.String()
			for _, forbidden := range []string{
				"@",             // 完整邮箱（端点的响应里没有任何合法用途需要 @）
				"secret_key",    // 渠道凭据键名
				"access_secret", // 同上
				"ciphertext",    // 密文本身
				"key_id",        // 密钥标识不对外
			} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("响应不得包含 %q：%s", forbidden, body)
				}
			}
			// 完整手机号：11 位连续数字（脱敏形式 `138****5678` 不含连续 11 位）。
			if matched, _ := regexp.MatchString(`\d{11}`, body); matched {
				t.Fatalf("响应不得包含未脱敏手机号：%s", body)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────
// 状态机：非法迁移 409（不是 422）
// ─────────────────────────────────────────────────────────────

// TestAdminStateMachineIllegalTransitionIs409 非法状态迁移必须 409。
//
// 422 是「参数写错了，改参数重发」；409 是「参数没问题，但对象现在这个
// 状态做不了」。两者混用会让前端把「先等审核通过」误报成「字段格式错」。
func TestAdminStateMachineIllegalTransitionIs409(t *testing.T) {
	cases := []struct {
		name   string
		status SignatureStatus
		method string
		path   string
		body   map[string]any
		seedF  func(f *writeFixture)
	}{
		{
			name: "已通过的签名不能再次通过", status: SignatureApproved,
			method: http.MethodPost, path: "/admin/sms/signatures/80/approve",
			body:  map[string]any{"note": "重复通过"},
			seedF: func(f *writeFixture) { f.seedSignature(80, 508, SignatureApproved) },
		},
		{
			name: "已下线的签名不能再驳回", status: SignatureOffline,
			method: http.MethodPost, path: "/admin/sms/signatures/81/reject",
			body:  map[string]any{"reason": "下线后驳回"},
			seedF: func(f *writeFixture) { f.seedSignature(81, 508, SignatureOffline) },
		},
		{
			name:   "草稿不能被强制下线（admin_offline 只接受 approved/pending）",
			status: SignatureDraft,
			method: http.MethodPost, path: "/admin/sms/signatures/82/offline",
			body:  map[string]any{"reason": "草稿强制下线"},
			seedF: func(f *writeFixture) { f.seedSignature(82, 508, SignatureDraft) },
		},
		{
			name: "已通过的模板不能再次通过", status: SignatureApproved,
			method: http.MethodPost, path: "/admin/sms/templates/520/approve",
			body:  map[string]any{"note": "重复通过"},
			seedF: func(f *writeFixture) { f.seedTemplate(520, 508, templateStatusApproved) },
		},
		{
			name: "草稿模板不能驳回（reject 只接受 pending）", status: SignatureDraft,
			method: http.MethodPost, path: "/admin/sms/templates/521/reject",
			body:  map[string]any{"reason": "草稿驳回"},
			seedF: func(f *writeFixture) { f.seedTemplate(521, 508, templateStatusDraft) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWriteFixture(t).withAdmin()
			tc.seedF(f)
			rec := doJSON(t, f.router(t), tc.method, tc.path, tc.body)
			if rec.Code != http.StatusConflict {
				t.Fatalf("非法迁移应 409，实际 %d：%s", rec.Code, rec.Body.String())
			}
			// 断言不是 422：两者对客户端的含义完全不同。
			if rec.Code == http.StatusUnprocessableEntity {
				t.Fatal("非法状态迁移不得返回 422")
			}
		})
	}
}

// TestDeleteChannelReferencedIs409NotDelete 被路由引用的通道删除必须 409 且不删。
func TestDeleteChannelReferencedIs409NotDelete(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedChannel(980, true)
	f.channels.routes[740] = &ChannelRoute{ID: 740, ChannelID: 980, Priority: 1, Enabled: true}
	rec := doJSON(t, f.router(t), http.MethodDelete, "/admin/sms/channels/980", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("被引用应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := f.channels.channels[980]; !ok {
		t.Fatal("409 时不得删除通道")
	}
	if !strings.Contains(rec.Body.String(), "路由") {
		t.Fatalf("409 详情应说明被路由引用：%s", rec.Body.String())
	}
}
