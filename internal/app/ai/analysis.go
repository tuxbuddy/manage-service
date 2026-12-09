package ai

import (
	"context"
	"errors"
	"fmt"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"strings"
	"time"
)

// analysis.go — 仓库 AI 分析：上下文组装、分析/清单/反馈。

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

// AnalyzeRepository 生成仓库诊断分析（非流式），并持久化分析历史。
func (s *Service) AnalyzeRepository(ctx context.Context, user *model.User,
	repositoryID uint64,
) (*SessionView, string, *AIAnalysisView, error) {
	if !s.Configured() {
		return nil, "", nil, apperrors.New(apperrors.CodeServiceUnavailable, "AI is not configured (set AI_BASE_URL)")
	}
	if err := s.allowUser(user); err != nil {
		return nil, "", nil, err
	}
	repo, prompt, err := s.buildRepositoryPrompt(ctx, user, repositoryID)
	if err != nil {
		return nil, "", nil, err
	}
	session, err := s.CreateSession(ctx, user, repo.ProjectID, "仓库分析 · "+repo.Name)
	if err != nil {
		return nil, "", nil, err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "user", Content: prompt,
		CreatedAt: time.Now().UTC()})
	answer, err := s.callOnce(ctx, []map[string]string{
		{"role": "system", "content": s.system},
		{"role": "user", "content": prompt},
	})
	if err != nil {
		return session, "", nil, err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "assistant", Content: answer,
		CreatedAt: time.Now().UTC()})
	_ = s.repo.TouchSession(ctx, session.ID)
	record := &model.RepositoryAIAnalysis{
		RepositoryID: repositoryID, ProjectID: repo.ProjectID, UserID: user.ID,
		SessionID: session.ID, Question: prompt, Answer: answer, CreatedAt: time.Now().UTC(),
	}
	if err := s.analyses.Create(ctx, record); err != nil {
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
		Question: row.Question, Answer: row.Answer, Feedback: row.Feedback,
		Rating: row.Rating, CreatedAt: row.CreatedAt,
	}
}
