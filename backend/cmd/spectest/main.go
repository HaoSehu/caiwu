// Package main 提供 OpenAPI 契约与运行期路由表的**双向比对**。
//
// # 为什么需要这个程序
//
// 审计发现（CONTRACT-1 / BE-OPENAPI-DRIFT / TEST-OPENAPI-UNVALIDATED）：
// 契约 306 条路径与运行期 56 条路由长期分叉，而两道自检都拦不住——
//
//   - `cmd/api` 的 `verifyRouteTable` 只把 chi 的注册结果与 `apiRoutes` 自表
//     双向比对，**从不读 spec**；
//   - CI 的 `make generate-check` 只断言「生成物与 spec 一致」，
//     生成物 `internal/gen` 又没有任何业务包 import，因此恒为真。
//
// 结果是：spec 写它的、实现写它的，两边同时「绿」。
//
// 本程序补上缺失的那一环：**用同一份 `apiRoutes` 与同一份 `api/openapi.yaml`
// 做交叉核对**。它是唯一能阻止再次漂移的机制（审计条目明确要求「必须做」）。
//
// # 怎么读路由表
//
// 不 import `cmd/api`（它是 package main，不可导入），也不手写一份清单
// （清单会与真实表漂移——正是要被防住的那类问题）。这里用 `go/parser`
// **解析 `cmd/api/routes.go` 的源代码**，从 `apiRoutes` 复合字面量里取出
// `method + path`。
//
// 解析失败即报错而不是跳过：一旦路由表的结构变了，本程序应当大声失败，
// 而不是悄悄比对一个空集合（那会让所有断言都「通过」）。
//
// # 判定规则
//
//  1. 每条运行期路由**必须**在 spec 中存在，且该 operation 标
//     `x-implemented: true`；
//  2. 每个标了 `x-implemented: true` 的 operation **必须**有运行期路由
//     （否则是「spec 说有、实际没挂」）；
//  3. 未实现的 operation 必须显式标 `x-implemented: false`——
//     缺标记视同未声明，同样失败（防「新增路径忘记标注」）。
//
// 健康检查（`/healthz` `/readyz` `/metrics`）不在 `apiRoutes` 中，
// 但在 spec 里是 `x-implemented: true`；本程序用显式白名单承认它们。
package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

const (
	// specRelative 是契约文件相对仓库根的位置。
	specRelative = "api/openapi.yaml"
	// routesRelative 是路由表相对仓库根的位置。
	routesRelative = "cmd/api/routes.go"
	// routesVarName 是路由表变量名（路由的存在性唯一清单）。
	routesVarName = "apiRoutes"
	// implementedExt 是本程序与 spec 之间的约定标记。
	implementedExt = "x-implemented"
	// apiPrefix 是业务路由的挂载前缀。
	//
	// `apiRoutes` 里的 path **相对** `/api/v1`（与各域 `Mount*` 的入参口径
	// 一致），而 spec 里的路径是含前缀的完整路径；比对前必须补齐，
	// 否则每条路由都会被判成「不在 spec 中」（实测过）。
	apiPrefix = "/api/v1"
)

// route 是运行期路由表的条目（只取本程序需要的字段）。
//
// wired 表示该路由的依赖链是否齐备（apiRoute.wired）：wired=false 的路由
// 在运行期挂的是 503 桩，**不能**在 spec 里标 x-implemented: true——
// 否则 spec 会谎称功能可用（WIRE-OPEN-SPEC-LIE-03）。
type route struct {
	method, path string
	wired        bool
}

// key 返回比对用的键（与 `apiRoute.key()` 口径一致，但补上挂载前缀，
// 因为 spec 里的路径是完整的 `/api/v1/...`）。
func (r route) key() string { return r.method + " " + apiPrefix + r.path }

// repoRoot 返回仓库根目录。
//
// 用 `runtime.Caller` 定位本文件，再上溯三级（cmd/spectest/<file>）：
// 比依赖当前工作目录可靠——`go test ./...` 的工作目录是包目录，
// 而 `go run ./cmd/spectest` 的工作目录是仓库根，两者不同。
func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("无法定位 spectest 源码位置")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..")), nil
}

