package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// analysis.go — 仓库 AI 分析：上下文组装（纯业务）+ LLM 调用转发
// ai-service（issue #4）+ 分析历史/反馈（本地业务数据，保留）。
//
// 分析历史不再绑定本地 ai_sessions（主链路已移除）：SessionID 固定 0，
// ai-service 会话 id 记录在 ExternalSessionID，审计/溯源按该字段关联。

// RepositoryContext 返回拼装好的仓库诊断上下文（不含 LLM 调用，供旧入口
// 与业务工具复用）。
func (s *Service) RepositoryContext(ctx context.Context, user *model.User,
	repositoryID uint64,
) (string, error) {
	_, prompt, err := s.buildRepositoryPrompt(ctx, user, repositoryID)
	return prompt, err
}

func (s *Service) buildRepositoryPrompt(ctx context.Context, user *model.User,
	repositoryID uint64,
) (*repoapp.View, string, error) {
	repoSvc := repoapp.Default()
	repo, err := repoSvc.Get(ctx, user, repositoryID)
	if err != nil {
		return nil, "", err
	}
	pkgs, total, _, _, err := repoSvc.ListPackages(ctx, user, repositoryID, 1, 5, "")
	if err != nil {
		return nil, "", err
	}
	tasks, _, _, _, err := repoSvc.ListTasks(ctx, user, repositoryID, 1, 5)
	if err != nil {
		return nil, "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "仓库：%s（%s/%s，镜像路径 %s，状态 %s）\n", repo.Name, repo.PackageFormat, repo.Arch, repo.MirrorPath, repo.Status)
	fmt.Fprintf(&b, "包总数：%d；样例：\n", total)
	for _, pkg := range pkgs {
		fmt.Fprintf(&b, "- %s %s-%s %s\n", pkg.Name, pkg.Version, pkg.Release, pkg.Arch)
	}
	b.WriteString("最近任务：\n")
	for _, task := range tasks {
		fmt.Fprintf(&b, "- %s %s：%s\n", task.Type, task.Status, task.Summary)
	}
	prompt := "请分析这个私有软件仓库的健康状况，指出同步/发布/签名/包完整性风险，并给出下一步排查命令。\n\n" + b.String()
	return repo, prompt, nil
}

// AnalyzeRepository 生成仓库诊断分析：上下文本地组装，LLM 调用转发
// ai-service（非流式消费：聚合 text 增量），历史落 repository_ai_analyses。
//
// userJWT 用于向 ai-service 透传用户凭据（配置 AI_SERVICE_TOKEN 后可空）。
// 返回的 SessionView 是兼容旧契约的占位视图（ID=0，不再产生本地会话）。
func (s *Service) AnalyzeRepository(ctx context.Context, user *model.User, userJWT string,
	repositoryID uint64,
) (*SessionView, string, *AIAnalysisView, error) {
	if !s.Configured() {
		return nil, "", nil, apperrors.New(apperrors.CodeServiceUnavailable,
			"AI is not configured (set AI_SERVICE_BASE_URL)")
	}
	repo, prompt, err := s.buildRepositoryPrompt(ctx, user, repositoryID)
	if err != nil {
		return nil, "", nil, err
	}
	sessionID, answer, err := s.upstream.ChatCollect(ctx, userJWT, map[string]any{
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		"stream":   true,
	})
	if err != nil {
		return nil, "", nil, err
	}
	if strings.TrimSpace(answer) == "" {
		answer = "（模型未返回内容）"
	}
	session := &SessionView{Title: "仓库分析 · " + repo.Name, ProjectID: repo.ProjectID,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	record := &model.RepositoryAIAnalysis{
		RepositoryID: repositoryID, ProjectID: repo.ProjectID, UserID: user.ID,
		SessionID: 0, ExternalSessionID: sessionID,
		Question: prompt, Answer: answer, CreatedAt: time.Now().UTC(),
	}
	if err := s.analyses.Create(ctx, record); err != nil {
		// 历史落库失败不阻断回答返回（与迁移前容错语义一致）。
		return session, answer, nil, nil
	}
	return session, answer, toAIAnalysisView(record), nil
}

func (s *Service) ListRepositoryAnalyses(ctx context.Context, user *model.User,
	repositoryID uint64,
) ([]*AIAnalysisView, error) {
	if _, err := repoapp.Default().Get(ctx, user, repositoryID); err != nil {
		return nil, err
	}
	rows, err := s.analyses.List(ctx, repositoryID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list repository analyses failed", err)
	}
	out := make([]*AIAnalysisView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toAIAnalysisView(row))
	}
	return out, nil
}

// FeedbackRepositoryAnalysis 记录用户对某次仓库分析的反馈。
func (s *Service) FeedbackRepositoryAnalysis(ctx context.Context, user *model.User,
	analysisID uint64, feedback string, rating int,
) (*AIAnalysisView, error) {
	row, err := s.analyses.Get(ctx, analysisID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("analysis not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load analysis failed", err)
	}
	if _, err := repoapp.Default().Get(ctx, user, row.RepositoryID); err != nil {
		return nil, err
	}
	if rating < 0 || rating > 5 {
		return nil, apperrors.BadRequest("rating must be between 0 and 5")
	}
	if err := s.analyses.Feedback(ctx, analysisID, truncate(feedback, 1024), rating); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save feedback failed", err)
	}
	row.Feedback = truncate(feedback, 1024)
	row.Rating = rating
	return toAIAnalysisView(row), nil
}

func toAIAnalysisView(row *model.RepositoryAIAnalysis) *AIAnalysisView {
	return &AIAnalysisView{
		ID: row.ID, RepositoryID: row.RepositoryID, SessionID: row.SessionID,
		ExternalSessionID: row.ExternalSessionID,
		Question:          row.Question, Answer: row.Answer, Feedback: row.Feedback,
		Rating: row.Rating, CreatedAt: row.CreatedAt,
	}
}
