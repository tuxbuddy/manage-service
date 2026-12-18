package routeinv

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// authFor 鉴权要求：与 cmd/server/bootstrap.Run 的 RequireAuth skip 规则、
// RequireAgentAuth 的 IsAgentEndpoint 判定逐字对齐（复用 authmw.IsAgentEndpoint，
// 不重新实现，避免清单与中间件行为漂移）。
func authFor(method, path string) string {
	switch path {
	// 探针别名与主监听器 RequireAuth skip 同一清单（issue #77）。
	// 注：/metrics 不在此列——RequireAuth 豁免但由 METRICS_TOKEN 守门
	//（issue #66），归 AuthTokenMetrics。
	case "/ping", "/health", "/healthz", "/buildVersion", "/ready", "/readyz",
		"/live", "/version",
		"/api/v1/auth/login",
		// 登出幂等且无危险副作用：未登录调用也返回成功并尽力清 Cookie。
		"/api/v1/auth/logout",
		"/api/v1/agent-ca/crl", "/api/v1/agent-ca/cert",
		// 机读 API 契约公开发布（issue #16）：与 bootstrap skip 同一规则。
		"/api/v1/openapi.json", "/api/v1/openapi/docs",
		// OIDC 登录面（issue #23）：与 bootstrap skip 同一规则。
		"/api/v1/auth/oidc/status", "/api/v1/auth/oidc/login",
		"/api/v1/auth/oidc/callback", "/api/v1/auth/oidc/backchannel-logout",
		"/api/v1/auth/oidc/logout", "/api/v1/auth/oidc/logout/callback":
		return AuthPublic
	}
	// /metrics 抓取面（issue #66）：RequireAuth 豁免 + METRICS_TOKEN Bearer
	// 守门（缺省端点关闭），与 bootstrap MetricsAuth 逐字对齐。
	if path == "/metrics" {
		return AuthTokenMetrics
	}
	// 外部告警入站（issue #38）：与 bootstrap skip 同一规则——跳过控制台
	// JWT，handler 内校验共享令牌（ALERT_INBOUND_TOKEN）。
	if path == "/api/v1/integrations/alertmanager" || path == "/api/v1/integrations/prometheus" {
		return AuthTokenInbound
	}
	// 已发布仓库的只读文件面：节点按 URL 直接拉取（不经过控制台鉴权）
	if strings.HasPrefix(path, "/repo/") {
		return AuthPublic
	}
	// 远程 repository-node worker：由节点 token 在 handler 内校验。
	if strings.HasPrefix(path, "/api/v1/repository-node/") {
		return AuthTokenNode
	}
	// 旧 tRPC 契约：兼容层自行校验 X-Token/Authorization。
	if strings.HasPrefix(path, "/trpc.") {
		return AuthTokenTRPC
	}
	if authmw.IsAgentEndpoint(method, path) {
		return AuthAgentToken
	}
	return AuthUser
}

// riskFor 风险级别：委托 middleware.RiskLevel（issue #17 起与服务账号
// scope 校验共用同一份规则，清单标注与鉴权放行不再各写一份）。
// 取值与 middleware.Risk* 同值（read / write / admin）。
func riskFor(method, path string) string {
	return authmw.RiskLevel(method, path)
}

// domainOf 按来源推导业务域；未命中即 error（判红，强制补规则）：
//   - parity：handler 所在源文件名（ai.go → ai），AST 扫描自动生成映射；
//   - idl：hz 生成 handler 的包名（gen/http/handler/command → command）；
//   - legacy-mirror：仓库文件面，归 repository；
//   - legacy-trpc：旧服务前缀表（manage/ocmanager 双品牌归一）；
//   - infra：框架探针。
func domainOf(path, handler, source string) (string, error) {
	switch source {
	case SourceParity:
		return parityDomain(handler)
	case SourceIDL:
		return idlDomain(handler)
	case SourceLegacyMirror:
		return "repository", nil
	case SourceInfra:
		return "infra", nil
	case SourceLegacyTRPC:
		return trpcDomain(path)
	default:
		return "", fmt.Errorf("未知来源 %q（handler %q）", source, handler)
	}
}

// idlDomain 从 gen/http/handler/<pkg>.<Func> 取包名作为域。
func idlDomain(handler string) (string, error) {
	const marker = "/gen/http/handler/"
	i := strings.Index(handler, marker)
	if i < 0 {
		return "", fmt.Errorf("IDL handler %q 不含 %q", handler, marker)
	}
	rest := handler[i+len(marker):]
	pkg, _, ok := strings.Cut(rest, ".")
	if !ok || pkg == "" {
		return "", fmt.Errorf("IDL handler %q 无法解析包名", handler)
	}
	return pkg, nil
}

// parityFuncFiles parity 包顶层函数名 → 定义文件基名（懒加载，扫描一次源码）。
var (
	parityFuncOnce sync.Once
	parityFuncMap  map[string]string
	parityFuncErr  error
)

