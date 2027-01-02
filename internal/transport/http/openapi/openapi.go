// Package openapi 生成对外发布的 OpenAPI 3 机读契约（issue #16）。
//
// 单一真相源：路径/方法/鉴权/风险与 docs/routes.json 同源——都来自
// routeinv.Collect() 从真实 Hertz 路由树采集，不存在第二份手抄件；
// 请求/响应结构从源码类型信息（golang.org/x/tools/go/packages）推导：
// handler 里 Bind 的请求类型、resp.Success/resp.Page 的载荷类型逐一展开，
// 展不开的（map[string]any 动态键等）降级为
// additionalProperties:true 的通用载荷，并在 info.description 给出诚实的
// 覆盖率统计。
//
// 重新生成入库契约（CI 判红时执行）：
//
//	go test ./internal/transport/http/openapi -run TestOpenAPISpec -update
//
// 运行期服务（GET /api/v1/openapi.json）直接读取入库文件（go:embed，见
// docs 包），不在请求路径上跑类型加载——生产镜像里没有 Go 工具链。
package openapi

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	"github.com/tuxbuddy/manage-service/internal/transport/http/routeinv"
)

const (
	// ModulePath 本模块路径（handler 运行时名与 import path 的前缀）。
	ModulePath = "github.com/tuxbuddy/manage-service"
	// SpecVersion 契约版本：与仓库 tag 对应（消费方按 tag pin；服务运行时
	// 版本见 GET /version，构建期注入，不进契约文件以保持字节级可复现）。
	SpecVersion = "1.0.0"
	// SpecFile 入库契约文件（相对仓库根）。
	SpecFile = "docs/openapi.json"
)

// Generate 从真实路由树 + 源码类型信息构建 OpenAPI 文档，返回带缩进与
// 末尾换行的 JSON（确定性输出：map 键由 encoding/json 排序，数组顺序固定）。
func Generate() ([]byte, error) {
	inv, err := routeinv.Collect()
	if err != nil {
		return nil, fmt.Errorf("采集路由清单失败: %w", err)
	}
	env, err := loadEnv()
	if err != nil {
		return nil, fmt.Errorf("加载类型信息失败: %w", err)
	}
	g := &generator{env: env, components: map[string]any{"Error": errorSchema()}}
	paths := g.buildPaths(inv)
	doc := map[string]any{
		"openapi": "3.0.3",
		"info":    g.info(inv),
		"servers": []any{map[string]any{
			"url":         "/",
			"description": "当前部署同源；实际基址以网关/部署为准",
		}},
		"tags":       g.tags(inv),
		"paths":      paths,
		"components": map[string]any{"securitySchemes": securitySchemes(), "schemas": g.components},
	}
	payload, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化契约失败: %w", err)
	}
	return append(payload, '\n'), nil
}

// generator 单次生成过程中的可变状态（组件注册表 + 覆盖率计数）。
type generator struct {
	env        *env
	components map[string]any // 组件名 → JSON Schema（惰性注册，$ref 复用）

	// 覆盖率计数（写进 info.description 与 x-coverage）。
	totalOps     int
	reqTyped     int // 有请求体的非 GET 操作中，声明了 body schema 的数量
	reqEligible  int // 非 GET/HEAD/OPTIONS 操作总数
	respTyped    int // data 载荷被逐字段展开的操作数
	getWithQuery int // GET/HEAD 中声明了 query 参数的操作数
	getTotal     int
}

// info 构建 info 对象（含诚实的覆盖率统计与版本 pin 说明）。
func (g *generator) info(inv *routeinv.Inventory) map[string]any {
	desc := strings.Join([]string{
		"manage-service 对外 HTTP 契约（OpenAPI 3.0.3）。",
		"",
		fmt.Sprintf("覆盖全部 %d 条已注册路由（含 IDL 生成、parity 手写、旧契约兼容与框架探针），"+
			"与 docs/routes.json 同源：路由增删或属性变更而契约未重新生成时，CI 漂移测试判红。", inv.Summary.Total),
		"",
		fmt.Sprintf("覆盖率（如实统计）：请求体 schema %d/%d；GET query 参数 %d/%d；"+
			"响应 data 逐字段声明 %d/%d。未逐字段声明的载荷以 additionalProperties:true 的"+
			"通用对象给出（可在 handler 源码或 IDL 中查证），x-handler 字段标注每条路由的实现函数。",
			g.reqTyped, g.reqEligible, g.getWithQuery, g.getTotal, g.respTyped, g.totalOps),
		"",
		"版本 pin：info.version 为契约版本；服务运行时版本见 GET /version（构建期注入）。" +
			"消费方按仓库 tag 拉取本文件做契约对账。",
		"",
		"重新生成：go test ./internal/transport/http/openapi -run TestOpenAPISpec -update",
	}, "\n")
	return map[string]any{
		"title":       "manage-service API",
		"version":     SpecVersion,
		"description": desc,
		"license":     map[string]any{"name": "UNLICENSED"},
		"x-coverage": map[string]any{
			"routes_total":        inv.Summary.Total,
			"operations_total":    g.totalOps,
			"request_body_typed":  []int{g.reqTyped, g.reqEligible},
			"get_query_typed":     []int{g.getWithQuery, g.getTotal},
			"response_data_typed": []int{g.respTyped, g.totalOps},
			"generation_source":   "routeinv (docs/routes.json 同源) + go/packages 类型信息",
			"spec_regen_command":  "go test ./internal/transport/http/openapi -run TestOpenAPISpec -update",
		},
	}
}

