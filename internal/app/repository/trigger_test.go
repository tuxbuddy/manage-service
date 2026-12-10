package repository

import (
	"context"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 触发方式必须反映真实来源：接口/页面点按记 manual，定时调度记 schedule。
// 曾经的实现把 TriggerSync（手动与定时共用）一律写成 schedule，任务总览里
// 一次手动同步会显示成「定时」，属于误导性信息。
func TestTaskTriggerSourceReflectsCaller(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}

	check, err := env.repoSvc.TriggerCheck(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger check: %v", err)
	}
	if check.Trigger != model.TaskTriggerManual {
		t.Fatalf("manual check trigger = %q, want %q", check.Trigger, model.TaskTriggerManual)
	}
	if check.StartedAt == nil {
		t.Fatal("manual check missing started_at")
	}

	sync, err := env.repoSvc.TriggerSync(ctx, env.alice, repo.ID)
	if err != nil {
		t.Fatalf("trigger sync: %v", err)
	}
	if sync.Trigger != model.TaskTriggerManual {
		t.Fatalf("manual sync trigger = %q, want %q", sync.Trigger, model.TaskTriggerManual)
	}

	// 定时调度复用同一实现，但必须显式标明 schedule。
	system := &model.User{ID: 0, Username: "scheduler", IsSuperAdmin: true}
	scheduled, err := env.repoSvc.triggerSync(ctx, system, repo.ID, model.TaskTriggerSchedule)
	if err != nil {
		t.Fatalf("scheduled sync: %v", err)
	}
	if scheduled.Trigger != model.TaskTriggerSchedule {
		t.Fatalf("scheduled sync trigger = %q, want %q", scheduled.Trigger, model.TaskTriggerSchedule)
	}

	// 重试走手动入口，触发来源不能沿用被重试任务的来源。
	retried, err := env.repoSvc.RetryTask(ctx, env.alice, repo.ID, check.ID)
	if err != nil {
		t.Fatalf("retry check: %v", err)
	}
	if retried.Trigger != model.TaskTriggerManual {
		t.Fatalf("retried check trigger = %q, want %q", retried.Trigger, model.TaskTriggerManual)
	}

	// 列表接口读库回填，确认落库的 trigger_source 能被读出来（PB 层另有映射）。
	views, _, _, _, err := env.repoSvc.ListTasks(ctx, env.alice, repo.ID, 0, 0)
	if err != nil {
		t.Fatalf("list tasks: %v", err)
	}
	seen := map[string]bool{}
	for _, v := range views {
		if v.Trigger == "" {
			t.Fatalf("task %d missing trigger", v.ID)
		}
		if v.StartedAt == nil {
			t.Fatalf("task %d missing started_at", v.ID)
		}
		seen[v.Trigger] = true
	}
	if !seen[model.TaskTriggerManual] || !seen[model.TaskTriggerSchedule] {
		t.Fatalf("list triggers = %v, want both manual and schedule", seen)
	}
}
