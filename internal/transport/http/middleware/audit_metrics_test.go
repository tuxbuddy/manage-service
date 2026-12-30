package middleware

import (
	"github.com/prometheus/client_golang/prometheus"
	"testing"
)

func TestAuditMetricsSeparateAttemptsFromRows(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	registry.MustRegister(auditMetrics())
	metrics, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"app_audit_queue_depth":                "GAUGE",
		"app_audit_queue_dropped_total":        "COUNTER",
		"app_audit_write_submitted_total":      "COUNTER",
		"app_audit_write_confirmed_total":      "COUNTER",
		"app_audit_write_pending":              "GAUGE",
		"app_audit_write_errors_total":         "COUNTER",
		"app_audit_write_deferred_total":       "COUNTER",
		"app_audit_write_retry_pending":        "GAUGE",
		"app_audit_write_recovered_total":      "COUNTER",
		"app_audit_write_unconfirmed_total":    "COUNTER",
		"app_audit_write_retry_overflow_total": "COUNTER",
	}
	for _, family := range metrics {
		name := family.GetName()
		if family.GetType().String() != expected[name] || len(family.Metric) != 1 || len(family.Metric[0].Label) != 0 {
			t.Errorf("unexpected audit metric %s", name)
		}
		delete(expected, name)
	}
	if len(expected) != 0 {
		t.Errorf("missing metrics: %v", expected)
	}
}
