package fuxi

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

type recordingObserver struct{ calls int }

func (o *recordingObserver) ObserveAgents(_ context.Context, q tuxbuddy.Query) (tuxbuddy.Snapshot, error) {
	o.calls++
	now := time.Now().Unix()
	return tuxbuddy.Snapshot{SchemaVersion: 1, ProjectID: q.ProjectID, ObservedAt: now,
		Items: []tuxbuddy.Observation{{ID: 41, ProjectID: q.ProjectID, Status: "allowed", Online: true, AgentInstalled: true, LastSeenAt: now}}}, nil
}

func TestGateSettingsAreTrusted(t *testing.T) {
	o := new(recordingObserver)
	if _, err := NewGate(nil, "dev", 7); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
		t.Fatal(err)
	}
	gate, err := NewGate(o, "dev", 7)
	if err != nil {
		t.Fatal(err)
	}
	input := example(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := gate.Check(ctx, strings.NewReader(input), "worker"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := gate.Check(t.Context(), strings.NewReader(input), "api"); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := gate.Check(t.Context(), strings.NewReader(strings.ReplaceAll(input, `"project": 7`, `"project": 8`)), "worker"); !errors.Is(err, tuxbuddy.ErrForbidden) {
		t.Fatal(err)
	}
	if o.calls != 0 {
		t.Fatal("invalid plan reached upstream")
	}
	report, err := gate.Check(t.Context(), strings.NewReader(input), "worker")
	if err != nil || !report.ReadyAt(time.Now()) || o.calls != 1 {
		t.Fatal(err)
	}
	report, err = gate.Check(t.Context(), strings.NewReader(input), "")
	if !errors.Is(err, tuxbuddy.ErrNotReady) || report.ReadyAt(time.Now()) || len(report.Results) != 2 || o.calls != 2 {
		t.Fatal("partial admission")
	}
}
