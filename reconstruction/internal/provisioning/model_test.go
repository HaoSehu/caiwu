package provisioning

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// requireValidationError 断言 err 是带业务码的 *errs.Error，且映射为 HTTP 422。
//
// 与 catalog 包同款断言：模型层只允许产出「可映射 problem+json」的错误。
// 裸 errors.New 会被归一成 500，运维就无法区分「入参错」与「内部故障」。
// 固定 422 而不做成参数：本包所有 Validate 都是入参校验，
// 若某天出现 500 的校验错误，那本身就说明错误码选错了。
func requireValidationError(t *testing.T, err error, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望报错，实际通过", why)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("%s：期望 *errs.Error，实际 %T: %v", why, err, err)
	}
	if got := errs.Status(e.Code); got != 422 {
		t.Fatalf("%s：错误码 %s 映射 HTTP %d，期望 422（详情：%s）", why, e.Code, got, e.Detail)
	}
}

func ptrU64(v uint64) *uint64 { return &v }
func ptrStr(v string) *string { return &v }
func ptrU32(v uint32) *uint32 { return &v }

// ── AttemptStatus ──

// TestAttemptStatusValid 三态闭集只对**新写入**生效。
//
// 迁移刻意不给 attempt_status 加 CHECK，因为旧库存量数据可能越界；
// 这里锁定「模型层写入校验只认三值」，同时确保识别大小写变体。
func TestAttemptStatusValid(t *testing.T) {
	cases := []struct {
		status AttemptStatus
		want   bool
	}{
		{AttemptSuccess, true},
		{AttemptFailed, true},
		{AttemptRecorded, true},
		{"", false},
		{"Success", false},
		{"unknown", false},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.Valid(); got != tc.want {
				t.Errorf("Valid(%q) = %v，期望 %v", tc.status, got, tc.want)
			}
		})
	}
}

// TestAttemptStatusSucceededAndRetryable 成功与可重试是互斥的两个真值。
//
// recorded 既不能当成功（掩盖未开通），也不能当可重试（可能重复开通）。
func TestAttemptStatusSucceededAndRetryable(t *testing.T) {
	cases := []struct {
		status    AttemptStatus
		succeeded bool
		retryable bool
	}{
		{AttemptSuccess, true, false},
		{AttemptFailed, false, true},
		{AttemptRecorded, false, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := tc.status.Succeeded(); got != tc.succeeded {
				t.Errorf("Succeeded() = %v，期望 %v", got, tc.succeeded)
			}
			if got := tc.status.Retryable(); got != tc.retryable {
				t.Errorf("Retryable() = %v，期望 %v", got, tc.retryable)
			}
		})
	}
}

// TestAttemptActionKnown 动作非闭集：已登记的四类为真，其它值不是非法。
func TestAttemptActionKnown(t *testing.T) {
	for _, a := range []AttemptAction{ActionProvision, ActionRenew, ActionUpgrade, ActionTrafficPackage} {
		if !a.Known() {
			t.Errorf("Known(%q) = false，期望 true", a)
		}
	}
	// 二期新动作 / 旧库存量值：Known 为 false，但历史行必须仍能原样读取。
	if AttemptAction("suspend").Known() {
		t.Error("未登记动作不应返回 true")
	}
}

// ── ProvisionAttempt.Validate ──

func validAttempt() *ProvisionAttempt {
	return &ProvisionAttempt{
		ServiceID:   ptrU64(42),
		Action:      ActionProvision,
		Status:      AttemptSuccess,
		AttemptedAt: nil,
	}
}

// TestProvisionAttemptValidateOK 最小合法记录必须通过。
//
// ServiceID 用指针：nil 是合法的历史事实（旧 FK SET NULL），不得判错。
func TestProvisionAttemptValidateOK(t *testing.T) {
	if err := validAttempt().Validate(); err != nil {
		t.Fatalf("合法尝试被拒：%v", err)
	}
	noService := validAttempt()
	noService.ServiceID = nil
	if err := noService.Validate(); err != nil {
		t.Fatalf("归属已丢失（service_id=NULL）的尝试必须可写入：%v", err)
	}
}

