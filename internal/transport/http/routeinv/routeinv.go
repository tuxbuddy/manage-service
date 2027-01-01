// Package routeinv 采集控制面全量 HTTP 路由清单（issue #13）。
//
// 单一真相源：清单不是手写维护的，而是构造一个不监听端口的 Hertz 实例、
// 调用与生产完全相同的注册函数（cmd/server/bootstrap.RegisterMainRoutes /
// RegisterAgentRoutes），再走 Hertz 路由树导出 (method, path, handler)，
// 由 handler 所在包推导来源（idl / parity / legacy-mirror / infra）与契约状态。
//
// 漂移检测：internal/transport/http/routeinv 的测试用本包重新生成清单，
// 与入库的 docs/routes.json 逐字节比对，不一致即判红（CI go test ./... 即覆盖）。
// 更新清单：go test ./internal/transport/http/routeinv -run TestRoutesInventory -update。
package routeinv

import (
	"fmt"
	"sort"
	"strings"

	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/cmd/server/bootstrap"
)

// 清单来源取值：路由 handler 的代码住处。
const (
	SourceIDL          = "idl"           // hz 从 idl/*.proto 生成（gen/http）
	SourceParity       = "parity"        // parity 层手写（internal/transport/http/parity）
	SourceLegacyMirror = "legacy-mirror" // 旧系统镜像：仓库文件面 /repo/*（mirror 包）
	SourceInfra        = "infra"         // 框架/运维探针（oekit health、Prometheus 指标）
)

// 契约状态取值：该路由受什么契约保护。
const (
	ContractIDL          = "idl"           // idl/*.proto 定义 + hz 生成，编译期契约
	ContractManual       = "manual"        // 手写 handler，契约只存在于代码——IDL 迁移缺口
	ContractLegacyMirror = "legacy-mirror" // 旧系统契约镜像，按旧契约演进（不迁 IDL）
	ContractInfra        = "infra"         // 框架探针，无业务契约
)

// 鉴权取值：与 bootstrap 中间件规则逐字对齐（见 authFor）。
const (
	AuthPublic         = "public"          // 无需凭据（探活/登录/公开文件面）
	AuthServiceAccount = "service-account" // 仅 X-API-Key 服务身份
	AuthUser           = "user"            // 控制台 Bearer JWT 或 Cookie 会话
	AuthAgentToken     = "agent-token"     // agent 令牌（X-Agent-Token / 一次性注册令牌）
	AuthTokenNode      = "node-token"      // repository-node 节点令牌（handler 内校验）
	AuthTokenInbound   = "inbound-token"   // 外部告警入站共享令牌（handler 内校验，issue #38）
	AuthTokenArk       = "ark-token"       // Ark 鉴权专用服务凭据
	AuthTokenMetrics   = "metrics-token"   // /metrics 抓取令牌（METRICS_TOKEN，issue #66）
	AuthPeer           = "peer-hmac"       // 副本间 peerfs HMAC 签名（issue #180）
)

// 风险级别取值。
const (
	RiskRead  = "read"  // 只读
	RiskWrite = "write" // 数据变更
	RiskAdmin = "admin" // 权限/身份/生命周期变更
)

// Route 清单中的一条路由。
type Route struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	// Domain 业务域（ai/ops/metric/instance/...），按路径规则表推导，未知即判红。
	Domain string `json:"domain"`
	// Source handler 代码来源包。
	Source string `json:"source"`
	// Contract 契约状态（idl / manual / legacy-mirror / infra）。
	Contract string `json:"contract"`
	// Auth 鉴权要求（与中间件实际行为一致）。
	Auth string `json:"auth"`
	// Risk 风险级别（read / write / admin）。
	Risk string `json:"risk"`
	// Listeners 该路由挂载的监听器：main（控制台+agent 共用）/ agent（专用）。
	Listeners []string `json:"listeners"`
	// Handler 运行时函数名（来源推导依据，便于人工核对与漂移定位）。
	Handler string `json:"handler"`
}

// Summary 清单统计（docs/PARITY.md 的摘要表由它生成）。
type Summary struct {
	Total      int            `json:"total"`
	BySource   map[string]int `json:"by_source"`
	ByContract map[string]int `json:"by_contract"`
	ByDomain   map[string]int `json:"by_domain"`
	ByAuth     map[string]int `json:"by_auth"`
	ByRisk     map[string]int `json:"by_risk"`
}

// Inventory 机器可读的全量路由清单。
type Inventory struct {
	Summary Summary `json:"summary"`
	Routes  []Route `json:"routes"`
}