// tags 按清单中的业务域生成 tag（稳定排序）。
func (g *generator) tags(inv *routeinv.Inventory) []any {
	names := make([]string, 0, len(inv.Summary.ByDomain))
	for d := range inv.Summary.ByDomain {
		names = append(names, d)
	}
	sort.Strings(names)
	out := make([]any, 0, len(names))
	for _, d := range names {
		item := map[string]any{"name": d}
		if desc, ok := domainDescriptions[d]; ok {
			item["description"] = desc
		}
		out = append(out, item)
	}
	return out
}

// securitySchemes 凭据形态（与 bootstrap 中间件规则对齐）。
func securitySchemes() map[string]any {
	return map[string]any{
		"serviceAccountAuth": map[string]any{
			"type": "apiKey", "in": "header", "name": "X-API-Key",
			"description": "单项目服务账号权限见 x-project-scope。commands:status 必须指定 metadata_only=true。",
		},
		"bearerAuth": map[string]any{
			"type": "http", "scheme": "bearer", "bearerFormat": "JWT",
			"description": "控制台 JWT（POST /api/v1/auth/login 签发）；Cookie 会话等价可用",
		},
		"agentTokenAuth": map[string]any{
			"type": "apiKey", "in": "header", "name": "X-Agent-Token",
			"description": "agent 接入端点令牌（注册/心跳/任务拉取等）",
		},
		"nodeTokenAuth": map[string]any{
			"type": "apiKey", "in": "header", "name": "X-Repository-Node-Token",
			"description": "repository-node 节点令牌（handler 内校验）",
		},
		"inboundTokenAuth": map[string]any{
			"type": "apiKey", "in": "header", "name": "X-Inbound-Token",
			"description": "外部告警入站共享令牌（ALERT_INBOUND_TOKEN，Alertmanager/Prometheus 推送；也可放 Authorization: Bearer）",
		},
		"arkTokenAuth": map[string]any{"type": "http", "scheme": "bearer", "description": "Ark 鉴权服务专用令牌（ARK_ACCESS_TOKEN）"},
		"metricsTokenAuth": map[string]any{
			"type": "http", "scheme": "bearer",
			"description": "/metrics 抓取令牌（METRICS_TOKEN，issue #66：未配置时端点关闭，任何请求 401；Prometheus scrape_configs.authorization.credentials 直接对接）",
		},
	}
}

// securityFor 按清单 auth 字段给出操作级 security（public 为空数组）。
func securityFor(r routeinv.Route) []any {
	// 这些只读操作已用真实服务账号联调。管理凭据等仅限人类的路由保留原要求。
	if r.Auth == routeinv.AuthUser && middleware.ServiceReadScope(r.Method, r.Path) != "" {
		return []any{map[string]any{"bearerAuth": []any{}}, map[string]any{"serviceAccountAuth": []any{}}}
	}
	switch r.Auth {
	case routeinv.AuthPublic:
		return []any{}
	case routeinv.AuthServiceAccount:
		return []any{map[string]any{"serviceAccountAuth": []any{}}}
	case routeinv.AuthAgentToken:
		return []any{map[string]any{"agentTokenAuth": []any{}}}
	case routeinv.AuthTokenNode:
		return []any{map[string]any{"nodeTokenAuth": []any{}}}
	case routeinv.AuthTokenArk:
		return []any{map[string]any{"arkTokenAuth": []any{}}}
	case routeinv.AuthTokenInbound:
		return []any{map[string]any{"inboundTokenAuth": []any{}}}
	case routeinv.AuthTokenMetrics:
		return []any{map[string]any{"metricsTokenAuth": []any{}}}
	default: // AuthUser
		return []any{map[string]any{"bearerAuth": []any{}}}
	}
}

