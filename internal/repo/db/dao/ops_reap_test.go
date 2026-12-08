package dao

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newOpsTestRepo 建一个独立的内存 sqlite（每个用例独立 DSN，避免互相污染）。
func newOpsTestRepo(t *testing.T) *OpsTaskRepository {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	gormDB, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.OpsTask{}, &model.OpsTaskTarget{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &OpsTaskRepository{db: gormDB}
}

func seedOpsTask(t *testing.T, repo *OpsTaskRepository, taskID uint64) {
	t.Helper()
	task := &model.OpsTask{
		ID: taskID, ProjectID: 1, Action: model.OpsActionPlugin,
		Status: model.OpsTaskPending, Summary: "seed",
	}
	if err := repo.db.Create(task).Error; err != nil {
		t.Fatalf("seed task: %v", err)
	}
}

func seedOpsTarget(t *testing.T, repo *OpsTaskRepository, id, taskID uint64, status string, createdAt time.Time) {
	t.Helper()
	target := &model.OpsTaskTarget{
		ID: id, TaskID: taskID, AgentID: 1, Status: status, CreatedAt: createdAt,
	}
	if err := repo.db.Create(target).Error; err != nil {
		t.Fatalf("seed target: %v", err)
	}
}

// 未被 agent 领取的 target 超过超时窗口后必须收敛为 timeout，
// 否则控制台任务会永远停在「等待执行」（agent 离线或未开 enable_ops 时必现）。
func TestReapUnclaimedTimesOutOnlyStalePendingTargets(t *testing.T) {
	repo := newOpsTestRepo(t)
	seedOpsTask(t, repo, 7)
	now := time.Now().UTC()
	stale := now.Add(-30 * time.Minute)

	seedOpsTarget(t, repo, 70, 7, model.OpsTargetPending, stale) // 超时未领取 → timeout
	seedOpsTarget(t, repo, 71, 7, model.OpsTargetPending, now)   // 刚创建 → 保持 pending
	seedOpsTarget(t, repo, 72, 7, model.OpsTargetSent, stale)    // 已下发 → 不归本方法管
	seedOpsTarget(t, repo, 73, 7, model.OpsTargetSuccess, stale) // 已结束 → 不动

	taskIDs, err := repo.ReapUnclaimed(context.Background(), now.Add(-11*time.Minute), now)
	if err != nil {
		t.Fatalf("reap unclaimed: %v", err)
	}
	if len(taskIDs) != 1 || taskIDs[0] != 7 {
		t.Fatalf("affected task ids = %v, want [7]", taskIDs)
	}

	wantStatus := map[uint64]string{
		70: model.OpsTargetTimeout,
		71: model.OpsTargetPending,
		72: model.OpsTargetSent,
		73: model.OpsTargetSuccess,
	}
	for id, want := range wantStatus {
		var got model.OpsTaskTarget
		if err := repo.db.First(&got, id).Error; err != nil {
			t.Fatalf("load target %d: %v", id, err)
		}
		if got.Status != want {
			t.Errorf("target %d status = %q, want %q", id, got.Status, want)
		}
		if id == 70 {
			if got.Message != ReapUnclaimedTimeoutMessage {
				t.Errorf("timeout target message = %q, want %q", got.Message, ReapUnclaimedTimeoutMessage)
			}
			if got.FinishedAt == nil {
				t.Error("timeout target should carry finished_at")
			}
		}
	}
}

// 没有超时 target 时不应误报受影响任务。
func TestReapUnclaimedWithoutStaleTargets(t *testing.T) {
	repo := newOpsTestRepo(t)
	seedOpsTask(t, repo, 8)
	now := time.Now().UTC()
	seedOpsTarget(t, repo, 80, 8, model.OpsTargetPending, time.Now().Add(-time.Minute))

	taskIDs, err := repo.ReapUnclaimed(context.Background(), now.Add(-11*time.Minute), now)
	if err != nil {
		t.Fatalf("reap unclaimed: %v", err)
	}
	if len(taskIDs) != 0 {
		t.Fatalf("affected task ids = %v, want none", taskIDs)
	}
}
