// Package terminal 实现远程终端（会话式 shell）的控制面：
//
//   - 浏览器创建会话（按节点所属项目鉴权），提交行级输入，轮询输出片段，关闭会话；
//   - agent 以轮询方式拉取「活跃会话列表 + 未投递输入」，本地维持持久 shell 进程，
//     将输出片段与进程退出状态回传（见 manage-agent internal/httpreport/terminal_worker.go）；
//   - 输入/输出全部落库（可审计），单条输入上限 4 KiB，输出片段上限 256 KiB。
//
// 与 1Panel 的 Web 终端不同，这里不依赖入站 WebSocket/PTY：agent 仅出站长轮询，
// 因此天然适配 NAT/防火墙后的节点；代价是全屏交互程序（vim/top）不可用。
package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// maxInputBytes 单条浏览器输入上限（一行命令）。
	maxInputBytes = 4096
	// maxOutputChunkBytes agent 单次回传输出 tail 输出上限（超出截断）。
	maxOutputChunkBytes = 256 << 10
	// maxWorkInputs 单次 agent 拉取输入条数。
	maxWorkInputs = 50
	// terminalIdleTimeout 会话空闲自动关闭窗口：窗口内既无输入也无输出/退出回报，
	// 视为浏览器异常退出（或主机长时间失联），控制面主动关闭并让 agent 回收 shell。
	terminalIdleTimeout = 30 * time.Minute
	// terminalRetentionDays 终端输入/输出与会话记录保留天数（保留期清理）。
	terminalRetentionDays = 7
	// idleSweepInterval 空闲兜底关闭的后台巡检间隔（issue #95：清理移出
	// 请求路径——此前每次 AgentWork 都先发一条全局 UPDATE，零命中也抢
	// SQLite 单写锁，N 节点 = 3.3N 次/秒的写事务）。
	idleSweepInterval = 30 * time.Second
	// touchThrottleWindow 同一会话连续 TouchSession 的最小间隔（issue #95）：
	// 每片输出回传/浏览器轮询各一次 UPDATE，5s 节流把活跃会话的写频率压到
	// ~0.2 QPS，无活动会话零写入。
	touchThrottleWindow = 5 * time.Second
	// longPollMaxWait 长轮询 wait_ms 上限（issue #95 决策点 D2）：留在
	// nginx /api/ 300s 读超时与 agent 30s 客户端超时之内。
	longPollMaxWait = 25 * time.Second
	// longPollRecheckInterval 长轮询挂起期间的兜底查库间隔：多副本部署下
	// 其他副本创建的会话/输入收不到本进程唤醒，靠周期重查兜底。
	longPollRecheckInterval = time.Second
)

// Service 远程终端领域服务。
type Service struct {
	repo     *dao.TerminalRepository
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	audit    *auditsvc.Service
	now      func() time.Time
	// longPollEnabled 长轮询开关（TERMINAL_LONG_POLL_ENABLED，缺省 false）。
	longPollEnabled bool
	// wakes 按 agent_id 的「有新工作」唤醒器（长轮询开启时使用）。
	wakes *agentWakePool
	// touches TouchSession 进程内节流（issue #95）。
	touches touchThrottle
}

func NewService() *Service {
	var longPoll bool
	if conf.GlobalConfig != nil {
		longPoll = conf.GlobalConfig.Terminal.LongPollEnabled
	}
	return &Service{
		repo:            dao.NewTerminalRepository(),
		agents:          dao.NewAgentRepository(),
		projects:        projectsvc.NewService(),
		audit:           auditsvc.NewService(),
		now:             func() time.Time { return time.Now().UTC() },
		longPollEnabled: longPoll,
		wakes:           newAgentWakePool(),
	}
}