// buildPaths 构建 paths 对象（按路径稳定排序；同路径多方法合并）。
func (g *generator) buildPaths(inv *routeinv.Inventory) map[string]any {
	byPath := map[string][]routeinv.Route{}
	for _, r := range inv.Routes {
		tpl := pathTemplate(r.Path)
		byPath[tpl] = append(byPath[tpl], r)
	}
	paths := map[string]any{}
	for tpl, routes := range byPath {
		item := map[string]any{}
		for _, r := range routes {
			g.totalOps++
			// OpenAPI 3.0 has no CONNECT field. Keep the proxy route and
			// all its metadata as an extension for inventory consumers.
			method := strings.ToLower(r.Method)
			if method == "connect" {
				method = "x-connect"
			}
			item[method] = g.operation(r)
		}
		paths[tpl] = item
	}
	return paths
}

// operation 构建单个操作对象。
func (g *generator) operation(r routeinv.Route) map[string]any {
	doc, body := g.env.handlerDoc(r.Handler)
	bodyMethods := map[string]bool{"POST": true, "PUT": true, "PATCH": true, "DELETE": true}
	isBodyMethod := bodyMethods[r.Method]
	isRead := r.Method == "GET" || r.Method == "HEAD"

	if isBodyMethod {
		g.reqEligible++
	} else if isRead {
		g.getTotal++
	}

	op := map[string]any{
		"operationId": operationID(r.Method, r.Path),
		"tags":        []string{r.Domain},
		"security":    securityFor(r),
		"x-handler":   r.Handler,
		"x-source":    r.Source,
		"x-contract":  r.Contract,
		"x-risk":      r.Risk,
	}
	if scope := middleware.ServiceReadScope(r.Method, r.Path); scope != "" {
		op["x-project-scope"] = scope
	}
	if summary := docSummary(doc); summary != "" {
		op["summary"] = summary
	}
	if desc := docDescription(doc); desc != "" {
		op["description"] = desc
	}
	if params := pathParams(r.Path); len(params) > 0 {
		op["parameters"] = params
	}

	// 请求：绑定类型对 GET 是 query 参数，对写方法是 JSON 请求体。
	if body != nil {
		if t, required := boundType(body, g.env.ti); t != nil {
			switch {
			case isBodyMethod:
				schema, typed := g.typeSchema(t)
				if typed {
					g.reqTyped++
					op["requestBody"] = map[string]any{
						"required": required,
						"content":  map[string]any{"application/json": map[string]any{"schema": schema}},
					}
				}
			case isRead:
				if params := g.queryParams(t); len(params) > 0 {
					g.getWithQuery++
					existing, _ := op["parameters"].([]any)
					op["parameters"] = append(existing, params...)
				}
			}
		}
	}

	if r.Method == "POST" && pathTemplate(r.Path) == "/api/v1/agents/{agent_id}/plugin-data" {
		params, _ := op["parameters"].([]any)
		op["parameters"] = append(params, map[string]any{
			"name": "X-Manage-Plugin-Upload", "in": "header", "required": false,
			"description": "普通插件指标（类型 0 或 1）的单次上传编号。重试保持编号与请求体不变，新上报使用新编号。每节点最近 64 个回执最多有效 600 秒，重试命中返回 rows=0。ClickHouse 结果待核对时，仅按服务生成的引用检查原始行数，无法完整确认则返回错误。未携带编号时按原逻辑写入。类型化事件沿用各自规则。",
			"schema":      map[string]any{"type": "string", "pattern": "^[0-9a-f]{32}$"},
		})
		op["requestBody"] = map[string]any{"required": true, "content": map[string]any{
			"application/octet-stream": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}},
		}}
		g.reqTyped++
	}
	op["responses"] = g.responses(r, body)
	return op
}

// 错误响应可能来自 resp.ErrorWithData 或中间件 Fail。前者可以省略 data，
// 后者通常返回 null，并携带 trace_id。不要把 data 限制成对象。
func errorSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"code", "message"},
		"properties": map[string]any{
			"code":     map[string]any{"type": "integer"},
			"message":  map[string]any{"type": "string"},
			"data":     map[string]any{},
			"trace_id": map[string]any{"type": "string"},
		},
	}
}