// TestProvisionAttemptValidateRejects 逐条覆盖拒绝路径，全部按 422 上报。
func TestProvisionAttemptValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(a *ProvisionAttempt)
		why  string
	}{
		{"service_id=0", func(a *ProvisionAttempt) { a.ServiceID = ptrU64(0) }, "0 不是合法主键"},
		{"binding_id=0", func(a *ProvisionAttempt) { a.ServiceUpstreamBindingID = ptrU64(0) }, "未知绑定必须留 nil，不能留 0"},
		{"plugin_id=0", func(a *ProvisionAttempt) { a.PluginID = ptrU64(0) }, "未知插件必须留 nil"},
		{"empty_action", func(a *ProvisionAttempt) { a.Action = "" }, "旧列 NOT NULL"},
		{"long_action", func(a *ProvisionAttempt) { a.Action = AttemptAction(strings.Repeat("x", 81)) }, "VARCHAR(80)"},
		{"bad_status", func(a *ProvisionAttempt) { a.Status = "ok" }, "新写入只允许三值"},
		{"empty_status", func(a *ProvisionAttempt) { a.Status = "" }, "旧列无默认值，必须显式赋值"},
		{"long_trace", func(a *ProvisionAttempt) { a.TraceID = ptrStr(strings.Repeat("t", 65)) }, "VARCHAR(64)"},
		{"bad_request_json", func(a *ProvisionAttempt) { a.RequestMeta = json.RawMessage(`{"a":`) }, "MySQL JSON 列会拒绝"},
		{"bad_response_json", func(a *ProvisionAttempt) { a.ResponseMeta = json.RawMessage(`nope`) }, "MySQL JSON 列会拒绝"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validAttempt()
			tc.mut(a)
			requireValidationError(t, a.Validate(), tc.why)
		})
	}
}

// TestProvisionAttemptFailedNeedsMessage 失败必须带原因；成功不得带原因。
//
// 两者互为矛盾数据：失败无 message 无从排查，成功带 message 会让失败率统计
// 按「error_message 非空」筛时把成功行也算进去。
func TestProvisionAttemptFailedNeedsMessage(t *testing.T) {
	failed := validAttempt()
	failed.Status = AttemptFailed
	requireValidationError(t, failed.Validate(), "失败尝试缺 error_message")

	failed.ErrorMessage = ptrStr("upstream timeout")
	if err := failed.Validate(); err != nil {
		t.Fatalf("失败的尝试带原因应通过：%v", err)
	}

	ok := validAttempt()
	ok.ErrorMessage = ptrStr("stale message")
	requireValidationError(t, ok.Validate(), "成功尝试携带 error_message 自相矛盾")
}

// TestProvisionAttemptRuneLength 列宽按字符计，中文不应被按字节误判。
func TestProvisionAttemptRuneLength(t *testing.T) {
	a := validAttempt()
	a.Status = AttemptFailed
	// 500 个汉字 = 1500 字节，但只占 500 字符，合法。
	a.ErrorMessage = ptrStr(strings.Repeat("失", 500))
	if err := a.Validate(); err != nil {
		t.Fatalf("500 个汉字应通过（VARCHAR 按字符计）：%v", err)
	}
	a.ErrorMessage = ptrStr(strings.Repeat("失", 501))
	requireValidationError(t, a.Validate(), "超过 500 字符必须拒绝而不是静默截断")
}

// ── ConnectionSnapshot.Validate ──

func validConnection() *ConnectionSnapshot {
	return &ConnectionSnapshot{ServiceID: 7, ConnectionType: "default"}
}

