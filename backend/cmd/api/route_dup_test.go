package main

// 路由重复注册的静态检查。
//
// # 为什么需要它（来自 finance 批次的审查发现 B1）
//
// chi 对「同一 method + pattern」的重复注册**不 panic**，而是静默让后注册的
// handler 覆盖前者（`chi/tree.go` 的 latest-wins 语义）。后果：
//
//   - 先注册的 handler 是死代码，永远不会被调用；
//   - `verifyRouteTable` 用 map 去重、`chi.Walk` 只看到一个 leaf、
//     `spectest` 只比对路径是否存在——**三重门禁全部看不见**。
//
// finance 批次实际踩到了：`finance/http.go` 与 `finance/admin_extra.go`
// 注册了同一路径，本批新增的日报 handler 在生产从未生效。
//
// 本测试直接检查 `apiRoutes` 表里是否存在重复的 method+path 键。
// 它挡不住「handler 内部注册重复」的情况（那是 chi 的运行时行为），
// 但能挡住「路由表自己有两行一样」这个最容易发生的形态。
//
// TestNoDuplicateMountedRoutesAcrossFiles 补上后者：静态扫描各域 `Mount*`
// 函数里的 `r.Get/Post/...` 字面量，跨文件检测同一 method+path。

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestNoDuplicateRouteKeys 路由表不得有重复的 method + path。
func TestNoDuplicateRouteKeys(t *testing.T) {
	seen := make(map[string]int, len(apiRoutes))
	for _, rt := range apiRoutes {
		seen[rt.key()]++
	}
	for key, count := range seen {
		if count > 1 {
			t.Errorf("路由表里 %q 出现 %d 次（chi 会让后者静默覆盖前者）", key, count)
		}
	}
}

// TestNoRouteShadowedBySibling 没有路由被同一 method 下更宽松的模式遮蔽。
//
// chi 的 radix 树对静态段优先于参数段，因此 `/a/b` 不会遮蔽 `/a/{id}`。
// 这条测试检查的是更隐蔽的一种：**同一路径在不同鉴权类别里各注册一次**。
// 那会在装配时由 `mountOpenRoutes` / `registerLeftovers` 各挂一遍，
// 后挂的（open 分组）会覆盖前者——如果 open 分组排在最后。
func TestNoRouteShadowedBySibling(t *testing.T) {
	byPath := make(map[string][]string, len(apiRoutes))
	for _, rt := range apiRoutes {
		byPath[rt.method+" "+rt.path] = append(byPath[rt.method+" "+rt.path], rt.auth)
	}
	for key, auths := range byPath {
		if len(auths) > 1 {
			t.Errorf("%q 被多个鉴权类别声明：%v（后装配的会覆盖先装配的）", key, auths)
		}
	}
}

// routePlaceholderPattern 把 chi 的占位符统一成 `{}`：
// 同一位置叫 `{id}` 还是 `{userId}` 对 chi 而言是同一个模式。
var routePlaceholderPattern = regexp.MustCompile(`\{[^}]*\}`)

// chiRouteMethod 把 chi 的注册方法名映射成 HTTP 方法。
func chiRouteMethod(name string) (string, bool) {
	switch name {
	case "Get":
		return "GET", true
	case "Post":
		return "POST", true
	case "Put":
		return "PUT", true
	case "Patch":
		return "PATCH", true
	case "Delete":
		return "DELETE", true
	case "Head":
		return "HEAD", true
	case "Options":
		return "OPTIONS", true
	}
	return "", false
}

// TestNoDuplicateMountedRoutesAcrossFiles 跨 handler 文件检测重复注册。
//
// apiRoutes 表里只有一行不代表 chi 只注册一次：域内可能把同一路径挂在两个
// `Mount*` 函数里（finance 的新客户日报就踩过——`http.go` 与 `admin_extra.go`
// 各注册一次，chi latest-wins 让先注册的 handler 成为永不被调用的死代码，
// 而 route_dup_test / verifyRouteTable / spectest 三处都看不见）。
//
// 本测试静态解析 `backend/internal/**` 的非测试文件，收集所有
// `<接收者>.Get("/...")` 形式的字面量注册，按 method+归一化路径 聚合。
// 同一键出现多次即报错并给出全部位置。
func TestNoDuplicateMountedRoutesAcrossFiles(t *testing.T) {
	root := filepath.Join("..", "..", "internal")
	type site struct {
		pos string
	}
	seen := make(map[string][]site)
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return fmt.Errorf("解析 %s: %w", path, perr)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// 只认 `<ident>.Method(...)`：排除链式调用等形态。
			if _, ok := sel.X.(*ast.Ident); !ok {
				return true
			}
			method, ok := chiRouteMethod(sel.Sel.Name)
			if !ok || len(call.Args) != 1 {
				return true
			}
			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			routePath, uerr := strconv.Unquote(lit.Value)
			if uerr != nil || !strings.HasPrefix(routePath, "/") {
				return true
			}
			key := method + " " + routePlaceholderPattern.ReplaceAllString(routePath, "{}")
			pos := fset.Position(call.Pos())
			seen[key] = append(seen[key], site{pos: fmt.Sprintf("%s:%d", filepath.ToSlash(pos.Filename), pos.Line)})
			return true
		})
		return nil
	})
	if err != nil {
		// internal 不存在时显式跳过，避免在错误工作目录下静默通过。
		if os.IsNotExist(err) {
			t.Skipf("找不到 %s，跳过跨文件重复检测", root)
		}
		t.Fatalf("扫描失败: %v", err)
	}

	var dups []string
	for key, sites := range seen {
		if len(sites) < 2 {
			continue
		}
		locs := make([]string, 0, len(sites))
		for _, s := range sites {
			locs = append(locs, s.pos)
		}
		dups = append(dups, fmt.Sprintf("%q 注册 %d 次：%s", key, len(sites), strings.Join(locs, ", ")))
	}
	sort.Strings(dups)
	for _, d := range dups {
		t.Errorf("%s", d)
	}
}