// responses 构建 200/401 响应；镜像文件面按二进制流给 schema。
func (g *generator) responses(r routeinv.Route, body *ast.BlockStmt) map[string]any {
	errorRef := map[string]any{"$ref": "#/components/schemas/Error"}
	if r.Method == "GET" && pathTemplate(r.Path) == "/api/v1/projects/{project_id}/patch-assessments/{run_id}/export" {
		g.respTyped++
		return map[string]any{
			"200": map[string]any{"description": "逐主机和软件包的补丁合规报告", "content": map[string]any{"text/csv": map[string]any{"schema": map[string]any{"type": "string"}}}},
			"401": map[string]any{"description": "需要登录", "content": map[string]any{"application/json": map[string]any{"schema": errorRef}}},
		}
	}
	switch r.Source {
	case routeinv.SourceLegacyMirror:
		// 仓库文件镜像：二进制流（RPM/元数据文件），结构明确 → 计入已声明。
		g.respTyped++
		return map[string]any{
			"200": map[string]any{
				"description": "文件内容（application/octet-stream）",
				"content": map[string]any{
					"application/octet-stream": map[string]any{
						"schema": map[string]any{"type": "string", "format": "binary"},
					},
				},
			},
			"404": map[string]any{"description": "文件或仓库不存在",
				"content": map[string]any{"application/json": map[string]any{"schema": errorRef}}},
		}
	}

	data, typed := g.responseData(body)
	if typed {
		g.respTyped++
	}
	envelope := map[string]any{
		"type":     "object",
		"required": []string{"code", "message"},
		"properties": map[string]any{
			"code":    map[string]any{"type": "integer"},
			"message": map[string]any{"type": "string"},
			"data":    data,
		},
	}
	responses := map[string]any{
		"200": map[string]any{
			"description": "成功",
			"content":     map[string]any{"application/json": map[string]any{"schema": envelope}},
		},
	}
	if r.Auth != routeinv.AuthPublic {
		responses["401"] = map[string]any{
			"description": "未认证 / 令牌无效或已吊销",
			"content":     map[string]any{"application/json": map[string]any{"schema": errorRef}},
		}
	}
	if r.Auth == routeinv.AuthServiceAccount {
		for code, desc := range map[string]string{"400": "参数无效", "403": "服务身份或项目范围不符", "429": "请求过多"} {
			responses[code] = map[string]any{"description": desc, "content": map[string]any{"application/json": map[string]any{"schema": errorRef}}}
		}
	}
	if r.Method == "POST" && pathTemplate(r.Path) == "/api/v1/projects/{project_id}/alert-rules" {
		responses["503"] = map[string]any{
			"description": "业务码 1012 表示写锁繁忙且已确认规则未创建。按 Retry-After 等待后可重新提交。其他 503 不保证未写入。",
			"headers": map[string]any{"Retry-After": map[string]any{
				"description": "建议等待的秒数", "schema": map[string]any{"type": "integer", "minimum": 1},
			}},
			"content": map[string]any{"application/json": map[string]any{"schema": errorRef}},
		}
		responses["500"] = map[string]any{
			"description": "未能确认创建结果。先核对规则列表，避免重复提交。",
			"content":     map[string]any{"application/json": map[string]any{"schema": errorRef}},
		}
	}
	if r.Method == "POST" && pathTemplate(r.Path) == "/api/v1/agents/{agent_id}/plugin-data" {
		for code, description := range map[string]string{
			"400": "上报内容或编号格式无效。",
			"409": "有效回执中已有该编号，项目或内容不同。请核对原始请求。",
			"503": "检查是否带有 X-Manage-Ingest: refused。没有明确拒收标记时，先核对上报记录。",
			"500": "写入结果可能未知。请保留原编号，在有效期内重试核对。使用 ClickHouse 时检查引用列和原始行，避免主动更换编号。",
		} {
			responses[code] = map[string]any{"description": description, "content": map[string]any{"application/json": map[string]any{"schema": errorRef}}}
		}
	}
	return responses
}

// ---- 类型信息加载与 handler 定位 ----

// env 源码类型信息索引。
type env struct {
	ti    *types.Info
	funcs map[string]ast.Node // "去模块前缀的包路径.Name" / "...Outer.funcN"
	pkgs  map[string]bool     // 已加载包路径（去模块前缀），handlerDoc 前缀匹配用
}

// loadEnv 加载 parity 与 hz 生成 handler 两个包的语法与类型信息。
// 只需源码可用（CI 与本地开发均满足）；生产运行期不调用（见包注释）。
func loadEnv() (*env, error) {
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo,
	}
	pkgs, err := packages.Load(cfg,
		ModulePath+"/internal/transport/http/parity",
		ModulePath+"/gen/http/handler/...")
	if err != nil {
		return nil, err
	}
	// 跨包表达式的类型在各自包里求值：把所有已加载包的 TypesInfo 合并进
	// 同一张表，handler 体内任何表达式都能 TypeOf。
	merged := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	e := &env{funcs: map[string]ast.Node{}, pkgs: map[string]bool{}, ti: merged}
	for _, p := range pkgs {
		trimmed := strings.TrimPrefix(p.PkgPath, ModulePath+"/")
		e.pkgs[trimmed] = true
		if p.TypesInfo != nil {
			for k, v := range p.TypesInfo.Types {
				merged.Types[k] = v
			}
			for k, v := range p.TypesInfo.Defs {
				merged.Defs[k] = v
			}
			for k, v := range p.TypesInfo.Uses {
				merged.Uses[k] = v
			}
			for k, v := range p.TypesInfo.Selections {
				merged.Selections[k] = v
			}
		}
		for _, f := range p.Syntax {
			for _, decl := range f.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				// 键用去掉模块前缀的包路径，与 handlerDoc 里裁剪后的
				// handler 名对齐（两边口径必须一致，否则查不到函数）。
				key := strings.TrimPrefix(p.PkgPath, ModulePath+"/") + "." + fd.Name.Name
				e.funcs[key] = fd
				// 闭包按出现顺序编号（与编译器 Outer.funcN 命名一致）。
				n := 0
				ast.Inspect(fd, func(node ast.Node) bool {
					if fl, ok := node.(*ast.FuncLit); ok {
						n++
						e.funcs[fmt.Sprintf("%s.func%d", key, n)] = fl
					}
					return true
				})
			}
		}
	}
	if len(e.funcs) == 0 {
		return nil, fmt.Errorf("未加载到任何 handler 函数（源码路径是否正确）")
	}
	return e, nil
}

