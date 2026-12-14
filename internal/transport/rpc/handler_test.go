package rpc

import (
	"context"
	"errors"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/kitex_gen/manageapi"
)

// assertBizError 断言错误是带指定业务码的 BizError。
func assertBizError(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (message %q)", biz.BizCode, code, biz.Message)
	}
}

// TestNewHandlerNilServices 构造期 fail-fast：领域服务未装载时必须报错，
// 而不是拖到首个请求炸在 nil 解引用上。
func TestNewHandlerNilServices(t *testing.T) {
	h, err := NewHandler(nil)
	if err == nil {
		t.Fatal("NewHandler(nil) must fail fast")
	}
	if h != nil {
		t.Fatal("handler must be nil on error")
	}
}

// TestPing 探活必须返回 pong 与服务名。
func TestPing(t *testing.T) {
	h := &Handler{}
	got, err := h.Ping(context.Background())
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if got.Message != "pong" {
		t.Fatalf("message = %q, want pong", got.Message)
	}
	if got.ServiceName == "" {
		t.Fatal("service name must not be empty")
	}
}

// TestGetAgentBadRequest 缺参数必须判 BadRequest（而不是内部错误）。
func TestGetAgentBadRequest(t *testing.T) {
	h := &Handler{}
	_, err := h.GetAgent(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.GetAgent(context.Background(), &manageapi.GetAgentReq{AgentId: 0})
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestListAgentsBadRequest nil 请求判 BadRequest。
func TestListAgentsBadRequest(t *testing.T) {
	h := &Handler{}
	_, err := h.ListAgents(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestRunCommandRequiresOperator 命令下发必须带 operator（审计要能追发起方）。
func TestRunCommandRequiresOperator(t *testing.T) {
	h := &Handler{}
	_, err := h.RunCommand(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.RunCommand(context.Background(), &manageapi.RunCommandReq{
		ProjectId: 1,
		CommandId: 2,
		Operator:  "   ",
	})
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.RunCommand(context.Background(), &manageapi.RunCommandReq{
		CommandId: 2,
		Operator:  "fuxi-platform",
	})
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.RunCommand(context.Background(), &manageapi.RunCommandReq{
		ProjectId: 1,
		Operator:  "fuxi-platform",
	})
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestGetCommandActionBadRequest 缺 action_id 判 BadRequest。
func TestGetCommandActionBadRequest(t *testing.T) {
	h := &Handler{}
	_, err := h.GetCommandAction(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.GetCommandAction(context.Background(), &manageapi.GetCommandActionReq{ActionId: 0})
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestGetRepositoryBadRequest 缺 repository_id 判 BadRequest。
func TestGetRepositoryBadRequest(t *testing.T) {
	h := &Handler{}
	_, err := h.GetRepository(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.GetRepository(context.Background(), &manageapi.GetRepositoryReq{RepositoryId: 0})
	assertBizError(t, err, apperrors.CodeBadRequest)
}

// TestListRepositoryTaskBadRequest 缺 repository_id 判 BadRequest。
func TestListRepositoryTaskBadRequest(t *testing.T) {
	h := &Handler{}
	_, err := h.ListRepositoryTask(context.Background(), nil)
	assertBizError(t, err, apperrors.CodeBadRequest)

	_, err = h.ListRepositoryTask(context.Background(), &manageapi.ListRepositoryTaskReq{RepositoryId: 0})
	assertBizError(t, err, apperrors.CodeBadRequest)
}
