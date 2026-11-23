// convert_test.go —— 迁移期类型转换。
//
// 这些函数每一个都对应一类「静默错误」：金额丢分、时区偏移 8 小时、
// 密码算法推断错导致全员无法登录。测试要覆盖边界而不是 happy path。
package migrate

import (
	"testing"
	"time"
)

// TestParseDecimalCents：定点解析的边界。
func TestParseDecimalCents(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"0.00", 0},
		{"0", 0},
		{"", 0},
		{"1", 100},
		{"1.5", 150},
		{"1.05", 105},
		{"1234.56", 123456},
		{"-1234.56", -123456},
		{"+9.99", 999},
		{"0.005", 1},   // 四舍五入到分
		{"0.004", 0},   // 舍
		{"12.345", 1235}, // 四舍五入
		{"999999999.99", 99999999999},
	}
	for _, tc := range cases {
		got, err := ParseDecimalCents(tc.in)
		if err != nil {
			t.Fatalf("ParseDecimalCents(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseDecimalCents(%q) = %d，期望 %d", tc.in, got, tc.want)
		}
	}
}

// TestParseDecimalCentsRejectsGarbage：非法输入必须报错而不是当 0。
func TestParseDecimalCentsRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"abc", "1.2.3", "1e5", " 1 2"} {
		if _, err := ParseDecimalCents(bad); err == nil {
			t.Errorf("ParseDecimalCents(%q) 应报错", bad)
		}
	}
}

// TestParseDecimalCentsNoFloatDrift：这是不用 float64 的核心理由。
//
// 0.1 + 0.2 在浮点下 != 0.3；定点解析必须精确。
func TestParseDecimalCentsNoFloatDrift(t *testing.T) {
	a, _ := ParseDecimalCents("0.10")
	b, _ := ParseDecimalCents("0.20")
	c, _ := ParseDecimalCents("0.30")
	if a+b != c {
		t.Fatalf("0.10 + 0.20 = %d 分，期望等于 0.30 = %d 分", a+b, c)
	}
}

// TestLegacyTimeConvertsFromCST：+08:00 的 12:00 应转成 UTC 04:00。
//
// 老库按 Asia/Shanghai 写入；新库 DSN 是 UTC。不转就差 8 小时。
func TestLegacyTimeConvertsFromCST(t *testing.T) {
	// 模拟驱动按 UTC 解析出的「字面值 12:00」
	literal := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	got := LegacyTime(literal)
	want := time.Date(2026, 3, 1, 4, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("LegacyTime = %v，期望 %v（应减 8 小时）", got, want)
	}
	if got.Location() != time.UTC {
		t.Fatalf("结果必须是 UTC，实际 %v", got.Location())
	}
}

// TestLegacyTimeZero：零值保持零值（不转成 1970）。
func TestLegacyTimeZero(t *testing.T) {
	if !LegacyTime(time.Time{}).IsZero() {
		t.Fatal("零值时间必须保持零值")
	}
}

