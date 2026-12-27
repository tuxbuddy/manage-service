// manage_rpc.thrift — manage-service 对内 RPC 契约（Kitex/Thrift）
//
// 服务间调用纪律：服务间一律 Kitex（本文件），对外一律 Hertz（internal/transport/http）。
// 调用方：fuxi 平台（CI/CD 与发布治理）——平台以服务账号身份消费节点、命令与仓库能力。
//
// 端口口径：集群内统一 RPC 9090（HTTP 8080 另口）。发现名 manage-service-rpc，
// 与 HTTP 发现名 manage-service 分离（沿用平台口径：NNS 单端口模型，RPC 实例走独立元数据）。
//
// 鉴权模型（issue #19 判据 4）：调用链携带服务身份——RPC metadata 带 #17 的
// 服务账号密钥（键 x-api-key，对齐 HTTP 面 X-API-Key），不复用人类 JWT；
// 校验在 rpcserver 服务中间件（同一服务账号库、同一 scope 口径），审计
// operator 落合成主体 svc:<name>。探活 Ping 豁免；缺凭据的业务方法拒绝。
//
// 生成：kitex -module github.com/tuxbuddy/manage-service idl/manage_rpc.thrift
// （在 manage-service/ 目录执行；kitex_gen/ 为生成产物，勿手改）

namespace go manageapi

// ==================== 数据视图 ====================

// AgentView 节点（受管 agent）视图。
struct AgentView {
    1: i64 id                          // 节点 ID
    2: string agent_uuid               // 节点唯一标识（注册幂等键）
    3: string name                     // 节点名
    4: string hostname                 // 主机名
    5: string ip                       // 节点 IP
    6: string os_family                // OS 家族（rpm/deb 分发校验用）
    7: string arch                     // 架构
    8: string status                   // 准入状态：allowed / blocked
    9: bool online                     // 在线状态（由 last_seen_at 与离线阈值推导，不落库）
    10: string last_seen_at            // 最近心跳时间（RFC3339）
    11: i64 project_id                 // 所属项目
    12: string version                 // agent 版本
    13: optional i64 cluster_id        // 所属环境，未分配为 0
    14: optional bool agent_installed  // 旧实例缺失该字段，不能据此放行
}

// AgentPage 节点分页结果。
struct AgentPage {
    1: i64 total
    2: list<AgentView> items
}

// CommandActionView 命令执行记录视图。
struct CommandActionView {
    1: i64 id                         // 执行记录 ID
    2: i64 command_id                 // 命令 ID
    3: string command_name             // 命令名
    4: i64 agent_id                   // 目标节点 ID
    5: string batch_id                // 批次 ID（同一次批量下发共享）
    6: string status                  // pending / running / success / failed / timeout / unknown
    7: i32 exit_code                  // 退出码（非 0 表示失败）
    8: string output                  // 执行输出（按 max_output_bytes 截断）
    9: string error                   // 错误文案
    10: string created_at              // 创建时间（RFC3339）
    11: string finished_at             // 终态时间（RFC3339，未终结为空）
    12: optional i64 project_id
    13: optional bool output_truncated
}

// RepositoryView 私有软件仓库视图。
struct RepositoryView {
    1: i64 id
    2: i64 project_id
    3: string name
    4: string mirror_path
    5: string package_format          // rpm / deb
    6: bool enabled
    7: string published_revision      // 当前发布版本（无则空）
    8: i64 package_count
    9: optional i64 last_sync_at       // 最近成功任务时间，Unix 秒，未发生为 0              // 包数
}

// GetAgentResp 节点详情结果。
struct GetAgentResp {
    1: AgentView agent
}

// GetAgentReq 查询单个节点。
struct GetAgentReq {
    1: i64 agent_id
}

