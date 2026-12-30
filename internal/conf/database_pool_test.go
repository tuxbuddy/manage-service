package conf

import (
	"strings"
	"testing"
)

func TestLoadSQLConnectionBudget(t *testing.T) {
	for _, tt := range []struct {
		name, driver, yaml, env string
		want                    int
		invalid                 bool
	}{
		{"postgres default", "postgres", "", "", 20, false},
		{"mysql default", "mysql", "", "", 20, false},
		{"yaml", "postgres", "7", "", 7, false},
		{"environment wins", "mysql", "7", " 3 ", 3, false},
		{"one connection", "postgres", "", "1", 1, false},
		{"explicit zero", "mysql", "0", "", 0, true},
		{"negative", "postgres", "-3", "", 0, true},
		{"zero override", "postgres", "8", "0", 0, true},
		{"negative override", "mysql", "8", "-1", 0, true},
		{"malformed", "postgres", "", "20mb", 0, true},
		{"overflow", "postgres", "", "18446744073709551615", 0, true},
		{"sqlite uses its own cap", "sqlite", "35", "999", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := "database:\n  driver: " + tt.driver + "\n  db_name: app\n"
			if tt.yaml != "" {
				base += "  max_open_conns: " + tt.yaml + "\n"
			}
			t.Setenv("CONFIG_PATH", writeConfig(t, base))
			t.Setenv("DB_DRIVER", "")
			t.Setenv("DB_MAX_OPEN_CONNS", tt.env)
			cfg, err := Load()
			if tt.invalid {
				if err == nil || !strings.Contains(err.Error(), "DB_MAX_OPEN_CONNS") {
					t.Fatalf("invalid pool budget must fail explicitly, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Database.Driver != tt.driver || cfg.Database.MaxOpenConns != tt.want {
				t.Fatalf("driver=%q budget=%d, want %q %d", cfg.Database.Driver, cfg.Database.MaxOpenConns, tt.driver, tt.want)
			}
		})
	}
}
