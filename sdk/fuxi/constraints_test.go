package fuxi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

type pinObserver struct{ calls int }

func (o *pinObserver) ObserveAgents(_ context.Context, q tuxbuddy.Query) (tuxbuddy.Snapshot, error) {
	o.calls++
	now := time.Now().Unix()
	return tuxbuddy.Snapshot{SchemaVersion: 1, ProjectID: q.ProjectID, ObservedAt: now, Items: []tuxbuddy.Observation{{ID: 41, ProjectID: 7, ClusterID: 2, AgentUUID: "node-a", Arch: "x86_64", Status: "allowed", Online: true, AgentInstalled: true, LastSeenAt: now}}}, nil
}

func TestHostPinsAndBoundGate(t *testing.T) {
	in := example(t)
	observer := new(pinObserver)
	g, err := NewGate(observer, "dev", 7)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		fields string
		reason tuxbuddy.Reason
	}{
		{`"cluster_id":2,"arch":"amd64","agent_uuid":"node-a"`, tuxbuddy.Ready},
		{`"arch":"arm64"`, tuxbuddy.WrongArch}, {`"agent_uuid":"other"`, tuxbuddy.WrongIdentity},
		{`"cluster_id":77`, tuxbuddy.WrongCluster},
	} {
		s := strings.Replace(in, `"agent": 41`, `"agent": 41,`+tc.fields, 1)
		r, err := g.Check(t.Context(), strings.NewReader(s), "worker")
		if len(r.Results) != 1 || r.Results[0].Reason != tc.reason || r.ReadyAt(time.Now()) != (tc.reason == tuxbuddy.Ready) || (tc.reason != tuxbuddy.Ready && !errors.Is(err, tuxbuddy.ErrNotReady)) {
			t.Fatal(tc.fields, err)
		}
	}
	data, err := os.ReadFile("../examples/bindings.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ReadBindings(strings.NewReader(string(data)), "dev")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewBoundGate(observer, "prod", 7, b); !errors.Is(err, tuxbuddy.ErrForbidden) {
		t.Fatal(err)
	}
	bound, err := NewBoundGate(observer, "dev", 7, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = bound.Check(t.Context(), strings.NewReader(in), "worker"); err != nil {
		t.Fatal(err)
	}
	before := observer.calls
	for _, s := range []string{
		strings.Replace(in, `"agent": 41`, `"agent": 88`, 1),
		strings.Replace(in, `"agent": 41`, `"agent": 41, "arch":"arm64"`, 1),
		strings.Replace(in, `"agent": 41`, `"agent": 41, "agent_uuid":"other"`, 1),
		strings.Replace(in, `"agent": 41`, `"agent": 41, "cluster_id":3`, 1),
	} {
		if _, err = bound.Check(t.Context(), strings.NewReader(s), "worker"); !errors.Is(err, tuxbuddy.ErrForbidden) {
			t.Fatal(err)
		}
	}
	if observer.calls != before {
		t.Fatal("untrusted plan reached upstream")
	}
	for _, bad := range []string{"{}", strings.Replace(string(data), "node-b", "node-a", 1), strings.Replace(string(data), "node-a", "", 1), strings.Replace(string(data), "dev", "prod", 1)} {
		if _, err = ReadBindings(strings.NewReader(bad), "dev"); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Fatal("bad binding accepted")
		}
	}
}

func TestSharedHostPinConflicts(t *testing.T) {
	s := strings.Replace(example(t), `"agent": 42`, `"agent": 41, "arch":"aarch64"`, 1)
	h, err := ReadHostPlan(strings.NewReader(s), "dev", "worker")
	if err != nil || len(h.Plan.Targets) != 1 || h.Plan.Targets[0].Arch != "arm64" {
		t.Fatal(h, err)
	}
	for _, fields := range []string{`"arch":"amd64"`, `"agent_uuid":""`, `"cluster_id":0`, `"arch":""`, `"agent_uuid":"invalid uuid"`, `"cluster_id":-7`} {
		bad := strings.Replace(s, `"agent": 41`, `"agent": 41, `+fields, 1)
		if _, err := ReadHostPlan(strings.NewReader(bad), "dev", ""); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Fatal(fields)
		}
	}
	if _, err := ReadHostPlan(strings.NewReader(strings.Replace(s, `"type": "k8s"`, `"type": "k8s","arch":"arm64"`, 1)), "dev", ""); err == nil {
		t.Fatal("host-only pin on kubernetes")
	}
}

func TestBatchDeliveryPreservesLegacyLimits(t *testing.T) {
	var rows []string
	for i := 1; i <= 102; i++ {
		p := int64(7)
		if i == 2 {
			p = 8
		}
		rows = append(rows, fmt.Sprintf(`{"name":"u%d","kind":"backend","digest":"sha256:%s","target":{"type":"vm","project":%d,"agent":%d,"service":"worker"}}`, i, strings.Repeat("a", 64), p, i))
	}
	s := `{"version":1,"environment":"dev","units":[` + strings.Join(rows, ",") + `]}`
	d, err := ReadDelivery(strings.NewReader(s), "dev", "")
	if err != nil || len(d.Projects) != 2 || len(d.Projects[0].Plan.Targets) != 101 || d.Projects[1].Plan.Targets[0].AgentID != 2 {
		t.Fatal(err)
	}
	for _, in := range []string{s, strings.Replace(s, `"project":8`, `"project":7`, 1)} {
		if _, err := ReadHostPlan(strings.NewReader(in), "dev", ""); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Fatal("legacy path accepted mixed/large delivery")
		}
	}
}
