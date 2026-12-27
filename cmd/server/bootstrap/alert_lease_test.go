package bootstrap

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/coord"
)

func TestAlertLeaseCadence(t *testing.T) {
	for _, tc := range []struct {
		driver       string
		seconds      int
		period, beat time.Duration
	}{
		{"sqlite", 0, time.Minute, time.Minute},
		{"postgres", 10, 10 * time.Second, 2 * time.Second},
		{"PostgreSQL", 0, time.Minute, 5 * time.Second},
		{"mysql", 4, 10 * time.Second, 2 * time.Second},
		{"mysql", 19, 19 * time.Second, 3800 * time.Millisecond},
		{"postgres", 3601, time.Hour, 5 * time.Second},
	} {
		cfg := &conf.Config{}
		cfg.Database.Driver = tc.driver
		cfg.Alert.EvalIntervalSec = tc.seconds
		beat := alertLeaseInterval(cfg)
		if alertEvalInterval(cfg) != tc.period || beat != tc.beat {
			t.Fatalf("%+v period=%s heartbeat=%s", tc, alertEvalInterval(cfg), beat)
		}
		if tc.driver != "sqlite" && coord.LeaderTTL(beat)+time.Duration(float64(beat)*(1+coord.JitterRatio)) >= tc.period {
			t.Fatalf("no takeover margin for %+v", tc)
		}
	}
}