// TestConnectionSnapshotSecret 密文是二进制，长度下限与迁移 CHECK 一致。
//
// 关键不变量：nil（未配置）合法；空串 / 短于 40 字节是损坏态，必须拒绝——
// 这正是旧系统把「读失败」伪装成「没配置」的结构性缺口。
func TestConnectionSnapshotSecret(t *testing.T) {
	c := validConnection()
	if c.HasSecret() {
		t.Fatal("未配置凭据时 HasSecret 必须为 false")
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("未配置凭据的连接快照应通过：%v", err)
	}

	c.SecretEncrypted = []byte{}
	requireValidationError(t, c.Validate(), "空密文是损坏态（迁移 CHECK 也会拒）")

	c.SecretEncrypted = make([]byte, 39)
	requireValidationError(t, c.Validate(), "短于 cw1 信封下限 40 字节")

	c.SecretEncrypted = make([]byte, 40)
	if !c.HasSecret() {
		t.Fatal("已配置凭据时 HasSecret 必须为 true")
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("40 字节密文应通过：%v", err)
	}
}

// TestConnectionSnapshotRejects 覆盖端口、连接类型与 JSON 的校验。
func TestConnectionSnapshotRejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(c *ConnectionSnapshot)
		why  string
	}{
		{"zero_service", func(c *ConnectionSnapshot) { c.ServiceID = 0 }, "NOT NULL 主键"},
		{"empty_type", func(c *ConnectionSnapshot) { c.ConnectionType = "" }, "唯一键组成部分"},
		{"port_zero", func(c *ConnectionSnapshot) { c.Port = ptrU32(0) }, "0 不是可连接端口"},
		{"port_too_big", func(c *ConnectionSnapshot) { c.Port = ptrU32(65536) }, "超过 65535"},
		{"bad_json", func(c *ConnectionSnapshot) { c.ConnectionJSON = json.RawMessage(`{`) }, "MySQL JSON 列会拒绝"},
		{"long_ip", func(c *ConnectionSnapshot) { c.IPAddress = ptrStr(strings.Repeat("1", 121)) }, "VARCHAR(120)"},
		{"plugin_zero", func(c *ConnectionSnapshot) { c.PluginID = ptrU64(0) }, "未知插件留 nil"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConnection()
			tc.mut(c)
			requireValidationError(t, c.Validate(), tc.why)
		})
	}

	ok := validConnection()
	ok.Port = ptrU32(65535)
	if err := ok.Validate(); err != nil {
		t.Fatalf("65535 是合法端口上限：%v", err)
	}
}

// ── RuntimeSnapshot.Validate ──

// TestRuntimeSnapshotValidate 运行态快照不解释上游状态，只校验形状与列宽。
func TestRuntimeSnapshotValidate(t *testing.T) {
	now := time.Now()
	r := &RuntimeSnapshot{
		ServiceID:    9,
		StatusKey:    ptrStr("running"),
		StatusText:   ptrStr("运行中"),
		ResourceJSON: json.RawMessage(`{"cpu":2}`),
		MetricsJSON:  json.RawMessage(`{"bandwidth_gb":100}`),
		SnapshotJSON: json.RawMessage(`{"raw":true}`),
		SyncedAt:     &now,
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("合法运行态快照被拒：%v", err)
	}

	bad := &RuntimeSnapshot{ServiceID: 0}
	requireValidationError(t, bad.Validate(), "服务 ID 必填")

	bad = &RuntimeSnapshot{ServiceID: 9, StatusKey: ptrStr(strings.Repeat("s", 61))}
	requireValidationError(t, bad.Validate(), "status_key VARCHAR(60)")

	bad = &RuntimeSnapshot{ServiceID: 9, MetricsJSON: json.RawMessage(`{`)}
	requireValidationError(t, bad.Validate(), "JSON 必须合法")
}

// ── 哨兵错误 ──

// TestErrAttemptNotFound 哨兵错误必须与业务码可配对（404），且能被 errors.Is 识别。
func TestErrAttemptNotFound(t *testing.T) {
	if got := errs.Status(errs.CodePRVAttemptNotFound); got != 404 {
		t.Fatalf("PRV_ATTEMPT_NOT_FOUND 映射 HTTP %d，期望 404", got)
	}
	wrapped := errs.New(errs.CodePRVAttemptNotFound, "attempt 12").WithCause(ErrAttemptNotFound)
	if !errors.Is(wrapped, ErrAttemptNotFound) {
		t.Fatal("哨兵错误必须可经 errors.Is 从业务错误链中识别")
	}
}
