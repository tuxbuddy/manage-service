package model

import "time"

// RepositoryNodeTask 是下发给远程 repository-node 的异步任务。
// 与 repository_tasks 的区别：本表带节点、租约和 payload，供 worker 拉取执行；
// repository_tasks 是面向控制台的展示记录。
type RepositoryNodeTask struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	NodeID       uint64     `gorm:"not null;index:idx_node_task_claim,priority:1" json:"node_id"`
	RepositoryID uint64     `gorm:"not null;index" json:"repository_id"`
	TaskID       uint64     `gorm:"not null;index" json:"task_id"`
	Type         string     `gorm:"size:32;not null" json:"type"`
	PayloadJSON  string     `gorm:"type:text" json:"payload"`
	Status       string     `gorm:"size:16;not null;index:idx_node_task_claim,priority:2" json:"status"`
	Progress     int        `gorm:"not null;default:0" json:"progress"`
	Message      string     `gorm:"size:1024" json:"message"`
	ResultJSON   string     `gorm:"type:text" json:"result"`
	LeaseUntil   *time.Time `json:"lease_until,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

func (RepositoryNodeTask) TableName() string { return "repository_node_tasks" }

// 节点任务状态。
const (
	NodeTaskPending  = "pending"
	NodeTaskRunning  = "running"
	NodeTaskSuccess  = "success"
	NodeTaskFailed   = "failed"
	NodeTaskCanceled = "canceled"
)
