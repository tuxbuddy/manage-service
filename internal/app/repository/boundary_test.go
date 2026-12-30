// boundary_test.go 仓库域架构边界测试（issue #11 验收：模块边界可执行化）。
//
// 用 go/parser 扫描 import 与符号引用，把 domain.go 声明的边界规则固化为
// 测试：依赖方向、跨域白名单、worker 执行缝。规则破坏时测试红，而不是
// 靠 review 记忆。
package repository

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// modulePath 本模块 import 前缀。
const modulePath = "github.com/tuxbuddy/manage-service"

// repoDomainPath 仓库域包路径。
const repoDomainPath = modulePath + "/internal/app/repository"

// crossDomainAllowlist 允许 import 仓库域的其它业务子域（规则 2）：
//   - ai：仓库 AI 分析的只读契约（Default().Get / *View）；
//   - integration：集成测试装配（非生产子域）。
var crossDomainAllowlist = map[string]bool{
	modulePath + "/internal/app/ai":          true,
	modulePath + "/internal/app/integration": true,
}

// transportPrefixes 传输/生成/入口层 import 前缀（规则 1：领域禁止依赖）。
var transportPrefixes = []string{
	modulePath + "/internal/transport/",
	modulePath + "/gen/",
	modulePath + "/cmd/",
}

// workerAllowedImports worker 二进制允许的本仓 import 集（规则 4）：
// 只依赖执行缝（本域纯函数/数据结构）与库表模型，不触 dao / 传输层。
var workerAllowedImports = map[string]bool{
	repoDomainPath:                         true,
	modulePath + "/internal/repo/db/model": true,
}

// workerAllowedSymbols worker 允许引用的仓库域导出符号（执行缝白名单）。
var workerAllowedSymbols = map[string]bool{
	"WorkerSync":    true,
	"WorkerPublish": true,
	"LoadSigner":    true,
	"Signer":        true,
	"NodeFileSpec":  true,
	"WorkerSpec":    true,
	"NewStore":      true,
	"Store":         true,
}

// goFiles 返回 dir 下（不含子目录）的全部 .go 文件路径。
func goFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	out := []string{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		out = append(out, filepath.Join(dir, entry.Name()))
	}
	sort.Strings(out)
	return out
}

// parsedFile 已解析的源文件。
type parsedFile struct {
	file *ast.File
	path string
}

// parseFile 解析单个文件（解析失败直接 Fatal——语法错误由构建兜住）。
func parseFile(t *testing.T, fset *token.FileSet, path string) *parsedFile {
	t.Helper()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return &parsedFile{file: file, path: path}
}

// goRoot 从测试进程工作目录推导仓库根（go test 的 cwd 是被测包目录）。
func goRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	// 本测试位于 internal/app/repository，向上 3 级即仓库根。
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
	if !isServiceRoot(root) {
		t.Fatalf("unexpected module at repo root: %s", root)
	}
	return root
}

// A worktree, extracted bundle or CI checkout can use an arbitrary directory
// name. Check the module owning the source before applying the allowlist.
func isServiceRoot(root string) bool {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		text, _, _ := strings.Cut(line, "//")
		parts := strings.Fields(text)
		if len(parts) != 0 && parts[0] == "module" {
			return len(parts) == 2 && (parts[1] == modulePath || parts[1] == `"`+modulePath+`"`)
		}
	}
	return false
}

func TestBoundaryRootFollowsModule(t *testing.T) {
	root := t.TempDir()
	if isServiceRoot(root) {
		t.Fatal("missing go.mod")
	}
	for _, tc := range []struct {
		content string
		want    bool
	}{
		{"module " + modulePath + "\n\ngo 1.27\n", true},
		{"// comment\n\nmodule\t\"" + modulePath + "\" // local\n", true},
		{"module example.com/manage-service\n", false},
		{"module " + modulePath + "-extra\n", false},
		{"// module " + modulePath + "\n", false},
	} {
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(tc.content), 0600); err != nil {
			t.Fatal(err)
		}
		if isServiceRoot(root) != tc.want {
			t.Fatalf("unexpected root decision for %q", tc.content)
		}
	}
}

