package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestExactIPScopeAndAlternateSpellings(t *testing.T) {
	svc := newTestService(t, time.Minute)
	admin := seedUser(t, "ops", true)
	a := seedUser(t, "north", false)
	b := seedUser(t, "south", false)
	observer := seedUser(t, "empty", false)
	one := seedProject(t, a, model.ProjectRoleAdmin)
	two := seedProject(t, b, model.ProjectRoleAdmin)
	for i, row := range []struct {
		project uint64
		ip      string
	}{
		{one.ID, "192.0.2.7"}, {two.ID, "192.0.2.7"}, {two.ID, "192.0.2.70"}, {two.ID, "0:0:0:0:0:FFFF:192.0.2.7"},
		{one.ID, "2001:0DB8:0:0:0:0:0000:7"}, {two.ID, "2001:db8::7"}, {one.ID, "2001:db8::70"},
	} {
		rec := &model.Agent{AgentUUID: fmt.Sprintf("addr-%d", i), ProjectID: row.project, IP: row.ip, Hostname: "192.0.2.7"}
		if err := svc.repo.Create(t.Context(), rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		actor   *model.User
		ip      string
		count   int
		project uint64
	}{
		{observer, "192.0.2.7", 0, 0}, {admin, "192.0.2.7", 2, 0}, {a, "::ffff:192.0.2.7", 1, one.ID},
		{a, "192.0.2.70", 0, 0}, {b, "192.0.2.7", 2, two.ID}, {b, "::FFFF:C000:207", 2, two.ID},
		{a, "2001:db8::7", 1, one.ID}, {admin, "2001:db8::7", 2, 0}, {b, "2001:db8::70", 0, 0},
	} {
		got, err := svc.MatchAddressFor(t.Context(), tc.actor, tc.ip)
		if err != nil || len(got) != tc.count {
			t.Fatalf("ip %s got %v err %v", tc.ip, got, err)
		}
		for _, v := range got {
			if tc.project != 0 && tc.project != v.ProjectID {
				t.Fatalf("wrong scope %v", v)
			}
		}
	}
	for _, ip := range []string{"10.0.0", "%", "fe80::7%eth0", "2001:db8::/64", ""} {
		if _, err := svc.MatchAddressFor(t.Context(), admin, ip); err == nil {
			t.Fatal(ip)
		}
	}
	if _, err := svc.MatchAddressFor(t.Context(), nil, "192.0.2.7"); err == nil {
		t.Fatal("anonymous lookup")
	}
}
