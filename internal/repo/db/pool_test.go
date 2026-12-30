package db

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

func TestSQLPoolLimits(t *testing.T) {
	for _, tt := range []struct {
		driver                 string
		configured, open, idle int
	}{
		{"postgres", 0, 20, 10},
		{"mysql", 0, 20, 10},
		{"postgres", 1, 1, 1},
		{"mysql", 4, 4, 4},
		{"postgres", 64, 64, 10},
		{"sqlite", 90, sqliteMaxOpenConns, sqliteMaxOpenConns},
	} {
		open, idle, err := sqlPool(&conf.DatabaseConfig{Driver: tt.driver, MaxOpenConns: tt.configured})
		if err != nil || open != tt.open || idle != tt.idle {
			t.Errorf("%+v got open=%d idle=%d error=%v", tt, open, idle, err)
		}
	}
	for _, driver := range []string{"postgres", "mysql"} {
		if _, _, err := sqlPool(&conf.DatabaseConfig{Driver: driver, MaxOpenConns: -1}); err == nil {
			t.Fatalf("%s accepted an unbounded pool", driver)
		}
	}
}
