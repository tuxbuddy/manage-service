// cors.go CORS 中间件装配（issue #28）。
//
// 此前 CORSAllowOrigins 只在 conf 定义、bootstrap 里被无条件回落成 ["*"]
// （空配置 = 放行任意 Origin 的静默通配），配置项对运维是误导性旋钮。
// 现在的口径：
//   - 空白名单：不装配中间件 —— 任何跨域请求都拿不到 Access-Control-Allow-*
//     头，浏览器侧明确拒绝（issue #28 判据 1「空值时明确拒绝跨域而非静默放行」）；
//   - 显式白名单：按列表渲染 Access-Control-Allow-Origin，未命中 Origin 由
//     hertz-contrib/cors 拒绝（403），预检与实际请求走同一份配置（判据 2）；
//   - 生产模式（SERVER_MODE=release）对「空白单」与「通配 *」都打显式启动告警
//     （判据 3），不再存在无声的危险缺省。
package middleware

import (
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/hertz-contrib/cors"
)

// CORSConfig 是 CORS 中间件的装配输入。
type CORSConfig struct {
	// AllowOrigins 显式 Origin 白名单（env CORS_ALLOW_ORIGINS，CSV 拆分）。
	// 空 = 不装配中间件（跨域明确拒绝）。
	AllowOrigins []string
	// Release 生产模式（SERVER_MODE=release）：为危险缺省生成启动告警。
	Release bool
}

// CORSReport 是装配结果：bootstrap 据此打启动告警，测试断言语义。
type CORSReport struct {
	// Enabled 报告是否装配了中间件（空清单 = false）。
	Enabled bool
	// Wildcard 报告白名单含 "*"（放行任意 Origin，生产危险）。
	Wildcard bool
	// Warnings 是生产模式下的显式告警（非生产为空）。
	Warnings []string
}

// defaultCORSMethods / defaultCORSHeaders 是跨域预检放行的缺省面：
// 控制面写方法全集 + cookie 模式（issue #3）双提交所需的 X-CSRF-Token。
var (
	defaultCORSMethods = []string{"GET", "POST", "PUT", "DELETE", "OPTIONS", "PATCH"}
	defaultCORSHeaders = []string{"Origin", "Content-Type", "Authorization", "X-Requested-With", "X-CSRF-Token"}
)

// NewCORS 按配置构造 CORS 中间件。未启用时 handler 为 nil（调用方不注册，
// 行为与「从未有 CORS 中间件」逐字节一致）；白名单形态非法时返回 error，
// 由启动路径 fail-fast（hertz-contrib 的 panic 文案对运维不友好，这里收敛）。
func NewCORS(cfg CORSConfig) (app.HandlerFunc, CORSReport, error) {
	origins := make([]string, 0, len(cfg.AllowOrigins))
	for _, origin := range cfg.AllowOrigins {
		if trimmed := strings.TrimSpace(origin); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	report := CORSReport{}
	if len(origins) == 0 {
		if cfg.Release {
			report.Warnings = append(report.Warnings,
				"CORS_ALLOW_ORIGINS is empty; CORS middleware is disabled — cross-origin browser "+
					"requests are denied (no Access-Control-Allow-Origin header). Set an explicit "+
					"origin whitelist if the console is consumed cross-origin")
		}
		return nil, report, nil
	}
	report.Enabled = true
	for _, origin := range origins {
		if origin == "*" {
			report.Wildcard = true
			break
		}
	}
	if report.Wildcard && cfg.Release {
		report.Warnings = append(report.Warnings,
			`CORS_ALLOW_ORIGINS contains "*"; every Origin is allowed (open CORS) — `+
				"restrict to an explicit origin whitelist in production")
	}
	corsCfg := cors.Config{
		AllowOrigins: origins,
		AllowMethods: defaultCORSMethods,
		// X-CSRF-Token：cookie 模式（issue #3）跨域访问时预检需放行双提交头；
		// 同源（BFF）部署不经过 CORS，该放行无副作用。
		AllowHeaders: defaultCORSHeaders,
		// Content-Length / Content-Type 之外不暴露自定义头（最小可见面）。
		ExposeHeaders: []string{"Content-Length", "Content-Type"},
		// 凭据缺省关闭：cookie 会话按同源 BFF 部署，跨域带凭据（Cookie）
		// 必须显式评估后另行开启——与通配 Origin 组合等价于开放 CSRF 面。
		AllowCredentials: false,
		MaxAge:           24 * time.Hour,
	}
	if err := corsCfg.Validate(); err != nil {
		return nil, CORSReport{}, err
	}
	return cors.New(corsCfg), report, nil
}
