package model

import "time"

// Artifact 是运维物料：升级包、配置包、诊断脚本等。
// 采用内容寻址存储：磁盘路径由 sha256 决定，同内容天然去重。
type Artifact struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	Name        string    `gorm:"size:255;not null;index" json:"name"`
	Filename    string    `gorm:"size:255" json:"filename"`
	MD5         string    `gorm:"size:32;index" json:"md5"`
	SHA256      string    `gorm:"size:64;not null;index" json:"sha256"`
	Size        int64     `gorm:"not null" json:"size"`
	ContentType string    `gorm:"size:128" json:"content_type"`
	StoragePath string    `gorm:"size:512;not null" json:"-"`
	CreatedBy   uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedName string    `gorm:"size:64" json:"created_name"`
	CreatedAt   time.Time `json:"created_at"`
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
