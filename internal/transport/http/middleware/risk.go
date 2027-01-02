// risk.go 端点风险级别判定（issue #17 抽出为单一真相源）。
//
// 原实现内嵌在 routeinv.classify（清单侧），但服务账号 scope 校验
// （X-API-Key 中间件）需要同一套规则：清单标注与鉴权放行必须逐字一致，
// 否则「清单说 read、中间件却按 admin 放行」这类漂移无从发现。
// routeinv.riskFor 现委托本文件，两边不再各写一份。
package middleware

import "strings"

// 风险级别取值（与 routeinv 清单 Risk* 同值）。
const (
	RiskRead  = "read"  // 只读
	RiskWrite = "write" // 数据变更
	RiskAdmin = "admin" // 权限/身份/生命周期变更
)

// adminPathPrefixes 写操作升级为 admin 风险的控制台权限/身份/生命周期面。
var adminPathPrefixes = []string{
	"/api/v1/auth",
	"/api/v1/users",
	"/api/v1/permissions",
	"/api/v1/agent-register-tokens",
	"/api/v1/agents/register",
	// 服务账号（API Key）签发/吊销/轮换：机器凭据的生命周期面（issue #17）。
	"/api/v1/service-accounts",
	// 事件订阅（Webhook 出口配置）：写 hook 到外部 URL 等同数据出口（issue #18）。
	"/api/v1/event-subscriptions",
	// Channel binding changes where project data may leave the control plane.
	"/api/v1/alert-channels",
}

// adminPathExact 精确匹配的高风险生命周期端点。
var adminPathExact = []string{
	"/api/v1/agents/:agent_id/status",
	"/api/v1/agents/:agent_id/assignment",
	"/api/v1/agents/:agent_id/cert-renew",
	"/api/v1/agents/:agent_id/kick",
	"/api/v1/agents/:agent_id/revoke-token",
	"/api/v1/agents/:agent_id/revoke-certificate",
	"/api/v1/agent-ca/agents/:agent_id/cert-renew",
	"/api/v1/relay/nodes/:id/certificate/issue",
	"/api/v1/relay/nodes/:id/certificate/renew",
	"/api/v1/relay/nodes/:id/certificate/revoke",
	"/api/v1/projects/:project_id/relay/acl",
	"/api/v1/relay/acl/:id",
	"/api/v1/projects/:project_id/relay/ingress",
	"/api/v1/projects/:project_id/alert-duty",
	"/api/v1/projects/:project_id/duty-weekly/review",
	"/api/v1/projects/:project_id/alert-silences",
	"/api/v1/projects/:project_id/alert-silences/:silence_id",
}

// Workflow writes are interactive. A service account id is not a user id
// and must never be persisted as an approval grantor or schedule owner.
func workflowPath(path string) bool {
	const prefix = "/api/v1/projects/"
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	_, rest, ok := strings.Cut(strings.TrimPrefix(path, prefix), "/")
	return ok && (strings.HasPrefix(rest, "job-") || strings.HasPrefix(rest, "patch-") || strings.HasPrefix(rest, "remediation/"))
}

// RiskLevel 端点风险级别：GET/HEAD 只读；权限/身份/生命周期写操作为 admin，
// 其余写为 write（与 docs/routes.json 的 risk 字段同源同值）。
func RiskLevel(method, path string) string {
	if method == "GET" || method == "HEAD" {
		return RiskRead
	}
	if workflowPath(path) {
		return RiskAdmin
	}
	for _, p := range adminPathExact {
		if path == p {
			return RiskAdmin
		}
	}
	for _, p := range adminPathPrefixes {
		if path == p || strings.HasPrefix(path, p+"/") {
			return RiskAdmin
		}
	}
	return RiskWrite
}