// loadSpec 读取并校验 OpenAPI 文档。
//
// 校验（`doc.Validate`）而非只解析：引用断裂、路径参数未声明、schema
// 非法等问题应当在这里失败，而不是等生成客户端时才炸。
func loadSpec(root string) (*openapi3.T, error) {
	path := filepath.Join(root, filepath.FromSlash(specRelative))
	doc, err := openapi3.NewLoader().LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("加载 %s 失败: %w", specRelative, err)
	}
	if verr := doc.Validate(context.Background()); verr != nil {
		return nil, fmt.Errorf("%s 校验失败: %w", specRelative, verr)
	}
	return doc, nil
}

// loadRoutes 从 `cmd/api/routes.go` 解析 `apiRoutes` 表。
//
// 只接受 `{http.MethodX, "/path", ...}` 这种形状；形状变化时报错而不是
// 返回空集合——空集合会让「所有路由都在 spec 里」这条断言恒真。
func loadRoutes(root string) ([]route, error) {
	path := filepath.Join(root, filepath.FromSlash(routesRelative))
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", routesRelative, err)
	}

	var table *ast.CompositeLit
	ast.Inspect(file, func(n ast.Node) bool {
		if table != nil {
			return false
		}
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if name.Name != routesVarName || i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.CompositeLit)
			if ok {
				table = lit
			}
		}
		return true
	})
	if table == nil {
		return nil, fmt.Errorf("%s 中找不到变量 %s（路由表结构已变？本程序必须随之更新）",
			routesRelative, routesVarName)
	}

	out := make([]route, 0, len(table.Elts))
	for _, el := range table.Elts {
		entry, ok := el.(*ast.CompositeLit)
		if !ok || len(entry.Elts) < 2 {
			return nil, fmt.Errorf("%s: %s 的条目形状不是 {method, path, ...}（第 %d 个条目）",
				routesRelative, routesVarName, len(out))
		}
		method, err := methodName(entry.Elts[0])
		if err != nil {
			return nil, err
		}
		lit, ok := entry.Elts[1].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return nil, fmt.Errorf("%s: 路由 %s 的路径不是字符串字面量（本程序无法静态核对，"+
				"请把它写成字面量）", routesRelative, method)
		}
		p := strings.Trim(lit.Value, "`\"")
		// 第 5 个元素是 wired（bool 字面量）。缺省视为 true（向后兼容旧表）。
		wired := true
		if len(entry.Elts) >= 5 {
			if id, ok := entry.Elts[4].(*ast.Ident); ok {
				if id.Name == "false" {
					wired = false
				}
			}
		}
		out = append(out, route{method: method, path: p, wired: wired})
	}
	return out, nil
}

// methodName 把 `http.MethodGet` 还原为 `GET`。
func methodName(expr ast.Expr) (string, error) {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", fmt.Errorf("%s: 路由方法不是 http.MethodX 形式", routesRelative)
	}
	switch sel.Sel.Name {
	case "MethodGet":
		return "GET", nil
	case "MethodPost":
		return "POST", nil
	case "MethodPut":
		return "PUT", nil
	case "MethodPatch":
		return "PATCH", nil
	case "MethodDelete":
		return "DELETE", nil
	default:
		return "", fmt.Errorf("%s: 未登记的路由方法 http.%s（请在 methodName 中补充）",
			routesRelative, sel.Sel.Name)
	}
}

// nonTableRoutes 是不在 `apiRoutes` 表中、但真实挂载的路由。
//
// 健康检查与版本信息在 `cmd/api/main.go` 直接注册（不属于业务路由表），
// 但它们出现在 spec 里；显式列出，避免把它们误判成「spec 说有、实际没挂」。
var nonTableRoutes = map[string]bool{
	"GET /healthz": true,
	"GET /readyz":  true,
	"GET /metrics": true,
	"GET /version": true,
}

// specInventory 是 spec 的 operation 清单（含实现标记）。
type specInventory struct {
	// implemented 是标了 x-implemented: true 的 operation。
	implemented map[string]bool
	// declared 是**所有** operation（无论是否实现）。
	declared map[string]bool
	// unmarked 是缺少 x-implemented 标记的 operation。
	unmarked []string
}

