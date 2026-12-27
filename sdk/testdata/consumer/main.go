// Standalone consumer for the cross-process contract test. It is built from
// sdk/go.mod with GOWORK=off, independently of the service's module graph.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	nns "github.com/oekit/nns/client"
	"github.com/oekit/registry"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/fuxi"
	"github.com/tuxbuddy/manage-service/sdk/rpc"
)

func main() {
	if err := check(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func check() error {
	if len(os.Args) != 5 {
		return tuxbuddy.ErrInvalidArgument
	}
	port, err := strconv.Atoi(os.Args[1])
	if err != nil || port <= 0 || port > 65535 {
		return tuxbuddy.ErrInvalidArgument
	}
	project, err := strconv.ParseInt(os.Args[3], 10, 64)
	if err != nil || project <= 0 {
		return tuxbuddy.ErrInvalidArgument
	}
	agent, err := strconv.ParseInt(os.Args[4], 10, 64)
	if err != nil || agent <= 0 {
		return tuxbuddy.ErrInvalidArgument
	}
	sc := nns.New(nns.WithStaticInstances(rpc.DiscoveryName, []registry.Instance{{Service: rpc.DiscoveryName, IP: "127.0.0.1", Port: port}}))
	defer func() { _ = sc.Close(context.Background()) }()
	c, err := rpc.NewClient(rpc.WithNNS(sc), rpc.WithAPIKeySource(tuxbuddy.APIKeyFile(os.Args[2])))
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	gate, err := fuxi.NewGate(c, "dev", project)
	if err != nil {
		return err
	}
	spec := fmt.Sprintf(`{"version":1,"environment":"dev","units":[{"name":"worker","kind":"backend","digest":"sha256:%s","target":{"type":"vm","project":%d,"agent":%d,"service":"worker","agent_uuid":"agent-one","cluster_id":9,"arch":"arm64"}}]}`, strings.Repeat("a", 64), project, agent)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, err := gate.Check(tuxbuddy.WithRequestID(ctx, "external-consumer"), strings.NewReader(spec), "worker")
	if err != nil {
		return err
	}
	if !report.ReadyAt(time.Now()) || len(report.Results) != 1 || report.Results[0].AgentID != agent {
		return tuxbuddy.ErrNotReady
	}
	if _, err = c.GetAgent(ctx, project, agent); !errors.Is(err, tuxbuddy.ErrForbidden) {
		return tuxbuddy.ErrInvalidResponse
	}
	return nil
}
