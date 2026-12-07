package integration

import (
	"context"
	"testing"

	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"
)

func TestReadOnlyAliasEndpoints(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	commandService := commandsvc.NewService()
	if _, err := commandService.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	builtins, err := commandService.Builtins(ctx, e.admin)
	if err != nil || len(builtins) < 11 {
		t.Fatalf("builtins = %d err=%v", len(builtins), err)
	}
	types, err := commandService.Types(ctx, e.admin, e.project.ID)
	if err != nil || len(types) == 0 {
		t.Fatalf("types = %+v err=%v", types, err)
	}

	instanceService := instancesvc.NewService()
	cluster, err := instanceService.CreateCluster(ctx, e.admin, e.project.ID, "c1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := instanceService.AddClusterMapping(ctx, e.admin, e.project.ID, cluster.ID,
		instancesvc.ClusterMappingItem{AgentUUID: e.agent.AgentUUID}); err != nil {
		t.Fatal(err)
	}
	mappings, err := instanceService.ListClusterMappings(ctx, e.admin, e.project.ID, cluster.ID)
	if err != nil || len(mappings) != 1 || mappings[0].ClusterID != cluster.ID {
		t.Fatalf("mappings = %+v err=%v", mappings, err)
	}

	repo, err := repoapp.NewService().Create(ctx, e.admin, e.project.ID, repoapp.CreateInput{
		Name: "alias-repo", PackageFormat: "rpm", Arch: "x86_64", MirrorPath: "/alias",
	})
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := repoapp.NewService().DistributionNodes(ctx, e.admin, repo.ID)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("distribution nodes = %+v err=%v", nodes, err)
	}
}
