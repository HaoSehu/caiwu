package services

// 领域层单测：模型、状态映射、锁定定价解码、指标裁剪、模块状态映射。
//
// 这些用例的共同目标不是「能跑通」，而是钉住几条会直接算错钱或泄露数据的规则：
//
//  1. `StatusFromDB` 遇到非法整数**必须报错**，不能兜底成 active；
//  2. 锁定定价只认整数分键（`base_amount_cents`），不读旧系统的元值键；
//  3. 指标的 value **拒绝小数**（那说明 adapter 漏了 1000 倍缩放）；
//  4. 模块状态未知键一律 unknown（不做模糊匹配）。

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 状态 ───────────────────────────────────────────────────────────────

func TestStatusFromDBMapping(t *testing.T) {
	cases := []struct {
		db   int8
		want ServiceStatus
	}{
		{0, StatusProvisioning},
		{1, StatusActive},
		{2, StatusSuspended},
		{3, StatusTerminated},
		{4, StatusFailed},
	}
	for _, c := range cases {
		got, err := StatusFromDB(c.db)
		if err != nil {
			t.Fatalf("StatusFromDB(%d) 报错: %v", c.db, err)
		}
		if got != c.want {
			t.Errorf("StatusFromDB(%d) = %q，期望 %q", c.db, got, c.want)
		}
	}
}

// TestStatusFromDBRejectsIllegal 非法值必须报错——
// 兜底成 active 会让已终止的服务变成「可续费」。
func TestStatusFromDBRejectsIllegal(t *testing.T) {
	for _, v := range []int8{-1, 5, 99} {
		if _, err := StatusFromDB(v); err == nil {
			t.Errorf("StatusFromDB(%d) 应报错", v)
		}
	}
}

// TestStatusToDBRoundTrip 往返必须一致。
func TestStatusToDBRoundTrip(t *testing.T) {
	for v := int8(0); v <= 4; v++ {
		st, err := StatusFromDB(v)
		if err != nil {
			t.Fatalf("StatusFromDB(%d): %v", v, err)
		}
		back, err := StatusToDB(st)
		if err != nil {
			t.Fatalf("StatusToDB(%q): %v", st, err)
		}
		if back != v {
			t.Errorf("往返不一致：%d → %q → %d", v, st, back)
		}
	}
}

// TestStatusEditable 只有终止态不可编辑。
func TestStatusEditable(t *testing.T) {
	cases := map[ServiceStatus]bool{
		StatusProvisioning: true,
		StatusActive:       true,
		StatusSuspended:    true,
		StatusFailed:       true,
		StatusTerminated:   false,
	}
	for st, want := range cases {
		if got := st.Editable(); got != want {
			t.Errorf("%q.Editable() = %v，期望 %v", st, got, want)
		}
	}
}

// ── 模型校验 ───────────────────────────────────────────────────────────

