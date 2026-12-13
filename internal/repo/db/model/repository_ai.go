package model

import "time"

// RepositoryAIAnalysis 是一次仓库 AI 诊断分析的历史记录。
type RepositoryAIAnalysis struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	ProjectID    uint64    `gorm:"not null;index" json:"project_id"`
	UserID       uint64    `gorm:"not null;index" json:"user_id"`
	// SessionID 是迁移前本地 ai_sessions 的数字 id（只读存量）；#4 收敛后
	// 新分析固定 0，改用 ExternalSessionID 关联 ai-service 会话。
	SessionID uint64 `gorm:"not null;default:0;index" json:"session_id"`
	// ExternalSessionID 是 ai-service 侧会话 id（字符串，见
	// docs/AI_CONVERGENCE.md 的会话/审计关联说明）。
	ExternalSessionID string    `gorm:"size:64;index" json:"external_session_id"`
	Question          string    `gorm:"type:text" json:"question"`
	Answer            string    `gorm:"type:text" json:"answer"`
	Feedback          string    `gorm:"size:1024" json:"feedback"`
	Rating            int       `gorm:"not null;default:0" json:"rating"`
	CreatedAt         time.Time `json:"created_at"`
}

func (RepositoryAIAnalysis) TableName() string { return "repository_ai_analyses" }

// RepositoryNodeArtifact 是登记在仓库存储节点上的安装包/物料。
type RepositoryNodeArtifact struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	RepositoryID uint64 `gorm:"not null;index" json:"repository_id"`
	// ProjectID 支持旧契约的项目级物料；0 表示按 RepositoryID 归属。
	ProjectID    uint64 `gorm:"index" json:"project_id"`
	NodeID       uint64 `gorm:"not null;index" json:"node_id"`
	Name         string `gorm:"size:128;not null" json:"name"`
	Version      string `gorm:"size:64" json:"version"`
	Release      string `gorm:"size:32" json:"release"`
	Arch         string `gorm:"size:32" json:"arch"`
	Filename     string `gorm:"size:255;not null" json:"filename"`
	Size         int64  `gorm:"not null;default:0" json:"size"`
	SHA256       string `gorm:"size:64" json:"sha256"`
	BuildCommit  string `gorm:"size:64" json:"build_commit"`
	StoragePath  string `gorm:"size:512;not null" json:"-"`
	SourceKind   string `gorm:"size:32" json:"source_kind"`
	Status       string `gorm:"size:32" json:"status"`
	ImmutableURL string `gorm:"size:2048" json:"immutable_url"`
	// Legacy 表示从旧控制面迁移的元数据，文件仍在旧存储节点上，不能直接下载。
	Legacy    bool      `gorm:"not null;default:false" json:"legacy"`
	CreatedAt time.Time `json:"created_at"`
}

func (RepositoryNodeArtifact) TableName() string { return "repository_node_artifacts" }
