package main

// 本文件让「契约 ↔ 路由表」核对成为 CI 的一部分。
//
// 为什么包一层测试而不是只在 Makefile 里加一条 `go run ./cmd/spectest`：
// CI 的 `go test ./...` 是**无条件**执行的，而 Makefile 目标需要有人记得
// 调用。审计条目 TEST-OPENAPI-UNVALIDATED 的根因正是「没有任何测试读
// api/openapi.yaml」——把它写进 `*_test.go` 才能让漂移在 PR 上直接变红。

import (
	"strings"
	"testing"
)

// TestRechargeDescriptionMustDeclareUnavailable 防描述漂移：
// 充值端点必须同时声明 501 与稳定错误码，删除任一项都必须让门禁变红。
func TestRechargeDescriptionMustDeclareUnavailable(t *testing.T) {
	full := "网关预下单能力未接入时返回 **501**，错误码 `PLT_NOT_IMPLEMENTED`"
	if problems := checkRechargeDescription(full); len(problems) != 0 {
		t.Fatalf("完整描述不应报错：%v", problems)
	}
	if problems := checkRechargeDescription("网关预下单能力未接入时返回 **501**"); len(problems) == 0 {
		t.Fatal("缺少 PLT_NOT_IMPLEMENTED 必须报错")
	}
	if problems := checkRechargeDescription("错误码 `PLT_NOT_IMPLEMENTED`"); len(problems) == 0 {
		t.Fatal("缺少 501 必须报错")
	}
}

// TestSpecMatchesRuntimeRoutes 断言 spec 与运行期路由表双向一致。
func TestSpecMatchesRuntimeRoutes(t *testing.T) {
	root, err := repoRoot()
	if err != nil {
		t.Fatalf("定位仓库根失败: %v", err)
	}
	doc, err := loadSpec(root)
	if err != nil {
		t.Fatalf("加载契约失败: %v", err)
	}
	for path := range doc.Paths.Map() {
		for _, segment := range strings.Split(path, "/") {
			if !strings.HasPrefix(segment, "{") && strings.Contains(segment, "-") {
				t.Errorf("fixed path segment %q contains a hyphen: %s", segment, path)
			}
		}
	}
	routes, err := loadRoutes(root)
	if err != nil {
		t.Fatalf("解析运行期路由表失败: %v", err)
	}
	if len(routes) == 0 {
		t.Fatal("运行期路由表解析为空：解析器与 routes.go 的结构已漂移，" +
			"此时任何比对都会恒真（请修 loadRoutes）")
	}

	if problems := check(routes, scanSpec(doc)); len(problems) > 0 {
		for _, p := range problems {
			t.Error(p)
		}
		t.Fatalf("契约漂移 %d 处：实现与 api/openapi.yaml 必须双向一致", len(problems))
	}
}