func TestServiceValidate(t *testing.T) {
	base := func() *Service {
		return &Service{ID: 1, UserID: 7, ProductID: 3, Status: StatusActive, AmountCents: 100}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("合法服务应通过校验: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*Service)
	}{
		{"ID 为 0", func(s *Service) { s.ID = 0 }},
		{"UserID 为 0", func(s *Service) { s.UserID = 0 }},
		{"状态非法", func(s *Service) { s.Status = "bogus" }},
		{"金额为负", func(s *Service) { s.AmountCents = -1 }},
	}
	for _, c := range cases {
		s := base()
		c.mutate(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s：应报错", c.name)
		}
	}
}

// TestCustomHostnameReadsOnlyThatKey 只读 custom_hostname，坏 JSON 不报错。
func TestCustomHostnameReadsOnlyThatKey(t *testing.T) {
	s := &Service{ProvisionData: json.RawMessage(`{"custom_hostname":"web-01","secret":"x"}`)}
	if got := s.CustomHostname(); got != "web-01" {
		t.Errorf("CustomHostname() = %q", got)
	}

	empty := &Service{}
	if got := empty.CustomHostname(); got != "" {
		t.Errorf("无 provision_data 时应返回空串，实际 %q", got)
	}

	broken := &Service{ProvisionData: json.RawMessage(`{not json`)}
	if got := broken.CustomHostname(); got != "" {
		t.Errorf("坏 JSON 应按「没有自定义主机名」处理，实际 %q", got)
	}
}

// ── 锁定定价解码 ───────────────────────────────────────────────────────

// TestDecodeLockedPricingStructured 新结构（整数分）。
func TestDecodeLockedPricingStructured(t *testing.T) {
	raw := []byte(`{
		"monthly":{"enabled":true,"base_amount_cents":9900,"manual_amount_cents":8800},
		"annually":{"enabled":true,"base_amount_cents":99000}
	}`)
	got, err := decodeLockedPricing(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got["monthly"] != 8800 {
		t.Errorf("monthly 应取 manual_amount_cents=8800，实际 %d", got["monthly"])
	}
	if got["annually"] != 99000 {
		t.Errorf("annually 应取 base_amount_cents=99000，实际 %d", got["annually"])
	}
}

// TestDecodeLockedPricingLegacy 旧结构（纯整数分映射）。
func TestDecodeLockedPricingLegacy(t *testing.T) {
	got, err := decodeLockedPricing([]byte(`{"monthly":9900,"quarterly":27000}`))
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if got["monthly"] != 9900 || got["quarterly"] != 27000 {
		t.Errorf("旧结构应原样读取，实际 %+v", got)
	}
}

// TestDecodeLockedPricingDisabled 显式 disabled 的周期不返回。
func TestDecodeLockedPricingDisabled(t *testing.T) {
	raw := []byte(`{"monthly":{"enabled":false,"base_amount_cents":9900}}`)
	got, err := decodeLockedPricing(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if _, ok := got["monthly"]; ok {
		t.Errorf("enabled=false 的周期不应返回价格，实际 %+v", got)
	}
}

// TestDecodeLockedPricingIgnoresLegacyYuanKeys 旧系统的元值键**不读**。
//
// 这是一条账务红线：把 99.00 当 99 分会少收 98.01 元。
func TestDecodeLockedPricingIgnoresLegacyYuanKeys(t *testing.T) {
	raw := []byte(`{"monthly":{"enabled":true,"base_amount":"99.00","manual_amount":"88.00"}}`)
	got, err := decodeLockedPricing(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if _, ok := got["monthly"]; ok {
		t.Fatalf("旧元值键不应被读成整数分，实际 %+v", got)
	}
}

// TestDecodeLockedPricingSkipsUnknownCycle 未知周期跳过而不是整体失败。
func TestDecodeLockedPricingSkipsUnknownCycle(t *testing.T) {
	raw := []byte(`{"weekly":9900,"monthly":5000}`)
	got, err := decodeLockedPricing(raw)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if _, ok := got["weekly"]; ok {
		t.Errorf("未知周期 weekly 应被忽略")
	}
	if got["monthly"] != 5000 {
		t.Errorf("monthly 应保留，实际 %+v", got)
	}
}

// TestDecodeLockedPricingEmpty 空对象返回空 map（调用方回落到商品定价）。
func TestDecodeLockedPricingEmpty(t *testing.T) {
	got, err := decodeLockedPricing([]byte(`{}`))
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("空对象应返回空 map，实际 %+v", got)
	}
}

// TestDecodeLockedPricingInvalidJSON 坏 JSON 报错（数据异常，不是「无锁价」）。
func TestDecodeLockedPricingInvalidJSON(t *testing.T) {
	if _, err := decodeLockedPricing([]byte(`{broken`)); err == nil {
		t.Fatal("坏 JSON 应报错")
	}
}

// ── 指标 ───────────────────────────────────────────────────────────────

// TestParseSnapshotValueRejectsFloat 小数必须拒绝——
// 静默取整会让 12.5% 显示成 12%。
func TestParseSnapshotValueRejectsFloat(t *testing.T) {
	if _, ok := parseSnapshotValue(json.RawMessage(`12.5`)); ok {
		t.Fatal("小数值应被拒绝")
	}
	if v, ok := parseSnapshotValue(json.RawMessage(`12500`)); !ok || v != 12500 {
		t.Fatalf("整数值应被接受，实际 (%d, %v)", v, ok)
	}
}

// TestParseSnapshotTime RFC3339 与 Unix 秒都能解析。
func TestParseSnapshotTime(t *testing.T) {
	ts, ok := parseSnapshotTime(json.RawMessage(`"2026-11-21T10:00:00Z"`))
	if !ok {
		t.Fatal("RFC3339 应可解析")
	}
	if ts.Year() != 2026 || ts.Month() != time.November || ts.Day() != 21 {
		t.Errorf("解析结果错误: %v", ts)
	}

	unix, ok := parseSnapshotTime(json.RawMessage(`1700000000`))
	if !ok {
		t.Fatal("Unix 秒应可解析")
	}
	if unix.Unix() != 1700000000 {
		t.Errorf("Unix 秒解析错误: %v", unix)
	}

	if _, ok := parseSnapshotTime(json.RawMessage(`""`)); ok {
		t.Error("空串应解析失败")
	}
	if _, ok := parseSnapshotTime(json.RawMessage(`"not-a-time"`)); ok {
		t.Error("非法时间串应解析失败")
	}
}

// TestDownsampleKeepsLastPerBucket 每个桶保留最后一个点。
func TestDownsampleKeepsLastPerBucket(t *testing.T) {
	base := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	points := []MetricPoint{
		{TS: base, Value: 1},
		{TS: base.Add(10 * time.Second), Value: 2},
		{TS: base.Add(2 * time.Minute), Value: 3},
	}
	got := downsample(points, time.Minute)
	if len(got) != 2 {
		t.Fatalf("应有 2 个点，实际 %d: %+v", len(got), got)
	}
	if got[0].Value != 2 {
		t.Errorf("第一个桶应保留最后一个点（value=2），实际 %d", got[0].Value)
	}
	if got[1].Value != 3 {
		t.Errorf("第二个桶应保留 value=3，实际 %d", got[1].Value)
	}
}

// TestUnitFor 单位映射稳定。
func TestUnitFor(t *testing.T) {
	if unitFor(MetricCPU) != "percent" {
		t.Error("cpu 单位应为 percent")
	}
	if unitFor(MetricNetworkIn) != "kbps" {
		t.Error("network_in 单位应为 kbps")
	}
	if unitFor("unknown_metric") != "" {
		t.Error("未知指标单位应为空")
	}
}

// TestValidateStep 采样粒度上下限。
func TestValidateStep(t *testing.T) {
	if err := validateStep(30, time.Hour); err == nil {
		t.Error("小于 60 秒应被拒绝")
	}
	if err := validateStep(60, time.Hour); err != nil {
		t.Errorf("60 秒在 1h 窗内应合法: %v", err)
	}
	// 1h 的 1/10 = 360 秒
	if err := validateStep(400, time.Hour); err == nil {
		t.Error("超过区间 1/10 应被拒绝")
	}
	// 30d 的 1/10 远大于 60 秒
	if err := validateStep(3600, 30*24*time.Hour); err != nil {
		t.Errorf("1 小时在 30d 窗内应合法: %v", err)
	}
}

// TestValidMetric 闭集校验。
func TestValidMetric(t *testing.T) {
	for _, m := range []string{MetricCPU, MetricMemory, MetricDisk, MetricNetworkIn, MetricNetworkOut} {
		if !validMetric(m) {
			t.Errorf("%q 应合法", m)
		}
	}
	for _, m := range []string{"", "gpu", "CPU", "network"} {
		if validMetric(m) {
			t.Errorf("%q 应非法", m)
		}
	}
}

// ── 模块状态 ───────────────────────────────────────────────────────────

// TestMapModuleState 已知键映射，未知键 unknown。
func TestMapModuleState(t *testing.T) {
	cases := map[string]string{
		"running":   ModuleOK,
		"RUNNING":   ModuleOK,
		" healthy ": ModuleOK, //nolint:gocritic // 首尾空白是本用例要验证的归一化输入
		"degraded":  ModuleDegraded,
		"warning":   ModuleDegraded,
		"stopped":   ModuleDown,
		"error":     ModuleDown,
		"offline":   ModuleDown,
		// fail-closed：不做模糊匹配
		"not_running":     ModuleUnknown,
		"pending_restart": ModuleUnknown,
		"":                ModuleUnknown,
	}
	for input, want := range cases {
		in := input
		if got := MapModuleState(&in); got != want {
			t.Errorf("MapModuleState(%q) = %q，期望 %q", input, got, want)
		}
	}
	if got := MapModuleState(nil); got != ModuleUnknown {
		t.Errorf("nil 应映射成 unknown，实际 %q", got)
	}
}

// ── 主机名归一化 ───────────────────────────────────────────────────────

func TestNormalizeHostname(t *testing.T) {
	valid := []string{"web-01", "a.b.c", "my_host", "A1"}
	for _, h := range valid {
		if got, err := normalizeHostname(h); err != nil || got != h {
			t.Errorf("%q 应合法，实际 (%q, %v)", h, got, err)
		}
	}

	// 空串合法（表示清空）
	if got, err := normalizeHostname("   "); err != nil || got != "" {
		t.Errorf("空白应按清空处理，实际 (%q, %v)", got, err)
	}

	invalid := []string{"-bad", "bad-", "a b", "a/b", "a:b", "a\"b", "web\n01"}
	for _, h := range invalid {
		if _, err := normalizeHostname(h); err == nil {
			t.Errorf("%q 应非法", h)
		}
	}

	long := strings.Repeat("a", maxHostnameRunes+1)
	if _, err := normalizeHostname(long); err == nil {
		t.Error("超长主机名应非法")
	}
}

// TestHostnameErrorsAreValidation 错误码必须是 422 而非 500。
func TestHostnameErrorsAreValidation(t *testing.T) {
	_, err := normalizeHostname("bad host")
	if err == nil {
		t.Fatal("应报错")
	}
	e := errs.As(err)
	if e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Errorf("应为 PLT_VALIDATION_FAILED，实际 %v", err)
	}
}

// ── 续费月数 ───────────────────────────────────────────────────────────

// TestAddMonthsUsesCalendarMonths 用日历月而不是 30 天。
func TestAddMonthsUsesCalendarMonths(t *testing.T) {
	from := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	got := addMonths(from, 1)
	if got.Month() != time.February || got.Day() != 15 {
		t.Errorf("1 月 15 日 + 1 月应为 2 月 15 日，实际 %v", got)
	}
	year := addMonths(from, 12)
	if year.Year() != 2027 || year.Month() != time.January {
		t.Errorf("+12 月应为次年同月，实际 %v", year)
	}
}
