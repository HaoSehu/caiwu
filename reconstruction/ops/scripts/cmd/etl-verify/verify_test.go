package main

import (
	"testing"
)

// TestSameDatabaseGuard 自比自必须被识别（否则所有差异被掩盖）。
func TestSameDatabaseGuard(t *testing.T) {
	same := []struct{ a, b string }{
		{"u:p@tcp(127.0.0.1:3306)/idc", "u:p@tcp(127.0.0.1:3306)/idc"},
		{"u:p@tcp(127.0.0.1:3306)/idc?parseTime=true", "v:q@tcp(127.0.0.1:3306)/idc"},
	}
	for _, c := range same {
		if !sameDatabase(c.a, c.b) {
			t.Errorf("应判定为同库: %q vs %q", c.a, c.b)
		}
	}

	diff := []struct{ a, b string }{
		{"u:p@tcp(127.0.0.1:3306)/idc", "u:p@tcp(127.0.0.1:3306)/idc_test"},
		{"u:p@tcp(10.0.0.1:3306)/idc", "u:p@tcp(10.0.0.2:3306)/idc"},
		{"u:p@tcp(127.0.0.1:3306)/idc", "u:p@tcp(127.0.0.1:3307)/idc"},
	}
	for _, c := range diff {
		if sameDatabase(c.a, c.b) {
			t.Errorf("不应判定为同库: %q vs %q", c.a, c.b)
		}
	}
}

// TestDsnTarget 提取 host:port/dbname。
func TestDsnTarget(t *testing.T) {
	cases := map[string]string{
		"u:p@tcp(127.0.0.1:3306)/idc":                "tcp(127.0.0.1:3306)/idc",
		"u:p@tcp(127.0.0.1:3306)/idc?parseTime=true": "tcp(127.0.0.1:3306)/idc",
		"u:p@tcp(h:3306)/db":                         "tcp(h:3306)/db",
	}
	for dsn, want := range cases {
		if got := dsnTarget(dsn); got != want {
			t.Errorf("dsnTarget(%q) = %q，期望 %q", dsn, got, want)
		}
	}
	// 非法 DSN
	if got := dsnTarget("no-at-sign"); got != "" {
		t.Errorf("非法 DSN 应返回空，实际 %q", got)
	}
}

// TestParseOnly 维度过滤解析。
func TestParseOnly(t *testing.T) {
	m := parseOnly("1,3,5")
	if !m[1] || m[2] || !m[3] || m[4] || !m[5] {
		t.Errorf("解析错误: %v", m)
	}
	// 越界的忽略
	m = parseOnly("0,1,6,abc")
	if m[0] || !m[1] || m[6] {
		t.Errorf("越界值应被忽略: %v", m)
	}
}