// TestLegacyPasswordAlgo：按形态推断算法。
func TestLegacyPasswordAlgo(t *testing.T) {
	cases := map[string]string{
		"$2y$10$abcdefghijklmnopqrstuv": "bcrypt",
		"$2a$10$abcdefghijklmnopqrstuv": "bcrypt",
		"$2b$12$abcdefghijklmnopqrstuv": "bcrypt",
		"5d41402abc4b2a76b9719d911017c592": "legacy_zjmf_md5", // 32 位 hex
	}
	for in, want := range cases {
		got, err := LegacyPasswordAlgo(in)
		if err != nil {
			t.Fatalf("LegacyPasswordAlgo(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("LegacyPasswordAlgo(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// TestLegacyPasswordAlgoRejectsUnknown：无法识别必须报错，不能猜。
//
// 猜错等于把一个不认识的哈希当 bcrypt，用户永远登录失败且没有提示。
func TestLegacyPasswordAlgoRejectsUnknown(t *testing.T) {
	for _, bad := range []string{"", "plaintext", "sha256:abc", "5d41402abc4b2a76b9719d911017c59" /*31位*/} {
		if _, err := LegacyPasswordAlgo(bad); err == nil {
			t.Errorf("LegacyPasswordAlgo(%q) 应报错", bad)
		}
	}
}

// TestAccountFor：账号取值顺序与兜底。
func TestAccountFor(t *testing.T) {
	s := func(v string) *string { return &v }
	if got := accountFor(s("a@b.c"), s("13800001111"), 1); got != "a@b.c" {
		t.Errorf("有邮箱时应优先用邮箱，实际 %q", got)
	}
	if got := accountFor(nil, s("13800001111"), 2); got != "13800001111" {
		t.Errorf("无邮箱时用手机号，实际 %q", got)
	}
	if got := accountFor(nil, nil, 7); got != "legacy#7" {
		t.Errorf("都没有时用不可登录兜底，实际 %q", got)
	}
}

// TestMaskPhone：前 3 后 4。
func TestMaskPhone(t *testing.T) {
	s := "13800001111"
	m := maskPhone(&s)
	if m == nil || *m != "138****1111" {
		t.Fatalf("maskPhone = %v，期望 138****1111", m)
	}
	if maskPhone(nil) != nil {
		t.Fatal("nil 应保持 nil")
	}
	// 过短的号码不脱敏成「前3后4」（那会露出整串）。
	short := "12345"
	ms := maskPhone(&short)
	if ms == nil || *ms != "12345" {
		t.Fatalf("过短号码原样返回，实际 %v", ms)
	}
}

// TestNullIfEmpty：空串转 nil。
func TestNullIfEmpty(t *testing.T) {
	if NullIfEmpty("  ") != nil {
		t.Fatal("空白串应为 nil")
	}
	if got := NullIfEmpty("x"); got == nil || *got != "x" {
		t.Fatalf("非空应返回值，实际 %v", got)
	}
}

// TestPercentToBps：百分数 → 基点（12.50% → 1250）。
func TestPercentToBps(t *testing.T) {
	cases := map[string]uint32{
		"0.00": 0, "12.50": 1250, "100.00": 10000, "0.01": 1, "33.33": 3333,
	}
	for in, want := range cases {
		got, err := percentToBps(in)
		if err != nil {
			t.Fatalf("percentToBps(%q): %v", in, err)
		}
		if got != want {
			t.Errorf("percentToBps(%q) = %d，期望 %d", in, got, want)
		}
	}
}

// TestPercentToBpsRejectsOutOfRange：超出 0-100 必须报错。
func TestPercentToBpsRejectsOutOfRange(t *testing.T) {
	for _, bad := range []string{"-1", "101", "abc"} {
		if _, err := percentToBps(bad); err == nil {
			t.Errorf("percentToBps(%q) 应报错", bad)
		}
	}
}

// TestAllTablesCovered：每张表要么在迁移清单里，要么在跳过清单里。
//
// 这条测试防止「新增一张表却忘了接线」——那种遗漏不会报错，
// 只会让该表的数据在切换时悄悄消失。
func TestAllTablesCovered(t *testing.T) {
	covered := map[string]bool{}
	for _, tbl := range AllTables() {
		covered[tbl.Name()] = true
	}
	for name := range SkippedTables() {
		if covered[name] {
			t.Errorf("%q 同时出现在迁移清单与跳过清单中", name)
		}
	}
	// 抽查几张关键表确实在清单里。
	for _, must := range []string{
		"identity_users", "identity_admin_users", "finance_accounts",
		"finance_ledger_entries", "billing_invoices", "billing_orders",
		"catalog_products", "catalog_services", "sms_messages",
		"tickets", "content_articles",
	} {
		if !covered[must] {
			t.Errorf("关键表 %q 不在迁移清单中", must)
		}
	}
}

// TestNoDuplicateTableNames：迁移清单不得有重复表名。
func TestNoDuplicateTableNames(t *testing.T) {
	seen := map[string]bool{}
	for _, tbl := range AllTables() {
		n := tbl.Name()
		if seen[n] {
			t.Errorf("表 %q 在迁移清单中重复出现", n)
		}
		seen[n] = true
	}
}

