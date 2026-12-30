package db

import (
	"strings"
	"testing"
)

func TestAuditMigrationRequiresUniqueWriteKey(t *testing.T) {
	setupMigrateDB(t)
	t.Setenv("MIGRATION_MODE", "skip")
	if err := MigrateSchema(); err != nil {
		t.Fatal(err)
	}
	if err := StartupMigrate("release"); err != nil {
		t.Fatal(err)
	}
	const name = "uidx_audit_logs_write_key"
	for _, tc := range []struct{ name, ddl string }{
		{"interrupted", ""},
		{"not unique", "CREATE INDEX " + name + " ON audit_logs(write_key)"},
		{"wrong column", "CREATE UNIQUE INDEX " + name + " ON audit_logs(request_id)"},
		{"composite", "CREATE UNIQUE INDEX " + name + " ON audit_logs(write_key,id)"},
		{"partial", "CREATE UNIQUE INDEX " + name + " ON audit_logs(write_key) WHERE id>0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := DB.Exec("DROP INDEX " + name).Error; err != nil {
				t.Fatal(err)
			}
			if tc.ddl != "" {
				if err := DB.Exec(tc.ddl).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := StartupMigrate("release"); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("skip accepted incorrect index: %v", err)
			}
			if tc.ddl != "" {
				if err := MigrateSchema(); err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("auto accepted incorrect index: %v", err)
				}
				if err := DB.Exec("DROP INDEX " + name).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := verifyAuditWriteKey(); err == nil {
				t.Fatal("skip silently altered the schema")
			}
			if err := MigrateSchema(); err != nil {
				t.Fatal(err)
			}
			if err := StartupMigrate("release"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
