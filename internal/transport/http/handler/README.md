# internal/transport/http/handler/ —— 空目录说明（真实落点在 `../parity/`）

此目录历史上预留为「复杂业务 handler」的落点，README 曾承诺承载
复杂参数处理 / 多服务聚合 / 自定义响应 / WebSocket 等场景——但目录内
从未落过任何 `.go` 文件。**实际约定是：这些场景全部写在 `../parity/`。**
（issue #13：目录语义与实现不符，本 README 改为指路，不再描述不存在的分工。）

## 实际的路由/handler 分工（以 docs/routes.json 为准）

| 目录 | 用途 | 契约状态 |
|------|------|----------|
| `idl/http/` + `gen/http/` | hz 从 `idl/*.proto` 生成的路由与 handler 骨架 | `idl` |
| `internal/transport/http/parity/` | **手写 handler 的唯一落点**：复杂参数、多服务聚合、自定义 `{code,message,data}` 响应、SSE、agent 接入面 | `manual` |
| `internal/transport/http/mirror/` | `/repo/*` 公开仓库文件面 | `legacy-mirror` |
| `internal/transport/http/routeinv/` | 全量路由清单采集 + 漂移检测（issue #13） | — |

## 新增复杂接口怎么做

1. 在 `../parity/` 按域建/复用文件（域 = 文件名，如 `ai.go`、`ops.go`），实现 handler；
2. 在该文件的 `RegisterXxx(h *server.Hertz)` 中挂载（组前缀与既有路由对齐）；
3. 到 `cmd/server/bootstrap/routes.go` 接线（未接线的 `Register*` 会被
   `TestParityRegisterWired` 判红）；
4. 运行 `go test ./internal/transport/http/routeinv -run TestRoutesInventory -update`
   把新路由纳入 `docs/routes.json`；此后 CI 里清单与真实注册不一致即判红。

本目录不放代码；如未来要恢复此目录的分工，先更新 `docs/routes.json` 的
采集规则（routeinv）与本 README，避免两处说法再次漂移。
