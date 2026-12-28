package k8s

import (
	"context"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A current resource ID cannot prove historical ownership. Exercise the actual
// ingestion + project join separately from the C04 offline review fixtures.
func TestCurrentInventoryCannotAuthorizeHistoricalJump(t *testing.T) {
	svc, agent := setup(t)
	ctx := context.Background()
	report := sampleReport()
	report.Containers = report.Containers[:1]
	repo := dao.NewK8sResourceRepository()

	ingest := func() {
		t.Helper()
		if n, err := svc.Ingest(ctx, agent.ID, report); err != nil || n != 2 {
			t.Fatalf("ingest: rows=%d err=%v", n, err)
		}
	}
	lookup := func(project uint64, cid, wantPod string) {
		t.Helper()
		scope := []uint64{project}
		id := "container-" + agent.AgentUUID + "-" + cid
		detail, err := repo.GetByResourceID(ctx, id, scope)
		if err != nil {
			t.Fatal(err)
		}
		list, err := repo.ListScoped(ctx, scope, KindContainer, 10)
		if err != nil {
			t.Fatal(err)
		}
		if wantPod == "" {
			if detail != nil {
				t.Fatalf("unexpected detail in project %d", project)
			}
			for _, row := range list {
				if row.ResourceID == id {
					t.Fatal("out-of-scope item in list")
				}
			}
			return
		}
		if detail == nil || len(list) != 1 || list[0].ResourceID != id || detail.ProjectID != project {
			t.Fatalf("wrong scoped result for %d/%s", project, cid)
		}
		for _, row := range []*dao.K8sResourceRow{detail, list[0]} {
			if labels := UnmarshalLabels(row.LabelsJSON); labels["pod.uid"] != wantPod || labels["host_id"] != agent.AgentUUID {
				t.Fatal("unexpected ownership")
			}
		}
	}

	ingest()
	lookup(1, "c-aaa", "pod-uid-1")
	lookup(2, "c-aaa", "")
	// A project move changes the visible inventory immediately, even before
	// another collection. It must not also transfer historical evidence.
	if err := db.GetDB().WithContext(ctx).Model(&model.Agent{}).Where("id = ?", agent.ID).
		Update("project_id", 2).Error; err != nil {
		t.Fatal(err)
	}
	lookup(1, "c-aaa", "")
	lookup(2, "c-aaa", "pod-uid-1")

	// Same namespace, name, image and agent. A replacement is a different Pod.
	report.Containers[0].ID = "c-new"
	report.Containers[0].PodUID = "pod-recreated"
	ingest()
	lookup(2, "c-aaa", "")
	lookup(1, "c-new", "")
	lookup(2, "c-new", "pod-recreated")
}
