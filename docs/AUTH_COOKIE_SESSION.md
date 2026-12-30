# 控制台 Cookie 会话：HttpOnly Cookie + CSRF 双提交

> 对应 issue #3（P1 security）与 manage-frontend#3 的后端配套。前端侧设计文档：
> manage-frontend `docs/auth-cookie-migration.md`；前端已就位的双模式客户端：
> `src/manage/auth.ts`（会话策略）、`src/manage/api/client.ts`（请求封装）。
> 默认（storage 模式）行为零变化，本文描述的是 `AUTH_COOKIE_ENABLED=true` 后
> 服务端新增的能力与灰度/回滚步骤。

## 1. 能力概览

启用后登录链路变为：

```
浏览器                     manage-service
  │  POST /api/v1/auth/login     │
  │─────────────────────────────>│ 校验账号密码（防爆破/密码升级逻辑不变）
  │  Set-Cookie: manage_session=…; HttpOnly; Secure(auto); SameSite=Lax; Path=/; Max-Age=43200
  │  Set-Cookie: csrf_token=…; Secure(auto); SameSite=Lax; Path=/ （非 HttpOnly，供双提交）
  │<─────────────────────────────│ 响应体仍为 { token, user }（迁移期双模式并存）
  │  后续请求自动携带会话 Cookie（credentials: 'include'）
  │  写请求附加 X-CSRF-Token: <csrf_token Cookie 值>（双提交校验）
```

| 项 | 取值 | 说明 |
|---|---|---|
| 会话 Cookie 名 | `manage_session` | 值为服务端**不透明会话 ID**（非 JWT 明文，256 位熵 URL-safe Base64），会话记录存数据库 `user_sessions`（多副本共享） |
| HttpOnly | 必须 | 令牌/会话对 JS 不可读 |
| Secure | auto（缺省） | 跟随请求 scheme：TLS 直连或反代附加 `X-Forwarded-Proto: https` 均视为 HTTPS；可配置 `always` / `never` |
| SameSite | Lax（缺省，可 strict/none） | 阻断跨站自动携带 |
| 空闲超时 | 30 分钟滑动（可配） | 最近活跃后超时即服务端吊销；活跃请求自动滑动续期 |
| 绝对过期 | 12 小时（可配） | 自登录起算，到点即吊销；同时是会话 Cookie 的浏览器侧 Max-Age |
| CSRF | `csrf_token` Cookie（非 HttpOnly）+ `X-CSRF-Token` 回显 | 双提交校验（常量时间比对），且与会话存储的令牌一致——登出/吊销后旧令牌立即失效 |

## 2. 接口契约

| 接口 | 行为 |
|---|---|
| `POST /api/v1/auth/login` | 校验成功后 `Set-Cookie` 会话 + `csrf_token`；**响应体仍返回 `{ token, user }`**（迁移期兼容，前端按模式取用；未开启时与现状完全一致） |
| `POST /api/v1/auth/logout` | 吊销服务端会话，`Set-Cookie` 过期两条 Cookie（`max-age=0`）；**幂等**——未登录/无会话也返回成功，前端无需区分。路径在 RequireAuth 豁免列表内，且不做 CSRF 校验（登出无危险副作用，SameSite=Lax 已阻断跨站写携带，避免「清不掉 Cookie」的死路） |
| `GET /api/v1/auth/me` | 已有接口；cookie 模式下作为「会话恢复」入口，401 表示未登录（空闲/绝对过期或被吊销） |
| 全部受保护接口 | `Authorization: Bearer` 优先（storage 客户端不变）；无 Bearer 头时接受会话 Cookie（仅 `AUTH_COOKIE_ENABLED=true`）。**写方法**（POST/PUT/DELETE/PATCH）额外校验 CSRF 双提交，失败 403；GET/HEAD/OPTIONS 不校验 |
| 会话存储 | 数据库 `user_sessions`（多副本共享）：可吊销（登出/禁用/back-channel 即时删行）、空闲超时滑动续期、绝对过期。记录登录来源与 OIDC `iss/sub/sid/jti`，支持按 sid 精确吊销 OIDC 会话；会话签发/写入失败时登录 fail-closed |

**迁移期兼容保证**：