// handlerDoc 定位 handler 的 AST 节点，返回（文档注释, 函数体）。
// 找不到时返回 ("", nil)——调用方降级为通用载荷。
func (e *env) handlerDoc(handler string) (string, *ast.BlockStmt) {
	rest, ok := strings.CutPrefix(handler, ModulePath+"/")
	if !ok {
		return "", nil
	}
	// 逐个已加载包前缀匹配（包路径可能含 "."，不能按最后一个点切）。
	bestPkg := ""
	for pkg := range e.pkgs {
		if strings.HasPrefix(rest, pkg+".") && len(pkg) > len(bestPkg) {
			bestPkg = pkg
		}
	}
	if bestPkg == "" {
		return "", nil
	}
	name := rest[len(bestPkg)+1:]
	// 方法值形态：(*T).method-fm。
	if i := strings.Index(name, "(*"); i >= 0 {
		after, _, ok := strings.Cut(name[i:], ").")
		if !ok {
			return "", nil
		}
		name = strings.TrimPrefix(after, "*")
		name = strings.TrimSuffix(name, "-fm")
	}
	node, ok := e.funcs[bestPkg+"."+name]
	if !ok {
		return "", nil
	}
	return docOf(node), bodyOf(node)
}

// docOf 取函数的文档注释文本（FuncLit 没有 Doc 字段——闭包的注释挂在
// 外层语句上，不随节点走，闭包统一返回空由调用方降级）。
func docOf(node ast.Node) string {
	var doc *ast.CommentGroup
	if n, ok := node.(*ast.FuncDecl); ok {
		doc = n.Doc
	}
	if doc == nil {
		return ""
	}
	var lines []string
	for _, c := range doc.List {
		lines = append(lines, strings.TrimSpace(strings.TrimPrefix(c.Text, "//")))
	}
	return strings.Join(lines, "\n")
}

// bodyOf 取函数/闭包体。
func bodyOf(node ast.Node) *ast.BlockStmt {
	switch n := node.(type) {
	case *ast.FuncDecl:
		return n.Body
	case *ast.FuncLit:
		return n.Body
	}
	return nil
}

// ---- 请求/响应提取 ----

// bindCalleeNames 收集「把请求绑定到 struct」的调用名（hz Bind / parity bindJSON 等）。
var bindCalleeNames = map[string]bool{
	"Bind": true, "BindQuery": true, "BindAndValidate": true, "bind": true,
	"bindJSON": true, "bindOptionalJSON": true, "bindQuery": true, "bindForm": true,
}

// boundType 在函数体里找 `var x T` + `bindXxx(..., &x)` 的绑定类型。
// The second result indicates whether a JSON body is required.
func boundType(body *ast.BlockStmt, ti *types.Info) (types.Type, bool) {
	if body == nil || ti == nil {
		return nil, false
	}
	decls := map[string]ast.Expr{} // 变量名 → 类型表达式
	bound := map[string]bool{}
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.DeclStmt:
			gd, ok := n.Decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				return true
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || vs.Type == nil {
					continue
				}
				for _, ident := range vs.Names {
					decls[ident.Name] = vs.Type
				}
			}
		case *ast.CallExpr:
			callee := calleeName(n)
			if !bindCalleeNames[callee] {
				return true
			}
			for _, arg := range n.Args {
				ue, ok := arg.(*ast.UnaryExpr)
				if !ok || ue.Op != token.AND {
					continue
				}
				if ident, ok := ue.X.(*ast.Ident); ok {
					if _, exists := decls[ident.Name]; exists {
						bound[ident.Name] = callee != "bindOptionalJSON"
					}
				}
			}
		}
		return true
	})
	for name, required := range bound {
		if tv, ok := ti.Types[decls[name]]; ok && tv.Type != nil {
			return tv.Type, required
		}
	}
	return nil, false
}

// calleeName 取调用的裸名：pkg.Foo → Foo，Foo → Foo。
func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fn.Sel.Name
	case *ast.Ident:
		return fn.Name
	}
	return ""
}

