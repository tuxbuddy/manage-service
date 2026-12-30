package db

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMigrateSchemaCreatesRollupTable 迁移判据（issue #44）：rollup 表与唯一
// 索引必须由 schemaModels 清单建出——同桶累加依赖 uq_bpf_rollup，缺索引时
// 写入会直接报错（SQLite / PostgreSQL / MySQL 同理）。
func TestMigrateSchemaCreatesRollupTable(t *testing.T) {
	setupMigrateDB(t)
	if err := MigrateSchema(); err != nil {
		t.Fatalf("migrate schema: %v", err)
	}
	if !DB.Migrator().HasTable(&model.BPFHistogramRollup{}) {
		t.Fatal("bpf_histogram_rollups table missing after MigrateSchema")
	}
	if !DB.Migrator().HasColumn(&model.BPFHistogramRollup{}, "bucket_delta") {
		t.Fatal("bucket_delta missing after schema migration")
	}
	if !DB.Migrator().HasIndex(&model.BPFHistogramRollup{}, "uq_bpf_rollup") {
		t.Fatal("uq_bpf_rollup unique index missing after MigrateSchema")
	}
	if !DB.Migrator().HasIndex(&model.BPFHistogramRollup{}, "idx_bpf_rollup_query") {
		t.Fatal("idx_bpf_rollup_query index missing after MigrateSchema")
	}
	if err := VerifySchema(); err != nil {
		t.Fatalf("verify schema: %v", err)
	}
}