// scanSpec 遍历全部 operation，收集实现标记。
func scanSpec(doc *openapi3.T) specInventory {
	inv := specInventory{
		implemented: make(map[string]bool),
		declared:    make(map[string]bool),
	}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			key := strings.ToUpper(method) + " " + path
			inv.declared[key] = true
			raw, ok := op.Extensions[implementedExt]
			if !ok {
				inv.unmarked = append(inv.unmarked, key)
				continue
			}
			if b, ok := raw.(bool); ok && b {
				inv.implemented[key] = true
			}
		}
	}
	sort.Strings(inv.unmarked)
	return inv
}

// check 执行三项双向核对，返回全部问题（而不是首个问题）。
//
// 一次性列出全部漂移，是为了让人能在一轮里修完；只报第一条会变成
// 「修一条跑一次」的拉锯战。
func check(routes []route, inv specInventory) []string {
	var problems []string

	for _, r := range routes {
		if !inv.declared[r.key()] {
			problems = append(problems, fmt.Sprintf(
				"运行期路由不在 spec 中：%s（请在 %s 补登记，路径段以实现为准）",
				r.key(), specRelative))
			continue
		}
		// x-implemented 必须与「运行期是否真的接线」一致：
		//   wired=true  → spec 必须标 true（否则漏报已完成的能力）；
		//   wired=false → spec 必须标 false（挂 503 桩却标 true 是谎报，
		//                 见 WIRE-OPEN-SPEC-LIE-03）。
		if r.wired && !inv.implemented[r.key()] {
			problems = append(problems, fmt.Sprintf(
				"运行期路由已接线（wired=true）但 spec 未标 %s: true：%s", implementedExt, r.key()))
		}
		if !r.wired && inv.implemented[r.key()] {
			problems = append(problems, fmt.Sprintf(
				"运行期路由是 503 桩（wired=false）却在 spec 标了 %s: true：%s（要么接线，要么改成 false）",
				implementedExt, r.key()))
		}
	}

	live := make(map[string]bool, len(routes)+len(nonTableRoutes))
	for _, r := range routes {
		live[r.key()] = true
	}
	for key := range nonTableRoutes {
		live[key] = true
	}
	for key := range inv.implemented {
		if !live[key] {
			problems = append(problems, fmt.Sprintf(
				"spec 标了 %s: true 但运行期没有该路由：%s（要么接线，要么改成 false）",
				implementedExt, key))
		}
	}

	for _, key := range inv.unmarked {
		problems = append(problems, fmt.Sprintf(
			"spec operation 缺少 %s 标记：%s（true/false 必须显式声明）", implementedExt, key))
	}

	sort.Strings(problems)
	return problems
}

// checkRechargeDescription 防「充值未接入」描述被顺手删掉的回归。
func checkRechargeDescription(desc string) []string {
	var problems []string
	for _, want := range []string{"501", "PLT_NOT_IMPLEMENTED"} {
		if !strings.Contains(desc, want) {
			problems = append(problems, fmt.Sprintf(
				"clientCreateRecharge 描述缺少 %q（充值未接入必须显式声明状态码与稳定错误码）",
				want))
		}
	}
	return problems
}

// verifySemantics 校验无法由路由表覆盖的契约语义。
func verifySemantics(doc *openapi3.T) []string {
	const rechargePath = "/api/v1/client/recharges"
	item := doc.Paths.Map()[rechargePath]
	if item == nil || item.Post == nil {
		return []string{"spec 缺少 POST /api/v1/client/recharges（充值端点不得删除）"}
	}
	return checkRechargeDescription(item.Post.Description)
}

func run() error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	doc, err := loadSpec(root)
	if err != nil {
		return err
	}
	routes, err := loadRoutes(root)
	if err != nil {
		return err
	}
	inv := scanSpec(doc)
	problems := check(routes, inv)
	problems = append(problems, verifySemantics(doc)...)
	if len(problems) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "契约与路由表不一致（%d 处）：\n", len(problems))
		for _, p := range problems {
			b.WriteString("  - " + p + "\n")
		}
		return errors.New(b.String())
	}
	fmt.Fprintf(os.Stdout, "契约核对通过：运行期路由 %d 条，spec 路径 %d 个，全部一致\n",
		len(routes), len(doc.Paths.Map()))
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