// respCalleeNames 收集写 REST 信封响应的调用名。
var respCalleeNames = map[string]bool{"Success": true, "SuccessWithMessage": true, "Page": true}

// responseData 从 handler 体里的 resp.Success / resp.Page 推导 data 载荷。
func (g *generator) responseData(body *ast.BlockStmt) (any, bool) {
	if body == nil || g.env.ti == nil {
		return genericData(), false
	}
	var payload ast.Expr
	isPage := false
	ast.Inspect(body, func(node ast.Node) bool {
		if payload != nil {
			return false
		}
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !respCalleeNames[sel.Sel.Name] {
			return true
		}
		recv, ok := sel.X.(*ast.Ident)
		if !ok || recv.Name != "resp" {
			return true
		}
		switch sel.Sel.Name {
		case "Success":
			if len(call.Args) >= 2 {
				payload = call.Args[1]
			}
		case "SuccessWithMessage":
			if len(call.Args) >= 3 {
				payload = call.Args[2]
			}
		case "Page":
			if len(call.Args) >= 2 {
				payload = call.Args[1]
				isPage = true
			}
		}
		return payload == nil
	})
	if payload == nil {
		return genericData(), false
	}
	if isPage {
		return g.pageData(payload), true
	}
	return g.exprSchema(payload)
}

// pageData resp.Page → PageData 信封（list/total/page/page_size）。
func (g *generator) pageData(listExpr ast.Expr) map[string]any {
	var listSchema any = map[string]any{"type": "array", "items": genericData()}
	if tv, ok := g.env.ti.Types[listExpr]; ok && tv.Type != nil {
		if s, typed := g.typeSchema(tv.Type); typed {
			listSchema = s
		}
	}
	return map[string]any{
		"type":     "object",
		"required": []string{"list", "total", "page", "page_size"},
		"properties": map[string]any{
			"list":      listSchema,
			"total":     map[string]any{"type": "integer", "format": "int64"},
			"page":      map[string]any{"type": "integer"},
			"page_size": map[string]any{"type": "integer"},
		},
	}
}

// exprSchema 表达式 → JSON Schema；map[string]any 字面量按键逐个展开。
func (g *generator) exprSchema(expr ast.Expr) (any, bool) {
	ti := g.env.ti
	if lit, ok := expr.(*ast.CompositeLit); ok {
		if tv, ok := ti.Types[lit]; ok {
			if mt, ok := tv.Type.Underlying().(*types.Map); ok &&
				isStringType(mt.Key()) && isEmptyInterface(mt.Elem()) {
				props := map[string]any{}
				typedProps := 0
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := stringLitValue(kv.Key)
					if !ok {
						continue
					}
					sch, typed := g.typeSchema(ti.TypeOf(kv.Value))
					props[key] = sch
					if typed {
						typedProps++
					}
				}
				if len(props) == 0 {
					return genericData(), false
				}
				return map[string]any{
					"type":       "object",
					"properties": props,
				}, typedProps > 0
			}
		}
	}
	return g.typeSchema(ti.TypeOf(expr))
}

// stringLitValue 取字符串字面量的值。
func stringLitValue(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

// isEmptyInterface 判断类型是否为 interface{}。
func isEmptyInterface(t types.Type) bool {
	it, ok := t.Underlying().(*types.Interface)
	return ok && it.NumMethods() == 0
}

// isStringType 判断类型是否为 string。
func isStringType(t types.Type) bool {
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Kind() == types.String
}

// genericData 通用载荷占位（诚实降级：结构未逐字段声明）。
func genericData() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": true,
		"description":          "通用载荷：结构未在契约中逐字段声明，见 x-handler 对应实现或 IDL",
	}
}

// ---- 类型 → JSON Schema ----

// typeSchema 把 Go 类型展开为 JSON Schema；named struct 走 $ref 组件复用。
// typed=false 表示降级为通用对象（覆盖率统计用）。
func (g *generator) typeSchema(t types.Type) (any, bool) {
	if t == nil {
		return genericData(), false
	}
	t = types.Unalias(t)
	switch tt := t.(type) {
	case *types.Pointer:
		return g.typeSchema(tt.Elem())
	case *types.Basic:
		return basicSchema(tt), true
	case *types.Named:
		return g.namedSchema(tt)
	case *types.Struct:
		return g.structSchema(tt)
	case *types.Slice:
		if elem, ok := tt.Elem().Underlying().(*types.Basic); ok && elem.Kind() == types.Byte {
			return map[string]any{"type": "string", "format": "byte"}, true
		}
		item, _ := g.typeSchema(tt.Elem())
		return map[string]any{"type": "array", "items": item}, true
	case *types.Array:
		item, _ := g.typeSchema(tt.Elem())
		return map[string]any{"type": "array", "items": item}, true
	case *types.Map:
		if !isStringType(tt.Key()) {
			return genericData(), false
		}
		additional, typed := g.typeSchema(tt.Elem())
		if !typed {
			return genericData(), false
		}
		return map[string]any{"type": "object", "additionalProperties": additional}, true
	case *types.Interface:
		return genericData(), false
	default:
		return genericData(), false
	}
}

