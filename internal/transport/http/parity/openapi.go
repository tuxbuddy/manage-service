// openapi.go 对外发布机读 API 契约（issue #16）。
//
// GET /api/v1/openapi.json —— OpenAPI 3.0.3 契约原文（入库文件 go:embed
// 直出，与 docs/openapi.json 同一字节，消费方按 tag pin 版本做契约对账）；
// GET /api/v1/openapi/docs  —— 无外部依赖的自包含文档页（fetch 上述 JSON
// 渲染端点清单，离线可开）。
//
// 两个端点对 RequireAuth 豁免（公开契约，见 bootstrap skip 与 routeinv
// authFor 同一规则）；契约本身不含任何凭据或内部地址。
package parity

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"sync"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/tuxbuddy/manage-service/docs"
)

// RegisterOpenAPI 注册契约发布端点（仅主监听器）。
func RegisterOpenAPI(h *server.Hertz) {
	h.GET("/api/v1/openapi.json", OpenAPIJSON)
	h.GET("/api/v1/openapi/docs", OpenAPIDocs)
}

// OpenAPIJSON 直出入库的 OpenAPI 契约。
func OpenAPIJSON(ctx context.Context, c *app.RequestContext) {
	c.SetContentType("application/json; charset=utf-8")
	c.Header("Cache-Control", "public, max-age=300")
	c.SetStatusCode(consts.StatusOK)
	c.Response.SetBody(docs.OpenAPIJSON())
}

// OpenAPIDocs 返回自包含的契约浏览页：不引 CDN、不依赖前端构建，
// 纯内联 HTML/JS 渲染端点清单（消费方在隔离网络里也能打开）。
func OpenAPIDocs(ctx context.Context, c *app.RequestContext) {
	c.SetContentType("text/html; charset=utf-8")
	c.SetStatusCode(consts.StatusOK)
	c.Response.SetBodyString(openapiDocsHTML)
}

// docsScript 文档页内联脚本 CSP 哈希的一次性计算载体（issue #73）。
var docsScript struct {
	sync.Once
	hash string
}

// OpenAPIDocsScriptHash 返回文档页内联 <script> 正文的 CSP 哈希
// （`sha256-<base64>`，不带引号）——全局 script-src 'self' 不含
// unsafe-inline，自渲染的静态文档页靠该哈希放行。
//
// 运行时从 openapiDocsHTML 提取 script 正文计算：页面改了哈希自动跟上，
// 不存在手写漂移。浏览器对内联脚本按原始字节算哈希；该段无 HTML 实体、
// 无 </script> 序列，两侧字节一致。
func OpenAPIDocsScriptHash() string {
	docsScript.Do(func() {
		const openTag, closeTag = "<script>", "</script>"
		start := strings.Index(openapiDocsHTML, openTag)
		end := strings.Index(openapiDocsHTML, closeTag)
		if start < 0 || end < 0 || end <= start+len(openTag) {
			return
		}
		body := openapiDocsHTML[start+len(openTag) : end]
		sum := sha256.Sum256([]byte(body))
		docsScript.hash = "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
	})
	return docsScript.hash
}

// openapiDocsHTML 契约浏览页模板（占位极少，内容全部来自 /openapi.json）。
const openapiDocsHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>manage-service API 契约</title>
<style>
  body{font-family:ui-sans-serif,system-ui,"PingFang SC","Microsoft YaHei",sans-serif;margin:0;background:#f6f7f9;color:#1f2328}
  header{background:#1f2328;color:#fff;padding:16px 24px}
  header h1{margin:0;font-size:18px}
  header a{color:#8ab4ff;margin-left:12px;font-size:13px}
  main{max-width:1100px;margin:0 auto;padding:16px 24px}
  .meta{font-size:13px;color:#57606a;margin-bottom:12px;white-space:pre-wrap}
  .tag{font-weight:600;margin:24px 0 8px;font-size:15px;border-left:4px solid #0969da;padding-left:8px}
  table{width:100%;border-collapse:collapse;background:#fff;font-size:13px;border:1px solid #d0d7de}
  th,td{text-align:left;padding:6px 10px;border-bottom:1px solid #eaeef2;vertical-align:top}
  th{background:#f6f8fa}
  .m{display:inline-block;min-width:52px;text-align:center;border-radius:4px;padding:1px 6px;font-weight:700;font-size:11px;color:#fff}
  .get{background:#1a7f37}.post{background:#0969da}.put{background:#9a6700}
  .delete{background:#cf222e}.patch{background:#8250df}.other{background:#57606a}
  code{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:12px}
  .sum{color:#57606a}
  input{width:100%;padding:8px 12px;font-size:14px;box-sizing:border-box;border:1px solid #d0d7de;border-radius:6px;margin-bottom:12px}
  .sec{color:#9a6700;font-size:11px}
</style>
</head>
<body>
<header>
  <h1>manage-service API 契约 <span id="ver"></span>
    <a href="/api/v1/openapi.json">raw openapi.json</a>
    <a href="/version">service version</a>
  </h1>
</header>
<main>
  <div class="meta" id="meta">加载中…</div>
  <input id="q" placeholder="过滤：路径 / 方法 / 摘要…">
  <div id="list"></div>
</main>
<script>
fetch('/api/v1/openapi.json').then(r=>r.json()).then(spec=>{
  document.getElementById('ver').textContent='v'+(spec.info&&spec.info.version||'?');
  document.getElementById('meta').textContent=(spec.info&&spec.info.description)||'';
  const rows=[];
  const paths=spec.paths||{};
  for(const p of Object.keys(paths).sort()){
    for(const m of Object.keys(paths[p])){
      if(!['get','post','put','patch','delete','head','options'].includes(m))continue;
      const op=paths[p][m];
      const sec=(op.security||[]).length?((op.security[0][Object.keys(op.security[0])[0]]||[]).length||Object.keys(op.security[0])[0]):'public';
      rows.push({m:m.toUpperCase(),p:p,sum:op.summary||'',tag:(op.tags||['-'])[0],sec:sec});
    }
  }
  const render=f=>{
    const byTag={};
    for(const r of rows){
      const hay=(r.m+' '+r.p+' '+r.sum).toLowerCase();
      if(f && !hay.includes(f))continue;
      (byTag[r.tag]=byTag[r.tag]||[]).push(r);
    }
    let html='';
    for(const tag of Object.keys(byTag).sort()){
      html+='<div class="tag">'+tag+' <span class="sum">('+byTag[tag].length+')</span></div>';
      html+='<table><tr><th style="width:70px">方法</th><th style="width:44%">路径</th><th>摘要</th><th style="width:90px">鉴权</th></tr>';
      for(const r of byTag[tag]){
        const cls=['GET','POST','PUT','PATCH','DELETE'].includes(r.m)?r.m.toLowerCase():'other';
        html+='<tr><td><span class="m '+cls+'">'+r.m+'</span></td><td><code>'+r.p+'</code></td><td class="sum">'+r.sum+'</td><td class="sec">'+r.sec+'</td></tr>';
      }
      html+='</table>';
    }
    document.getElementById('list').innerHTML=html||'<p>无匹配端点</p>';
  };
  render('');
  document.getElementById('q').addEventListener('input',e=>render(e.target.value.trim().toLowerCase()));
}).catch(e=>{document.getElementById('meta').textContent='加载契约失败：'+e;});
</script>
</body>
</html>
`