- 登录响应体始终带 `token`，storage 模式前端（默认）与脚本/自动化调用零变化；
- Bearer 头鉴权优先级最高（同一请求同时带 Bearer 与会话 Cookie 时以 Bearer 为准）；
- agent 接入端点（`/api/v1/agents/*`）、健康检查、仓库文件面（`/repo/*`）
  均不走会话 Cookie 鉴权，不受影响。

## 3. 配置项

YAML（`auth.cookie`）与环境变量（优先）二选一或叠加：

| env | yaml | 缺省 | 说明 |
|---|---|---|---|
| `AUTH_COOKIE_ENABLED` | `cookie.enabled` | `false` | 总开关：登录签发会话 Cookie + 控制台鉴权接受会话 Cookie |
| `AUTH_COOKIE_SECURE` | `cookie.secure` | `auto` | Secure 属性：`auto`（跟随请求 scheme）/ `always` / `never`（仅明文调试） |
| `AUTH_COOKIE_SAMESITE` | `cookie.same_site` | `lax` | `lax` / `strict` / `none`（none 强制 Secure，否则现代浏览器丢弃） |
| `AUTH_COOKIE_IDLE_MINUTES` | `cookie.idle_minutes` | `30` | 空闲滑动超时（分钟） |
| `AUTH_COOKIE_MAX_HOURS` | `cookie.max_hours` | `12` | 绝对过期（小时），同时是 Cookie Max-Age |
| `AUTH_COOKIE_CSRF_ENABLED` | `cookie.csrf_enabled` | `true` | CSRF 双提交校验开关（仅影响会话 Cookie 鉴权的写请求） |
| `AUTH_COOKIE_CSRF_EXEMPT` | `cookie.csrf_exempt_paths` | `/api/v1/auth/login` | CSRF 豁免路径（精确匹配，CSV） |

## 4. 灰度切换（与前端 docs/auth-cookie-migration.md 第 4 节对齐）

1. 部署本版本 manage-service（默认关闭，行为与上一版本完全一致）；
2. 生产/灰度环境设置 `AUTH_COOKIE_ENABLED=true`（建议同时确认 HTTPS 链路，
   `secure=auto` 下反代需透传 `X-Forwarded-Proto: https`）；
3. 前端构建注入 `VITE_AUTH_MODE=cookie` 并置空 `VITE_SERVICE_API`（同源部署；
   跨域需反向代理收敛为同源），灰度发布；
4. 观察指标确认会话生命周期正常：
   - `POST /api/v1/auth/logout` 调用率（登出应 100% 200）；
   - `/api/v1/auth/me` 的 401 率（空闲 30 分钟后首次请求 401 属预期，前端引导重登）；
   - 403 的 CSRF 拦截率（非 0 通常意味着前端未带双提交头，检查构建的
     `VITE_AUTH_MODE` 是否生效）；
5. 全量稳定一个迭代后进入清理阶段（删除前端 storage 分支，随前端单独提交）。

## 5. 回滚

- 前端：`VITE_AUTH_MODE` 改回 `storage` 重新构建即可回到现状流程；
- 服务端：`AUTH_COOKIE_ENABLED=false`（或直接回滚本版本）——存量会话立即全部
  失效（数据库会话不再被校验），用户重新登录即可；Bearer 路径全程未受影响，
  两种模式在兼容期内可并存。旧版本回滚后不识别 `user_sessions` 表（忽略即可，
  旧内存会话已随进程重启清空）。

## 6. 测试对照（issue #3 验收标准）

- [x] cookie 模式令牌不落地：`manage_session` HttpOnly，前端仅内存持有用户信息（`auth_cookie_test.go` 校验 Cookie 属性）；
- [x] 登出后原 Cookie 即使被复制也无法再调用受保护接口：服务端会话吊销 + 旧 Cookie 请求 401（`TestCookieSessionFlowWithRealHandlers`）；
- [x] CSRF/越权测试覆盖：双提交缺失/不一致/吊销后拒绝，GET 与豁免路径不受影响（`TestRequireAuthCSRFEnforcement`）；
- [x] storage 模式客户端不受影响：登录不签发 Cookie、Bearer 流程照旧（`TestCookieModeStorageClientsUnaffected`）。

## Ark 部门授权与统一退出

使用同一个 Zeus issuer 和不同客户端。首次通过 Zeus 登录 Manage 后为该用户分配部门，Ark 只按 `iss + sub` 精确匹配已有账号。用户名、邮箱和浏览器提交的角色均不参与授权。