// Collect 构造不监听端口的 Hertz 实例、按生产顺序注册全部路由并导出清单。
// 注册期不触达数据库/网络（MainRouteDeps 只被闭包捕获），因此无需任何环境。
func Collect() (*Inventory, error) {
	mainH := server.New()
	bootstrap.RegisterMainRoutes(mainH, bootstrap.MainRouteDeps{
		PublishRoot:     "/nonexistent-routeinv",
		MaxPackageBytes: 1 << 20,
	})
	agentH := server.New()
	bootstrap.RegisterAgentRoutes(agentH, nil)

	byKey := map[string]*Route{}
	order := []string{}
	add := func(listener string, info routeEntry) error {
		r, err := classify(listener, info)
		if err != nil {
			return err
		}
		key := r.Method + " " + r.Path
		if old, ok := byKey[key]; ok {
			// 同一 (method, path) 双监听器挂载：合并 listeners，契约属性必须一致。
			// handler 名允许同包内的导出包装差异（如 parity 的 PullAgentOpsTasks
			// 包装 pullAgentOpsTasks，agent 监听器用导出名、主监听器用实现名）。
			if old.Source != r.Source || old.Auth != r.Auth || old.Domain != r.Domain ||
				old.Contract != r.Contract || old.Risk != r.Risk {
				return fmt.Errorf("route %s 属性在两个监听器间不一致: main=%+v agent=%+v",
					key, *old, r)
			}
			if old.Handler != r.Handler && handlerPkg(old.Handler) != handlerPkg(r.Handler) {
				return fmt.Errorf("route %s 的 handler 跨包不一致: main=%s agent=%s",
					key, old.Handler, r.Handler)
			}
			old.Listeners = appendUnique(old.Listeners, r.Listeners...)
			return nil
		}
		byKey[key] = r
		order = append(order, key)
		return nil
	}
	for _, info := range walk(mainH) {
		if err := add("main", info); err != nil {
			return nil, err
		}
	}
	for _, info := range walk(agentH) {
		if err := add("agent", info); err != nil {
			return nil, err
		}
	}

	routes := make([]Route, 0, len(order))
	for _, key := range order {
		routes = append(routes, *byKey[key])
	}
	// 稳定排序：路径 → 方法，保证清单可复现、diff 可读。
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path != routes[j].Path {
			return routes[i].Path < routes[j].Path
		}
		return routes[i].Method < routes[j].Method
	})
	inv := &Inventory{Summary: summarize(routes), Routes: routes}
	return inv, nil
}

// routeEntry Hertz 路由树导出的原始条目。
type routeEntry struct {
	Method  string
	Path    string
	Handler string
}

// walk 导出一个 Hertz 实例上注册的全部路由（只读遍历路由树，不发请求）。
func walk(h *server.Hertz) []routeEntry {
	infos := h.Routes()
	out := make([]routeEntry, 0, len(infos))
	for _, ri := range infos {
		out = append(out, routeEntry{Method: ri.Method, Path: ri.Path, Handler: ri.Handler})
	}
	return out
}

func appendUnique(dst []string, add ...string) []string {
	for _, v := range add {
		exists := false
		for _, old := range dst {
			if old == v {
				exists = true
				break
			}
		}
		if !exists {
			dst = append(dst, v)
		}
	}
	return dst
}

// classify 由原始条目推导完整清单条目；任何无法归类的情况返回 error（判红）。
func classify(listener string, e routeEntry) (*Route, error) {
	source, err := sourceOf(e.Handler)
	if err != nil {
		return nil, err
	}
	domain, err := domainOf(e.Path, e.Handler, source)
	if err != nil {
		return nil, fmt.Errorf("route %s %s: %w", e.Method, e.Path, err)
	}
	return &Route{
		Method:    e.Method,
		Path:      e.Path,
		Domain:    domain,
		Source:    source,
		Contract:  contractOf(source),
		Auth:      authFor(e.Method, e.Path),
		Risk:      riskFor(e.Method, e.Path),
		Listeners: []string{listener},
		Handler:   e.Handler,
	}, nil
}

// handlerPkg 取 handler 函数名的包路径部分（最后一个 "/" 之后、第一个 "." 之前），
// 用于判断两个监听器注册的是否为同一包内的实现/包装。
func handlerPkg(handler string) string {
	i := strings.LastIndex(handler, "/")
	if i < 0 {
		return handler
	}
	rest := handler[i+1:]
	j := strings.Index(rest, ".")
	if j < 0 {
		return rest
	}
	return handler[:i+1+j]
}

// sourceOf 按 handler 运行时函数名（含包路径）推导代码来源。
// 新增来源包时必须在此登记，否则清单测试判红（防止来源静默丢失）。
func sourceOf(handler string) (string, error) {
	switch {
	case strings.Contains(handler, "/gen/http/"):
		return SourceIDL, nil
	case strings.Contains(handler, "/internal/transport/http/parity."):
		return SourceParity, nil
	case strings.Contains(handler, "/internal/transport/http/mirror."):
		return SourceLegacyMirror, nil
	case strings.Contains(handler, "/internal/transport/http/ops."):
		return SourceInfra, nil
	case strings.Contains(handler, "/oekit/hertz/health."),
		strings.Contains(handler, "/oekit/hertz/metrics."),
		strings.Contains(handler, "/oekit/hertz/versionh."):
		return SourceInfra, nil
	default:
		return "", fmt.Errorf("handler %q 无法归类来源：请在 routeinv.sourceOf 登记该包", handler)
	}
}

// contractOf 来源 → 契约状态。
func contractOf(source string) string {
	switch source {
	case SourceIDL:
		return ContractIDL
	case SourceParity:
		return ContractManual
	case SourceLegacyMirror:
		return ContractLegacyMirror
	default:
		return ContractInfra
	}
}
