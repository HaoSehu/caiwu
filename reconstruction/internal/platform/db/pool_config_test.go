package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestOpenAppliesConfiguredConnLifetime 锁定 OPS-CONNLIFE 的回归：
// db.Open 曾经把连接寿命硬编码成 30*time.Minute，导致运维改
// DB_CONN_MAX_LIFETIME 完全不生效（配置看起来有、实际没有）。
//
// 为什么用源码断言而不是运行时断言：`database/sql` 不暴露
// ConnMaxLifetime 的读取接口，反射读私有字段会随标准库实现漂移。
// 这里只在「调用点的参数必须是 cfg.ConnMaxLifetime」这一条上做断言——
// 这正是该缺陷的全部内容，且不依赖任何运行时行为。
func TestOpenAppliesConfiguredConnLifetime(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "db.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 db.go 失败: %v", err)
	}

	var found bool
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetConnMaxLifetime" {
			return true
		}
		// 参数必须是形如 X.ConnMaxLifetime 的选择表达式（即来自配置），
		// 不能是 BasicLit 常量或 time.Duration 乘法。
		arg, ok := call.Args[0].(*ast.SelectorExpr)
		if ok && arg.Sel.Name == "ConnMaxLifetime" {
			found = true
		}
		return true
	})

	if !found {
		t.Fatal("db.Open 必须调用 pool.SetConnMaxLifetime(cfg.ConnMaxLifetime)：写死时长会让 DB_CONN_MAX_LIFETIME 静默失效")
	}
}
