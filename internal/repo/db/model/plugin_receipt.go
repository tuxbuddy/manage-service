package model

// PluginUploadReceipt serializes marked plugin writes for one agent. Only
// bounded identifiers and digests are retained, never plugin bodies or tags.
type PluginUploadReceipt struct {
	AgentID uint64 `gorm:"primaryKey;autoIncrement:false"`
	Recent  string `gorm:"type:text;not null"`
}

func (PluginUploadReceipt) TableName() string { return "plugin_upload_receipts" }
