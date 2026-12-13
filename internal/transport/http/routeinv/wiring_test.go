package routeinv

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestParityRegisterWired 接线完整性（issue #13：未接线的 parity 路由无法进入清单）：
// 扫描 parity 包全部导出的 Register* 注册函数，要求每一个都真实接线——
// 要么被 cmd/server/bootstrap 调用（挂到某个监听器），要么被 parity 包内
// 其它 Register 函数调用（如 RegisterStorageNodeAccess 由 RegisterRepositoryExtras 转挂）。
// 「文件里有 Register 但没人调」= 路由根本不存在于生产 = 判红。
func TestParityRegisterWired(t *testing.T) {
	root := repoRoot(t)
	parityDir := filepath.Join(root, "internal", "transport", "http", "parity")
	bootstrapDir := filepath.Join(root, "cmd", "server", "bootstrap")

	declared := parityRegisterDecls(t, parityDir)
	if len(declared) == 0 {
		t.Fatal("未扫描到 parity 包的 Register* 函数，路径有误？")
	}

	// bootstrap 中的调用：parityhttp.RegisterX(...)
	calledInBootstrap := map[string]bool{}
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, bootstrapDir, func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析 bootstrap 包失败: %v", err)
	}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if ident, ok := sel.X.(*ast.Ident); ok && ident.Name == "parityhttp" {
					calledInBootstrap[sel.Sel.Name] = true
				}
				return true
			})
		}
	}

	// parity 包内部互调：RegisterX(...)（函数声明本身不是 CallExpr，不计入）
	calledInParity := map[string]bool{}
	parityPkgs, err := parser.ParseDir(fset, parityDir, func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析 parity 包失败: %v", err)
	}
	for _, pkg := range parityPkgs {
		for _, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if ident, ok := call.Fun.(*ast.Ident); ok && declared[ident.Name] {
					calledInParity[ident.Name] = true
				}
				return true
			})
		}
	}

	var orphan []string
	for name := range declared {
		if !calledInBootstrap[name] && !calledInParity[name] {
			orphan = append(orphan, name)
		}
	}
	if len(orphan) > 0 {
		t.Errorf("以下 parity Register* 函数存在但从未接线（路由不会注册，清单也采集不到）:\n  %s\n"+
			"修复：在 cmd/server/bootstrap 挂载，或删除死代码", strings.Join(orphan, "\n  "))
	}
}

// parityRegisterDecls 返回 parity 包导出的 Register* 函数名集合。
func parityRegisterDecls(t *testing.T, dir string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("解析 parity 包失败: %v", err)
	}
	names := map[string]bool{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name == nil {
					continue
				}
				if strings.HasPrefix(fn.Name.Name, "Register") {
					names[fn.Name.Name] = true
				}
			}
		}
	}
	return names
}
