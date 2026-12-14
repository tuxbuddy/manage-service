package model

import "time"

// Artifact 是运维物料：升级包、配置包、诊断脚本等。
// 采用内容寻址存储：磁盘路径由 sha256 决定，同内容天然去重。
type Artifact struct {
	ID          uint64 `gorm:"primaryKey" json:"id"`
	Name        string `gorm:"size:255;not null;index" json:"name"`
	Filename    string `gorm:"size:255" json:"filename"`
	MD5         string `gorm:"size:32;index" json:"md5"`
	SHA256      string `gorm:"size:64;not null;index" json:"sha256"`
	Size        int64  `gorm:"not null" json:"size"`
	ContentType string `gorm:"size:128" json:"content_type"`
	StoragePath string `gorm:"size:512;not null" json:"-"`
	// Source 制品归属（issue #53）：
	//   - operator：人工上传的运维物料（升级包 / 配置包 / 脚本），不自动过期；
	//   - agent：节点侧制品（诊断 profiling 制品、file_pull 物料），带过期时刻。
	// 同一 sha 的 CAS 文件被两种来源共享时 operator 优先（不夺走永久属性）。
	Source string `gorm:"size:16;not null;default:operator" json:"source"`
	// ExpiresAt 制品过期时刻（issue #53）：过期后由清理器删除「行 + CAS 文件」。
	// nil = 永不过期（人工上传的运维物料）；节点诊断制品带过期时刻。
	ExpiresAt   *time.Time `gorm:"index" json:"expires_at,omitempty"`
	CreatedBy   uint64     `gorm:"not null;default:0" json:"created_by"`
	CreatedName string     `gorm:"size:64" json:"created_name"`
	CreatedAt   time.Time  `json:"created_at"`
}

func (Artifact) TableName() string { return "artifacts" }

// ArtifactUpload 分片上传会话。
type ArtifactUpload struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:255" json:"name"`
	Filename    string    `gorm:"size:255" json:"filename"`
	Size        int64     `gorm:"not null" json:"size"`
	ChunkSize   int64     `gorm:"not null" json:"chunk_size"`
	TotalChunks int       `gorm:"not null" json:"total_chunks"`
	Status      string    `gorm:"size:16;not null;index" json:"status"`
	CreatedBy   uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedName string    `gorm:"size:64" json:"created_name"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (ArtifactUpload) TableName() string { return "artifact_uploads" }

// ArtifactChunk 已接收的分片。
type ArtifactChunk struct {
	ID       uint64 `gorm:"primaryKey" json:"id"`
	UploadID uint64 `gorm:"not null;uniqueIndex:uk_upload_chunk" json:"upload_id"`
	Index    int    `gorm:"not null;uniqueIndex:uk_upload_chunk" json:"index"`
	Size     int64  `gorm:"not null" json:"size"`
	Path     string `gorm:"size:512;not null" json:"-"`
}

func (ArtifactChunk) TableName() string { return "artifact_chunks" }
