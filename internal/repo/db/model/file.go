package model

import "time"

// 文件请求状态。
const (
	FileStatusPending = "pending"
	FileStatusRunning = "running"
	FileStatusDone    = "done"
	FileStatusFailed  = "failed"
	FileStatusDenied  = "denied"
	FileStatusExpired = "expired"
)

// 文件只读操作类型（本期仅只读，无写操作）。
const (
	FileOpList     = "list"
	FileOpStat     = "stat"
	FileOpRead     = "read"
	FileOpDownload = "download"
)

// FileRequest 主机文件只读请求（浏览器创建 → agent 出站领取 → 回执落库）。
// ResultJSON 仅承载 list/stat/read 的小结果；download 的内容分块落 FileChunk。
type FileRequest struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	ProjectID    uint64     `gorm:"not null;default:0;index" json:"project_id"`
	AgentID      uint64     `gorm:"not null;index" json:"agent_id"`
	OperatorID   uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName string     `gorm:"size:64" json:"operator_name,omitempty"`
	Op           string     `gorm:"size:16;not null" json:"op"`
	Path         string     `gorm:"size:1024;not null" json:"path"`
	ArgsJSON     string     `gorm:"column:args_json" json:"-"`
	Status       string     `gorm:"size:16;not null;index;index:idx_file_request_status_updated,priority:1" json:"status"`
	LeaseUntil   *time.Time `json:"lease_until,omitempty"`
	ErrorCode    string     `gorm:"size:32" json:"error_code,omitempty"`
	Error        string     `gorm:"size:512" json:"error,omitempty"`
	ResultJSON   string     `gorm:"column:result_json" json:"-"`
	ChunkCount   int        `gorm:"not null;default:0" json:"chunk_count"`
	TotalSize    int64      `gorm:"not null;default:0" json:"total_size"`
	SHA256       string     `gorm:"size:64" json:"sha256,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `gorm:"index:idx_file_request_status_updated,priority:2" json:"updated_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

func (FileRequest) TableName() string { return "file_requests" }

// FileChunk 下载分块（单块 ≤ 256 KiB）。Data 声明 size:262144：GORM 在 MySQL
// 上选 mediumblob、PostgreSQL 上为 bytea、SQLite 为 blob，避免 MySQL 64 KiB
// blob 上限截断分块。
type FileChunk struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	RequestID uint64    `gorm:"not null;uniqueIndex:idx_file_chunk_request_seq,priority:1" json:"request_id"`
	Seq       int       `gorm:"not null;uniqueIndex:idx_file_chunk_request_seq,priority:2" json:"seq"`
	Data      []byte    `gorm:"size:262144" json:"-"`
	Size      int       `gorm:"not null;default:0" json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

func (FileChunk) TableName() string { return "file_request_chunks" }
