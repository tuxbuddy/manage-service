package dao

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// daoTxReadonlyTestStaticCheck issue #99 改正方案 3 的静态检查：
//
//	DAO 里 Transaction( 回调内只含读（Find / First / Scan / Raw / Pluck /
//	Count 等，无任何写调用）的事务必须显式传 &sql.TxOptions{ReadOnly: true}
//	——SQLite DSN 带 _txlock=immediate，不带 ReadOnly 的事务一律以
//	BEGIN IMMEDIATE 开局，纯读事务也在事务开头抢全局写锁。
//
// 判定口径：解析 dao 包全部 .go 文件（不含测试），找到
// `<recv>.Transaction(func(<tx> *gorm.DB) error { ... })` 调用；沿调用链
// （tx.Model(...).Where(...).Updates(...) 的链根是 tx）收集方法名，若回调
// 体内没有任何写方法（Create/Update*/Delete/Save/Exec/…）且 Transaction
// 调用没有第二个实参（TxOptions），判红。读写混合的事务不在此列（它们
// 本来就该拿写锁）。
//
// 范围说明：metric.go / alert.go 由另一开发者并行改造（文件边界约定），
// 暂不在本检查范围内；其分支合入后应移出排除名单。
func TestDAOReadOnlyTransactionsDeclareReadOnly(t *testing.T) {
	mutating := map[string]bool{
		"Create": true, "CreateInBatches": true, "Save": true,
		"Update": true, "Updates": true, "UpdateColumn": true, "UpdateColumns": true,
		"Delete": true, "Exec": true,
	}
	excluded := map[string]bool{"metric.go": true, "alert.go": true}

	// chainRoot 沿 Selector/Call 链找根标识符（tx.Model(...).Where(...).X
	// 的根是 tx）。
	chainRoot := func(expr ast.Expr) *ast.Ident {
		for {
			switch e := expr.(type) {
			case *ast.Ident:
				return e
			case *ast.SelectorExpr:
				expr = e.X
			case *ast.CallExpr:
				expr = e.Fun
			default:
				return nil
			}
		}
	}

	root, err := filepath.Abs(filepath.Join("..", "..", "..", "..", "internal", "repo", "db", "dao"))
	if err != nil {
		t.Fatalf("resolve dao dir: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	checked := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") ||
			strings.HasSuffix(name, "_test.go") || excluded[name] {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, filepath.Join(root, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Transaction" || len(call.Args) == 0 {
				return true
			}
			fn, ok := call.Args[0].(*ast.FuncLit)
			if !ok || len(fn.Type.Params.List) == 0 {
				return true
			}
			// 回调第一个参数名（惯用 tx；形参类型须是 *gorm.DB 且具名才检查）。
			star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
			if !ok || len(fn.Type.Params.List[0].Names) == 0 {
				return true
			}
			ident, ok := star.X.(*ast.SelectorExpr)
			if !ok || ident.Sel.Name != "DB" {
				return true
			}
			txName := fn.Type.Params.List[0].Names[0].Name
			if txName == "_" {
				return true
			}
			mutates := false
			reads := false
			ast.Inspect(fn.Body, func(m ast.Node) bool {
				mc, ok := m.(*ast.CallExpr)
				if !ok {
					return true
				}
				msel, ok := mc.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				base := chainRoot(msel.X)
				if base == nil || base.Name != txName {
					return true
				}
				if mutating[msel.Sel.Name] {
					mutates = true
				} else {
					reads = true
				}
				return true
			})
			// 纯读事务（没有任何写调用）且未显式传 TxOptions：判红。
			if !mutates && reads && len(call.Args) == 1 {
				t.Errorf("%s:%d: Transaction(%s) 回调内只有读操作，必须显式传 "+
					"&sql.TxOptions{ReadOnly: true}（否则 BEGIN IMMEDIATE 空抢全局写锁，issue #99）",
					name, fset.Position(call.Pos()).Line, txName)
			}
			checked++
			return true
		})
	}
	if checked == 0 {
		t.Fatal("no Transaction calls found — check the dao dir path")
	}
}