func loadParityFuncs() {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		parityFuncErr = fmt.Errorf("runtime.Caller 失败")
		return
	}
	parityDir := filepath.Join(filepath.Dir(thisFile), "..", "parity")
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, parityDir,
		func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		parityFuncErr = fmt.Errorf("解析 parity 包失败: %w", err)
		return
	}
	parityFuncMap = map[string]string{}
	for _, pkg := range pkgs {
		for fileName, file := range pkg.Files {
			domain := strings.TrimSuffix(filepath.Base(fileName), ".go")
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Recv != nil {
					// 只登记顶层函数：parity 的路由 handler 全是顶层函数，
					// 方法（如 alertRuleReq.toInput）同名不冲突也不作为 handler。
					continue
				}
				name := fn.Name.Name
				if old, exists := parityFuncMap[name]; exists && old != domain {
					// 同名顶层函数出现在两个文件：域归属有歧义，判红要求消歧。
					parityFuncErr = fmt.Errorf("parity 函数 %s 同时定义于 %s.go 与 %s.go",
						name, old, domain)
					return
				}
				parityFuncMap[name] = domain
			}
		}
	}
}

// parityDomain handler 运行时名 → 定义文件基名（即业务域）。
// 兼容三种形态：pkg.fn、pkg.fn.func1（闭包）、pkg.(*T).method[-fm]（方法值）。
func parityDomain(handler string) (string, error) {
	parityFuncOnce.Do(loadParityFuncs)
	if parityFuncErr != nil {
		return "", parityFuncErr
	}
	const marker = "/parity."
	i := strings.Index(handler, marker)
	if i < 0 {
		return "", fmt.Errorf("parity handler %q 不含 %q", handler, marker)
	}
	name := handler[i+len(marker):]
	if j := strings.Index(name, ".func"); j >= 0 {
		name = name[:j]
	}
	if j := strings.Index(name, "("); j >= 0 {
		// (*T).method 或 (*T).method-fm
		after, _, ok := strings.Cut(name[j:], ").")
		if !ok {
			return "", fmt.Errorf("无法解析方法名 %q", handler)
		}
		name = strings.TrimPrefix(after, "*")
	}
	name = strings.TrimSuffix(name, "-fm")
	domain, ok := parityFuncMap[name]
	if !ok {
		return "", fmt.Errorf("parity 函数 %q 不在 parity 包源文件中（新增文件未扫描？）", name)
	}
	return domain, nil
}

// trpcDomainRules 旧 tRPC 服务前缀 → 业务域（顺序敏感：长前缀在前，
// footstone.UserFavorite 必须先于 footstone.User）。前缀表须与
// internal/transport/legacytrpc 的 serviceRoutes 一一对应，新增服务未登记即判红。
var trpcDomainRules = []struct {
	prefix string
	domain string
}{
	{"footstone.UserFavorite", "favorite"},
	{"footstone.User", "user"},
	{"footstone.Permission", "permission"},
	{"footstone.Audit", "audit"},
	{"footstone.MetricsMeta", "metric"},
	{"footstone.Instance", "instance"},
	{"footstone.Project", "project"},
	{"footstone.Cluster", "cluster"},
	{"footstone.Footstone", "project"},
	{"footstone.Infrastructure", "infra"},
	{"footstone.repositorynode.", "repository_node"},
	{"repositorynode.", "repository_node"},
	{"repository.RepositoryService", "repository"},
	{"sysdiagnose.Project", "diagnosis"},
	{"msg_etl.Metrics", "metric"},
	{"common.Common", "common"},
	{"common.NullService", "common"},
	{"dependence.Authenticator", "auth"},
	{"dependence.Dependence", "common"},
}

// trpcDomain /trpc.<brand>.<service>/:method → 业务域（manage/ocmanager 双品牌归一）。
func trpcDomain(path string) (string, error) {
	rest, ok := strings.CutPrefix(path, "/trpc.")
	if !ok {
		return "", fmt.Errorf("非 tRPC 路径 %q", path)
	}
	rest, _ = strings.CutPrefix(rest, "manage.")
	rest, _ = strings.CutPrefix(rest, "ocmanager.")
	service, _, _ := strings.Cut(rest, "/:method")
	for _, rule := range trpcDomainRules {
		if service == rule.prefix || strings.HasPrefix(service, rule.prefix) {
			return rule.domain, nil
		}
	}
	return "", fmt.Errorf("tRPC 服务 %q 未登记域规则（routeinv.trpcDomainRules）", service)
}

// summarize 汇总统计。
func summarize(routes []Route) Summary {
	s := Summary{
		BySource:   map[string]int{},
		ByContract: map[string]int{},
		ByDomain:   map[string]int{},
		ByAuth:     map[string]int{},
		ByRisk:     map[string]int{},
	}
	s.Total = len(routes)
	for _, r := range routes {
		s.BySource[r.Source]++
		s.ByContract[r.Contract]++
		s.ByDomain[r.Domain]++
		s.ByAuth[r.Auth]++
		s.ByRisk[r.Risk]++
	}
	return s
}

// sortedKeys 返回统计 map 的有序键（生成摘要用）。
func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