- `POST /internal/v1/ark/access` 仅由 Ark 服务调用。配置 `ARK_CONTEXT_SOURCE` 和独立的 `ARK_ACCESS_TOKEN`（随机生成，至少 32 字节）并限制集群网络访问。请求携带 Bearer 专用凭据和 JSON 字段 `source`、`issuer`、`subject`、可选 `project_id` 和 `overview`。禁止将凭据和请求正文写入日志。此调用不创建用户或延长会话。
- 在只读事务中读取用户、部门成员、环境和主机。返回状态、部门目录、当前选择及对应资源键。`overview=true` 时仅返回目录和状态。`member` 只读，`admin` 在本部门维护，超级管理员可进入全库。账号禁用、撤销部门和主机迁移在下一次台账请求重新核对。旧的 `ARK_CONTEXT_TOKEN` 仅限反向归属查询，不能用于授权。
- `GET /api/v1/auth/oidc/status` 的 `session_source` 为 `none`、`password` 或 `oidc`，查询不续期。口令会话仍通过 `POST /api/v1/auth/logout` 退出。
- 登录使用标准 OIDC 授权码流程。服务端通过公开的 `go-oidc` 和 `x/oauth2` 完成发现、PKCE S256、换票、ID Token 验证、UserInfo 主体比对及后台退出验证。编译与测试无需访问身份提供方的私有仓库。
- 配置 HTTPS issuer 及精确的 HTTPS 登录、退出回调地址。发现的端点须与 issuer 同源，端点与回调均不带查询串或片段。发现文档须声明 `code`、`S256`、`RS256`，并提供授权、换票、JWKS、UserInfo 和退出 HTTPS 端点。令牌端点优先使用 `client_secret_basic`，只声明 `client_secret_post` 时使用表单。访问令牌留在服务端，有效期须为正且不超过 24 小时。服务端请求不跟随重定向。
- 身份提供方负责应用准入。本站只接受受众为本客户端、包含 `sid` 且通过 `nonce` 校验的登录身份。管理员与部门权限由 Manage 查询本地授权关系，登录声明中的角色、组和 scope 不会授予这些权限。后台退出通知必须带有会话 ID，有效期最长 5 分钟。
- 已有本地账号由超级管理员在「用户管理 → 统一身份」显式绑定/解绑：`PUT /api/v1/users/:user_id/oidc-binding`（`{"sub":"<Zeus 用户编号>"}`）、`DELETE /api/v1/users/:user_id/oidc-binding`，绑定状态可从 `GET /api/v1/auth/oidc/user-bindings` 读取。绑定后该账号按 `(issuer, sub)` 登录并保留原来的超管、部门与权限。首次登录的 JIT 只在用户名未被占用时创建普通用户；若与已有本地账号同名，返回 `account_link_denied` 提示先显式绑定，不再生成 `admin-1` 之类的后缀副本。
- 统一退出遵循 RP-Initiated Logout 1.0：`GET /api/v1/auth/oidc/logout` 先吊销本站会话，再返回自动提交的 POST 表单页，向 Zeus `end_session_endpoint` 提交 `id_token_hint`（登录时加密保存在 `user_sessions.oidc_id_token`，令牌不下发浏览器）、已登记的 `post_logout_redirect_uri`（无 fragment 中转端点 `/api/v1/auth/oidc/logout/callback`）与 `state`；会话没有保存 id_token 时只吊销本站会话并直接回到登录页（不发送缺失 hint 的表单）。回调校验按 state 派生的 HttpOnly Cookie 后回到 `/#/manage/login`。
- 跨应用退出使用标准 Back-Channel Logout：`POST /api/v1/auth/oidc/backchannel-logout` 接收 Zeus 投递的 logout token（`typ=logout+jwt`、RS256、`aud=client_id`、`iss`/`iat`/`exp`/`jti`/`events`、禁止 `nonce`），按 `sid` 精确吊销本站对应 OIDC 会话并联动吊销 JWT，保留其他设备与本地口令会话；`jti` 跨副本去重。登记见 zeus 客户端 `backchannel_logout_uris`；Zeus 与接入方只能内网互通时，zeus 侧需开启 `sso.oidc.backchannel_allow_private`。

[部署样例和验证步骤](https://github.com/tuxbuddy/deploy/blob/main/docs/20-zeus-sso.md)