// basicSchema 基本类型映射。
func basicSchema(b *types.Basic) map[string]any {
	switch b.Kind() {
	case types.Bool:
		return map[string]any{"type": "boolean"}
	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
		types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64:
		s := map[string]any{"type": "integer"}
		if b.Kind() == types.Int64 || b.Kind() == types.Uint64 {
			s["format"] = "int64"
		}
		return s
	case types.Float32, types.Float64:
		s := map[string]any{"type": "number"}
		if b.Kind() == types.Float64 {
			s["format"] = "double"
		}
		return s
	default: // String / 其余
		return map[string]any{"type": "string"}
	}
}

// namedSchema 具名类型：time.Time 特判；struct 走组件 $ref；其余按底层类型展开。
func (g *generator) namedSchema(n *types.Named) (any, bool) {
	obj := n.Obj()
	if obj.Pkg() != nil && obj.Pkg().Name() == "time" && obj.Name() == "Time" {
		return map[string]any{"type": "string", "format": "date-time"}, true
	}
	switch underlying := n.Underlying().(type) {
	case *types.Struct:
		name := componentName(n)
		if _, done := g.components[name]; !done {
			// 先占位再填充：自引用类型在此期间拿到 $ref，不会无限递归。
			g.components[name] = map[string]any{}
			schema, _ := g.structSchema(underlying)
			g.components[name] = schema
		}
		return map[string]any{"$ref": "#/components/schemas/" + name}, true
	case *types.Basic:
		return basicSchema(underlying), true
	case *types.Interface:
		return genericData(), false
	case *types.Slice, *types.Array, *types.Map, *types.Pointer:
		return g.typeSchema(underlying)
	default:
		return genericData(), false
	}
}

// structSchema 结构体字段（json tag 驱动；内嵌字段无 tag 时按 Go 语义拍平一层）。
func (g *generator) structSchema(st *types.Struct) (any, bool) {
	props := map[string]any{}
	required := []string{}
	typedAny := false
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		if !field.Exported() {
			continue
		}
		tag := st.Tag(i)
		name, opts := parseJSONTag(tag)
		if name == "-" {
			continue
		}
		// 内嵌且无显式 tag：拍平其字段（encoding/json 同语义，一层即可）。
		if name == "" && field.Anonymous() {
			if inner, ok := field.Type().Underlying().(*types.Struct); ok {
				flat, flatTyped := g.structSchema(inner)
				if fm, ok := flat.(map[string]any); ok {
					if fp, ok := fm["properties"].(map[string]any); ok {
						for k, v := range fp {
							props[k] = v
						}
					}
					if fr, ok := fm["required"].([]string); ok {
						required = append(required, fr...)
					}
					typedAny = typedAny || flatTyped
				}
				continue
			}
		}
		if name == "" {
			name = field.Name()
		}
		schema, typed := g.typeSchema(field.Type())
		// RawMessage embeds JSON verbatim. Only advertise an outer shape
		// when the handler explicitly enforces it. Keep extension keys open.
		// Go may define json.RawMessage as an alias of jsontext.Value.
		// Check the underlying slice, not a particular package's type name.
		if raw, ok := field.Type().Underlying().(*types.Slice); ok && types.Identical(raw.Elem(), types.Typ[types.Byte]) {
			switch lookupStructTag(tag, "openapi") {
			case "array":
				schema, typed = map[string]any{"type": "array", "items": map[string]any{}}, true
			case "object":
				schema, typed = map[string]any{"type": "object", "additionalProperties": true}, true
			}
		}
		// A required JSON key can have a null value when the underlying
		// sample set is empty. Only opt in pointer fields with a concrete type.
		if _, ptr := field.Type().(*types.Pointer); ptr && lookupStructTag(tag, "openapi") == "nullable" {
			if scalar, ok := schema.(map[string]any); ok && scalar["type"] != nil {
				scalar["nullable"] = true
			}
		}
		props[name] = schema
		typedAny = typedAny || typed
		// 有 json tag 且未标 omitempty → 必填。
		if hasJSONTag(tag) && !opts.omitempty {
			required = append(required, name)
		}
	}
	if len(props) == 0 {
		return genericData(), false
	}
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		out["required"] = required
	}
	return out, typedAny
}

