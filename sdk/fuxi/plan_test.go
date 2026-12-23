package fuxi

import (
	"errors"
	"os"
	"strings"
	"testing"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

func example(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../examples/fuxi.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadHostPlan(t *testing.T) {
	input := example(t)
	h, err := ReadHostPlan(strings.NewReader(input), "dev", "")
	if err != nil || h.SkippedKubernetes != 1 || len(h.Units) != 2 || h.Plan.ProjectID != 7 ||
		len(h.Plan.Targets) != 2 || h.Plan.Targets[0].AgentID != 41 || h.Plan.Targets[1].AgentID != 42 {
		t.Fatalf("unexpected plan: %+v, %v", h, err)
	}
	shared := strings.Replace(input, `"agent": 42`, `"agent": 41`, 1)
	h, err = ReadHostPlan(strings.NewReader(shared), "dev", "")
	if err != nil || len(h.Units) != 2 || len(h.Plan.Targets) != 1 {
		t.Fatal("same host should be queried once")
	}
	other := strings.Replace(input, `"project": 7`, `"project": 8`, 1)
	h, err = ReadHostPlan(strings.NewReader(other), "dev", "web")
	if err != nil || h.Plan.ProjectID != 7 || len(h.Units) != 1 || h.Units[0].Name != "web" || h.SkippedKubernetes != 0 {
		t.Fatal("unit selection failed")
	}
}

func TestRejectUnsafeDeliveryPlans(t *testing.T) {
	input := example(t)
	for _, tc := range []struct{ from, to string }{
		{`"version": 1`, `"version": 2`},
		{`"version": 1`, `"version": 2, "version": 1`},
		{`"environment": "dev"`, `"environment":"dev","endpoint":"https://invalid"`},
		{`"agent": 41`, `"agent": true`},
		{`"agent": 41`, `"agent": 0`},
		{`"project": 7`, `"project": 8`},
		{`"service": "worker"`, `"service": ""`},
		{`"name": "worker"`, `"name": "web"`},
		{`"type": "vm"`, `"type": "new"`},
		{`"namespace": "demo"`, `"namespace": ""`},
		{"sha256:", "latest:"},
		{`"agent": 42, "service": "web"`, `"agent": 41, "service": "worker"`},
	} {
		s := strings.Replace(input, tc.from, tc.to, 1)
		if h, err := ReadHostPlan(strings.NewReader(s), "dev", ""); !errors.Is(err, tuxbuddy.ErrInvalidArgument) || len(h.Units) != 0 {
			t.Errorf("accepted: %s", tc.to)
		}
	}
	for _, pair := range [][2]string{{"prod", ""}, {"", "worker"}, {"dev", "api"}, {"dev", "missing"}} {
		if _, err := ReadHostPlan(strings.NewReader(input), pair[0], pair[1]); !errors.Is(err, tuxbuddy.ErrInvalidArgument) {
			t.Fatal("unexpected selection")
		}
	}
}