// ListAgentsReq 节点列表查询。
struct ListAgentsReq {
    1: i64 project_id                 // 0 = 跨项目（仅超级管理员语义）
    2: string keyword                 // 关键字（名称/主机名/IP）
    3: string status                  // allowed / blocked，空 = 不过滤
    4: bool online_only               // 仅在线节点
    5: i32 page                       // 页码，从 1 起
    6: i32 page_size                  // 每页条数（服务端有上限归一）
    7: i64 cluster_id                 // 0 = 全部可见集群
}

// ListAgentsResp 节点列表结果。
struct ListAgentsResp {
    1: AgentPage page
    2: i64 cluster_id                 // 回显生效的集群筛选条件
}

// RunCommandReq 命令下发请求。
struct RunCommandReq {
    1: i64 project_id
    2: i64 command_id
    3: list<i64> agent_ids            // 目标节点
    4: map<string, string> values     // 参数键值（模板占位符渲染）
    5: string operator                // 操作者（审计用；服务账号标识）
    6: string idempotency_key         // 保留字段；当前服务端未实现去重，禁止据此重放
}

// RunCommandResp 命令下发结果。
struct RunCommandResp {
    1: list<CommandActionView> actions
}

// GetCommandActionReq 查询单条执行记录。
struct GetCommandActionReq {
    1: i64 action_id
    2: optional bool metadata_only    // 轮询时不传命令、参数、错误或原始输出
}

// GetCommandActionResp 执行记录结果。
struct GetCommandActionResp {
    1: CommandActionView action
}

// ListRepositoryTaskReq 查询仓库任务记录。
struct ListRepositoryTaskReq {
    1: i64 repository_id
    2: string task_type               // repository_check / repository_sync / repository_publish 等，空 = 不过滤
    3: i32 page
    4: i32 page_size
    5: optional i64 project_id       // 校验仓库归属，传入时必须为正
}

// RepositoryTaskView 仓库任务视图。
struct RepositoryTaskView {
    1: i64 id
    2: i64 repository_id
    3: string task_type
    4: string status                  // pending / running / success / failed
    5: string detail                  // 结果摘要（文本）
    6: string created_at
    7: string finished_at
}

// ListRepositoryTaskResp 仓库任务结果。
struct ListRepositoryTaskResp {
    1: i64 total
    2: list<RepositoryTaskView> items
    3: optional i64 project_id       // 仅成功校验归属后返回
}

// GetRepositoryReq 查询仓库详情。
struct GetRepositoryReq {
    1: i64 repository_id
}

// GetRepositoryResp 仓库详情结果。
struct GetRepositoryResp {
    1: RepositoryView repository
}

// PingResult 探活结果。
struct PingResult {
    1: string message
    2: string version
    3: string service_name
}

// 预检只返回本项目且在请求中的节点。时间为 Unix 秒；缺失与跨项目均省略。
// 该只读快照不能证明镜像已部署、服务健康或动作已执行。
struct ObserveAgentsReq {
    1: required i64 project_id
    2: required list<i64> agent_ids  // 1..100 个不重复的正整数
}

struct AgentObservation {
    1: required i64 id
    2: required i64 project_id
    3: required i64 cluster_id
    4: required string agent_uuid
    5: required string arch
    6: required string agent_version
    7: required string status
    8: required bool agent_installed
    9: required bool online
    10: required i64 last_seen_at
}

struct ObserveAgentsResp {
    1: required i32 schema_version
    2: required i64 project_id
    3: required i64 observed_at
    4: required list<AgentObservation> items
}

// ==================== 服务定义 ====================

service ManageService {
    // 探活
    PingResult Ping()

    // 节点域
    GetAgentResp GetAgent(1: GetAgentReq req)
    ListAgentsResp ListAgents(1: ListAgentsReq req)
    ObserveAgentsResp ObserveAgents(1: ObserveAgentsReq req)

    // 命令域
    RunCommandResp RunCommand(1: RunCommandReq req)
    GetCommandActionResp GetCommandAction(1: GetCommandActionReq req)

    // 仓库域
    GetRepositoryResp GetRepository(1: GetRepositoryReq req)
    ListRepositoryTaskResp ListRepositoryTask(1: ListRepositoryTaskReq req)
}