// SessionView 终端会话对外视图。
type SessionView struct {
	ID           uint64     `json:"id"`
	ProjectID    uint64     `json:"project_id"`
	AgentID      uint64     `json:"agent_id"`
	OperatorID   uint64     `json:"operator_id"`
	OperatorName string     `json:"operator_name,omitempty"`
	State        string     `json:"state"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
}

func toView(row *model.TerminalSession) *SessionView {
	return &SessionView{
		ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
		OperatorID: row.OperatorID, OperatorName: row.OperatorName,
		State: row.State, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		ClosedAt: row.ClosedAt,
	}
}

// OutputView 输出轮询结果：片段列表（按 id 升序）+ 会话状态。
type OutputView struct {
	List  []*model.TerminalOutput `json:"list"`
	State string                  `json:"state"`
}

// AgentWork agent 侧单轮拉取结果。
type AgentWork struct {
	Sessions []uint64      `json:"sessions"`
	Inputs   []*AgentInput `json:"inputs"`
}

// AgentInput 下发给 agent 的一条输入。
type AgentInput struct {
	ID        uint64 `json:"id"`
	SessionID uint64 `json:"session_id"`
	Data      string `json:"data"`
}

// AgentOutput agent 回传的输出片段 + 退出标记。
type AgentOutput struct {
	SessionID uint64 `json:"session_id"`
	Data      string `json:"data"`
	Exited    bool   `json:"exited"`
	ExitCode  int    `json:"exit_code"`
}

func (s *Service) loadSession(ctx context.Context, sessionID uint64) (*model.TerminalSession, error) {
	row, err := s.repo.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("terminal session not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load terminal session failed", err)
	}
	return row, nil
}

// authorizeSession 会话访问校验：按会话所属项目校验操作者权限
// （未归属项目的节点仅超级管理员可访问）。
func (s *Service) authorizeSession(ctx context.Context, operator *model.User,
	row *model.TerminalSession,
) error {
	if row.ProjectID == 0 {
		if operator != nil && operator.IsSuperAdmin {
			return nil
		}
		return apperrors.Forbidden("agent is not assigned to a project")
	}
	_, err := s.projects.Get(ctx, operator, row.ProjectID)
	return err
}

func (s *Service) recordAudit(ctx context.Context, operator *model.User, action string,
	row *model.TerminalSession, status int,
) {
	detail, _ := json.Marshal(map[string]any{
		"human":      fmt.Sprintf("terminal %s: session=%d agent=%d", action, row.ID, row.AgentID),
		"session_id": row.ID, "agent_id": row.AgentID,
		"operator_id": row.OperatorID, "result_action": action,
	})
	userID := row.OperatorID
	username := row.OperatorName
	if operator != nil {
		userID = operator.ID
		username = operator.Username
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: userID, Username: username,
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/terminal/sessions/" + action, ModuleID: "terminal",
		ResourceType: "terminal_session", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
	})
}

// CreateSession 创建终端会话（同一操作者 + 节点上的旧活跃会话会被关闭）。
func (s *Service) CreateSession(ctx context.Context, operator *model.User, agentID uint64,
) (*SessionView, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load agent failed", err)
	}
	if agent.ProjectID == 0 {
		if operator == nil || !operator.IsSuperAdmin {
			return nil, apperrors.Forbidden("agent is not assigned to a project")
		}
	} else if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	now := s.now()
	if err := s.repo.CloseActiveForOperator(ctx, agent.ID, operator.ID, now); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "close previous terminal sessions failed", err)
	}
	name := strings.TrimSpace(operator.DisplayName)
	if name == "" {
		name = operator.Username
	}
	row := &model.TerminalSession{
		ProjectID: agent.ProjectID, AgentID: agent.ID,
		OperatorID: operator.ID, OperatorName: name,
		State: model.TerminalStateActive, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateSession(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create terminal session failed", err)
	}
	// 长轮询唤醒（issue #95）：新会话让该节点挂起的 terminal-work 立即返回。
	s.wakes.wake(agent.ID)
	s.recordAudit(ctx, operator, "create", row, 200)
	return toView(row), nil
}

// GetSession 查询会话（需项目权限）。
func (s *Service) GetSession(ctx context.Context, operator *model.User, sessionID uint64,
) (*SessionView, error) {
	row, err := s.loadSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeSession(ctx, operator, row); err != nil {
		return nil, err
	}
	return toView(row), nil
}

// Input 提交一行输入（1..4 KiB；会话必须 active）。
func (s *Service) Input(ctx context.Context, operator *model.User, sessionID uint64, data string) error {
	row, err := s.loadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := s.authorizeSession(ctx, operator, row); err != nil {
		return err
	}
	if row.State != model.TerminalStateActive {
		return apperrors.BadRequest("terminal session is closed")
	}
	if len(data) == 0 || len(data) > maxInputBytes {
		return apperrors.BadRequest("terminal input must be 1-4096 bytes")
	}
	in := &model.TerminalInput{SessionID: row.ID, Data: data, CreatedAt: s.now()}
	if err := s.repo.CreateInput(ctx, in); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "create terminal input failed", err)
	}
	// 长轮询唤醒（issue #95）：新输入让该节点挂起的 terminal-work 立即返回。
	s.wakes.wake(row.AgentID)
	s.touch(ctx, row.ID, s.now())
	return nil
}

// Output 拉取 afterID 之后的输出片段与会话状态。
func (s *Service) Output(ctx context.Context, operator *model.User, sessionID, afterID uint64,
	limit int,
) (*OutputView, error) {
	row, err := s.loadSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeSession(ctx, operator, row); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListOutputs(ctx, row.ID, afterID, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list terminal outputs failed", err)
	}
	if rows == nil {
		rows = []*model.TerminalOutput{}
	}
	return &OutputView{List: rows, State: row.State}, nil
}

// Close 关闭会话（幂等）。
func (s *Service) Close(ctx context.Context, operator *model.User, sessionID uint64) error {
	row, err := s.loadSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if err := s.authorizeSession(ctx, operator, row); err != nil {
		return err
	}
	if row.State == model.TerminalStateClosed {
		return nil
	}
	if err := s.repo.CloseSession(ctx, row.ID, s.now()); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "close terminal session failed", err)
	}
	s.recordAudit(ctx, operator, "close", row, 200)
	return nil
}

// ---- agent 面 ----

// AgentWork 拉取本节点活跃会话与未投递输入（输入领取即标记已投递）。
//
// 空闲兜底关闭已移入 RunRetention 的后台巡检（issue #95）：请求路径不再
// 发全局 UPDATE。waitMs 仅在长轮询开启（TERMINAL_LONG_POLL_ENABLED）时
// 生效：拉空时挂起至多 min(waitMs, 25s)，等待「新会话/新输入」唤醒或
// 1s 兜底重查；开关关闭或 waitMs=0 时行为与现状一致（拉空即返回）。
func (s *Service) AgentWork(ctx context.Context, agentID uint64, limit, waitMs int) (*AgentWork, error) {
	work, err := s.pullAgentWork(ctx, agentID, limit)
	if err != nil || !s.longPollEnabled || waitMs <= 0 {
		return work, err
	}
	if len(work.Sessions) > 0 || len(work.Inputs) > 0 {
		return work, nil
	}
	deadline := s.now().Add(longPollWaitDuration(waitMs))
	ch := s.wakes.register(agentID)
	defer s.wakes.deregister(agentID, ch)
	for {
		remain := deadline.Sub(s.now())
		if remain <= 0 {
			return work, nil
		}
		step := longPollRecheckInterval
		if remain < step {
			step = remain
		}
		select {
		case <-ctx.Done():
			// 客户端已断开：直接返回当前（空）结果，由传输层收尾。
			return work, nil
		case <-ch:
			// 本进程内有新工作，立即重查。
		case <-time.After(step):
			// 兜底重查（多副本 / 唤醒事件丢失）。
		}
		work, err = s.pullAgentWork(ctx, agentID, limit)
		if err != nil {
			return nil, err
		}
		if len(work.Sessions) > 0 || len(work.Inputs) > 0 {
			return work, nil
		}
	}
}

// longPollWaitDuration 把客户端 wait_ms 归一化为等待时长：非正数 = 0（不
// 等待），上限钳到 longPollMaxWait（25s）。
func longPollWaitDuration(waitMs int) time.Duration {
	if waitMs <= 0 {
		return 0
	}
	wait := time.Duration(waitMs) * time.Millisecond
	if wait > longPollMaxWait {
		wait = longPollMaxWait
	}
	return wait
}

// pullAgentWork 一轮拉取：活跃会话 + 未投递输入（纯读路径，无写事务）。
func (s *Service) pullAgentWork(ctx context.Context, agentID uint64, limit int) (*AgentWork, error) {
	sessions, err := s.repo.ListActiveSessionsByAgent(ctx, agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list active terminal sessions failed", err)
	}
	out := &AgentWork{Sessions: make([]uint64, 0, len(sessions)), Inputs: []*AgentInput{}}
	ids := make([]uint64, 0, len(sessions))
	for _, row := range sessions {
		out.Sessions = append(out.Sessions, row.ID)
		ids = append(ids, row.ID)
	}
	if limit <= 0 || limit > maxWorkInputs {
		limit = maxWorkInputs
	}
	inputs, err := s.repo.PullUndeliveredInputs(ctx, ids, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "pull terminal inputs failed", err)
	}
	for _, in := range inputs {
		out.Inputs = append(out.Inputs, &AgentInput{ID: in.ID, SessionID: in.SessionID, Data: in.Data})
	}
	return out, nil
}

// touch 会话活动时间的节流写入（issue #95）：同一会话 touchThrottleWindow
// 内只落一次 UPDATE，避免每片输出回传/每次输入都抢写锁。
func (s *Service) touch(ctx context.Context, sessionID uint64, now time.Time) {
	if !s.touches.allow(sessionID, now, touchThrottleWindow) {
		return
	}
	if err := s.repo.TouchSession(ctx, sessionID, now); err != nil {
		_ = err
	}
}

// AgentOutput 回传输出片段；Exited=true 表示 shell 已退出，会话随之关闭。
func (s *Service) AgentOutput(ctx context.Context, agentID uint64, in AgentOutput) error {
	if in.SessionID == 0 {
		return apperrors.BadRequest("session_id is required")
	}
	row, err := s.loadSession(ctx, in.SessionID)
	if err != nil {
		return err
	}
	if row.AgentID != agentID {
		return apperrors.NotFound("terminal session not found")
	}
	if data := in.Data; strings.TrimSpace(data) != "" {
		if len(data) > maxOutputChunkBytes {
			data = data[:maxOutputChunkBytes]
		}
		if err := s.repo.AppendOutput(ctx, &model.TerminalOutput{
			SessionID: row.ID, Data: data, CreatedAt: s.now(),
		}); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "append terminal output failed", err)
		}
	}
	if in.Exited {
		if err := s.repo.CloseSession(ctx, row.ID, s.now()); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "close terminal session failed", err)
		}
		return nil
	}
	s.touch(ctx, row.ID, s.now())
	return nil
}

// Logger 保留期清理循环的最小日志依赖（对齐 bpftelemetry.RunRetention 形态）。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// RunRetention 保留期清理循环（bootstrap 拉起，随 ctx 退出）：
//   - 每 30s 一轮空闲兜底关闭（issue #95：从 AgentWork 请求路径移出——
//     超窗口无活动的活跃会话被关闭并让 agent 回收 shell）；
//   - 每小时清理一次过期的终端输入/输出与会话行；活跃会话永不清理。
func (s *Service) RunRetention(ctx context.Context, logger Logger) {
	sweep := time.NewTicker(idleSweepInterval)
	defer sweep.Stop()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	purge := func() {
		cutoff := s.now().AddDate(0, 0, -terminalRetentionDays)
		removed, err := s.repo.PurgeBefore(ctx, cutoff)
		if err != nil {
			logger.Warn("terminal retention purged failed", "error", err.Error())
			return
		}
		if removed > 0 {
			logger.Info("terminal retention purged", "rows", removed)
		}
	}
	idle := func() {
		if _, err := s.repo.CloseIdleSessions(ctx, s.now().Add(-terminalIdleTimeout), s.now()); err != nil {
			// 空闲兜底失败不致命（下一轮重试）。
			logger.Warn("terminal idle sweep failed", "error", err.Error())
		}
	}
	purge()
	idle()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sweep.C:
			idle()
		case <-ticker.C:
			purge()
		}
	}
}