// TestDomainDoesNotImportTransport 规则 1：领域不依赖传输/生成/入口层。
func TestDomainDoesNotImportTransport(t *testing.T) {
	root := goRoot(t)
	dir := filepath.Join(root, "internal", "app", "repository")
	fset := token.NewFileSet()
	for _, path := range goFiles(t, dir) {
		f := parseFile(t, fset, path)
		for _, imp := range f.file.Imports {
			raw := strings.Trim(imp.Path.Value, `"`)
			for _, prefix := range transportPrefixes {
				if strings.HasPrefix(raw, prefix) {
					t.Errorf("%s imports transport/gen/cmd layer %q — 仓库域不得依赖传输层", f.path, raw)
				}
			}
		}
	}
}

// TestCrossDomainImportsAllowlist 规则 2：其它业务子域 import 仓库域必须在
// 白名单内（ai 只读契约 / integration 测试装配）。
func TestCrossDomainImportsAllowlist(t *testing.T) {
	root := goRoot(t)
	appDir := filepath.Join(root, "internal", "app")
	fset := token.NewFileSet()
	entries, err := os.ReadDir(appDir)
	if err != nil {
		t.Fatalf("read %s: %v", appDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "repository" {
			continue
		}
		domain := filepath.Join(appDir, entry.Name())
		for _, path := range goFiles(t, domain) {
			f := parseFile(t, fset, path)
			for _, imp := range f.file.Imports {
				raw := strings.Trim(imp.Path.Value, `"`)
				if raw != repoDomainPath {
					continue
				}
				if !crossDomainAllowlist[modulePath+"/internal/app/"+entry.Name()] {
					t.Errorf("子域 internal/app/%s (%s) import 仓库域 %q 不在白名单；请走仓库域对外读契约",
						entry.Name(), filepath.Base(path), raw)
				}
			}
		}
	}
}

// TestWorkerExecutionSeam 规则 4：repository-node worker 只依赖执行缝——
// 本仓 import 集合受控，且对仓库域的符号引用全部在白名单内（不触库、
// 不触传输层、不引用控制面编排内部）。
func TestWorkerExecutionSeam(t *testing.T) {
	root := goRoot(t)
	dir := filepath.Join(root, "cmd", "repository-node")
	fset := token.NewFileSet()
	for _, path := range goFiles(t, dir) {
		f := parseFile(t, fset, path)
		for _, imp := range f.file.Imports {
			raw := strings.Trim(imp.Path.Value, `"`)
			if !strings.HasPrefix(raw, modulePath) {
				continue // 第三方/标准库不管
			}
			if !workerAllowedImports[raw] {
				t.Errorf("worker %s imports %q 超出执行缝（只允许仓库域纯函数与 model）",
					filepath.Base(path), raw)
			}
		}
		// 符号级：repoapp.X 的引用必须在执行缝白名单内。
		used := map[string]bool{}
		ast.Inspect(f.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || ident.Name != "repoapp" {
				return true
			}
			used[sel.Sel.Name] = true
			return true
		})
		for name := range used {
			if !workerAllowedSymbols[name] {
				t.Errorf("worker %s 引用 repoapp.%s 超出执行缝白名单", filepath.Base(path), name)
			}
		}
	}
}

// TestTransportOnlyUsesExportedContract 规则 3（抽查）：HTTP parity 的仓库
// 面只经 Default() 单例与导出结构体接入，不允许 import 域内非导出符号
// （Go 语法上不可能 import 非导出符号，这里断言接入点收敛在 Default()），
// 防止未来出现绕过 Service 的第二通道。
func TestTransportOnlyUsesExportedContract(t *testing.T) {
	root := goRoot(t)
	dir := filepath.Join(root, "internal", "transport", "http", "parity")
	for _, path := range goFiles(t, dir) {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(raw)
		if !strings.Contains(text, repoDomainPath) {
			continue
		}
		// 接入面只允许 Default() 单例（或显式 NewService 的测试装配）。
		if !strings.Contains(text, ".Default()") && !strings.HasSuffix(path, "_test.go") {
			t.Errorf("%s import 仓库域但未经过 Default() 单例接入", filepath.Base(path))
		}
	}
}