// componentName 具名类型 → 组件名（模块内路径去前缀、"/"→"."，全局唯一稳定）。
func componentName(n *types.Named) string {
	obj := n.Obj()
	if obj.Pkg() == nil {
		return obj.Name()
	}
	full := obj.Pkg().Path() + "." + obj.Name()
	full = strings.TrimPrefix(full, ModulePath+"/")
	return strings.ReplaceAll(full, "/", ".")
}

// parseJSONTag 解析 json tag："name,omitempty"。
func parseJSONTag(tag string) (name string, opts struct{ omitempty bool }) {
	raw := lookupStructTag(tag, "json")
	if raw == "" {
		return "", opts
	}
	parts := strings.Split(raw, ",")
	name = parts[0]
	for _, p := range parts[1:] {
		if p == "omitempty" {
			opts.omitempty = true
		}
	}
	return name, opts
}

// hasJSONTag 判断 struct 是否带 json tag（决定 required 语义）。
func hasJSONTag(tag string) bool {
	return lookupStructTag(tag, "json") != ""
}

// lookupStructTag 从 `key:"value"` 风格 tag 串里取指定 key 的值
// （手写解析，语义与 reflect.StructTag.Get 一致）。
func lookupStructTag(tag, key string) string {
	for tag != "" {
		i := 0
		for i < len(tag) && tag[i] == ' ' {
			i++
		}
		tag = tag[i:]
		if tag == "" {
			break
		}
		i = 0
		for i < len(tag) && tag[i] > ' ' && tag[i] != ':' && tag[i] != '"' && tag[i] != 0x7f {
			i++
		}
		if i == 0 || i+1 >= len(tag) || tag[i] != ':' || tag[i+1] != '"' {
			break
		}
		name := tag[:i]
		tag = tag[i+1:]
		i = 1
		for i < len(tag) && tag[i] != '"' {
			if tag[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(tag) {
			break
		}
		value := tag[1:i]
		tag = tag[i+1:]
		if name == key {
			return value
		}
	}
	return ""
}

// ---- 路径与参数 ----

// pathTemplate Hertz 路径 → OpenAPI 路径模板（:param / *param → {param}）。
func pathTemplate(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if strings.HasPrefix(s, ":") || strings.HasPrefix(s, "*") {
			segs[i] = "{" + s[1:] + "}"
		}
	}
	return strings.Join(segs, "/")
}

// pathParams 路径模板参数（恒为 string，必填）。
func pathParams(p string) []any {
	var out []any
	for _, seg := range strings.Split(p, "/") {
		if !strings.HasPrefix(seg, ":") && !strings.HasPrefix(seg, "*") {
			continue
		}
		out = append(out, map[string]any{
			"name":     seg[1:],
			"in":       "path",
			"required": true,
			"schema":   map[string]any{"type": "string"},
		})
	}
	return out
}

// queryParams 从 GET 绑定类型推导 query 参数（query > form > json > 字段名；
// 全部标为可选——缺省值语义在 handler 内，契约不臆断必填）。
func (g *generator) queryParams(t types.Type) []any {
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return nil
	}
	var out []any
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		// 路径 ID 已由 pathParams 生成，不能再伪造成可选 query 参数。
		if !field.Exported() || lookupStructTag(st.Tag(i), "path") != "" {
			continue
		}
		name := ""
		for _, key := range []string{"query", "form", "json"} {
			if v := lookupStructTag(st.Tag(i), key); v != "" && !strings.HasPrefix(v, "-") {
				name = strings.Split(v, ",")[0]
				break
			}
		}
		if name == "" {
			name = field.Name()
		}
		schema, _ := g.typeSchema(field.Type())
		out = append(out, map[string]any{
			"name":     name,
			"in":       "query",
			"required": strings.HasSuffix(lookupStructTag(st.Tag(i), "query"), ",required"),
			"schema":   schema,
		})
	}
	return out
}

// operationID 唯一操作 ID：method + 路径 slug。
func operationID(method, p string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// docSummary 文档首行 → summary（跳过 @router 等注解行，去结尾句号）。
func docSummary(doc string) string {
	for _, line := range strings.Split(doc, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "@") {
			continue
		}
		line = strings.TrimSuffix(line, "。")
		line = strings.TrimSuffix(line, ".")
		return strings.TrimSpace(line)
	}
	return ""
}

// docDescription 文档首段（到空行为止）→ description；与 summary 相同则省略。
func docDescription(doc string) string {
	if doc == "" {
		return ""
	}
	var para []string
	for _, line := range strings.Split(doc, "\n") {
		if strings.TrimSpace(line) == "" {
			break
		}
		if strings.HasPrefix(strings.TrimSpace(line), "@") {
			continue
		}
		para = append(para, line)
	}
	desc := strings.TrimSpace(strings.Join(para, "\n"))
	if desc == "" || desc == docSummary(doc) {
		return ""
	}
	return desc
}
