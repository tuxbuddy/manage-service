// Command tuxbuddy-preflight performs one read-only host preflight.
// Exit codes: 0 ready, 2 blocked, 1 invalid input or unavailable evidence.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/fuxi"
	"github.com/tuxbuddy/manage-service/sdk/internal/planjson"
)

// Release builds inject this variable. go install uses module build info.
var version string

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "dev"
}

const help = `tuxbuddy-preflight -project 7 -agents 41,42
tuxbuddy-preflight -plan hosts.json
tuxbuddy-preflight -fuxi delivery.json [-unit worker]
Read JSON from stdin with -plan - or -fuxi -. Use -version for build information.
Set TUXBUDDY_URL and one of TUXBUDDY_API_KEY_FILE or TUXBUDDY_API_KEY.
A legacy TUXBUDDY_TOKEN must be a Manage service API key. Fuxi mode also
requires FUXI_TARGET_ENV. TUXBUDDY_CA_FILE selects a private PEM trust bundle.
Only use -loopback-http for a local port forward.
Exit 0 = hosts ready, 2 = hosts blocked, 1 = input, authentication or service error.
This check excludes Kubernetes, image verification and deployment receipts.
`

type options struct {
	plan, delivery, unit, agents string
	project                      int64
	loopback, showVersion        bool
}

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("tuxbuddy-preflight", flag.ContinueOnError)
	// Never echo unknown arguments. Someone may have pasted a key.
	f.SetOutput(io.Discard)
	f.StringVar(&o.plan, "plan", "", "host plan file")
	f.StringVar(&o.delivery, "fuxi", "", "delivery plan file")
	f.StringVar(&o.unit, "unit", "", "one Fuxi host unit")
	f.StringVar(&o.agents, "agents", "", "agent IDs")
	f.Int64Var(&o.project, "project", 0, "project ID")
	f.BoolVar(&o.loopback, "loopback-http", false, "allow local loopback")
	f.BoolVar(&o.showVersion, "version", false, "print version")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	modes := 0
	if o.delivery != "" {
		modes++
	}
	if o.plan != "" {
		modes++
	}
	if o.agents != "" || o.project != 0 {
		modes++
	}
	if o.showVersion {
		modes++
	}
	if f.NArg() != 0 || modes != 1 || (o.unit != "" && o.delivery == "") {
		return o, tuxbuddy.ErrInvalidArgument
	}
	return o, nil
}

type envFunc func(string) string

func (o options) hosts(in io.Reader, env envFunc) (fuxi.HostPlan, error) {
	var h fuxi.HostPlan
	if o.agents != "" || o.project != 0 {
		if len(o.agents) > 2048 {
			return h, tuxbuddy.ErrInvalidArgument
		}
		h.Plan.ProjectID = o.project
		for raw := range strings.SplitSeq(o.agents, ",") {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || strconv.FormatInt(id, 10) != raw {
				return h, tuxbuddy.ErrInvalidArgument
			}
			h.Plan.Targets = append(h.Plan.Targets, tuxbuddy.Target{AgentID: id})
		}
		return h, h.Plan.Validate()
	}
	file := o.plan
	if o.delivery != "" {
		file = o.delivery
	}
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return h, tuxbuddy.ErrInvalidArgument
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	if o.delivery != "" {
		return fuxi.ReadHostPlan(in, env("FUXI_TARGET_ENV"), o.unit)
	}
	if err := planjson.Decode(in, &h.Plan); err != nil {
		return h, tuxbuddy.ErrInvalidArgument
	}
	return h, h.Plan.Validate()
}

func client(o options, env envFunc) (*tuxbuddy.Client, error) {
	opts := []tuxbuddy.Option{tuxbuddy.WithMaxAttempts(2)}
	if file := env("TUXBUDDY_CA_FILE"); file != "" {
		opts = append(opts, tuxbuddy.WithCAFile(file))
	}
	if o.loopback {
		opts = append(opts, tuxbuddy.WithLoopbackHTTP())
	}
	key, legacy, file := env("TUXBUDDY_API_KEY"), env("TUXBUDDY_TOKEN"), env("TUXBUDDY_API_KEY_FILE")
	switch {
	case file != "" && key == "" && legacy == "":
		opts = append(opts, tuxbuddy.WithAPIKeySource(tuxbuddy.APIKeyFile(file)))
	case file == "" && key != "" && legacy == "":
		opts = append(opts, tuxbuddy.WithAPIKey(key))
	case file == "" && key == "" && legacy != "":
		opts = append(opts, tuxbuddy.WithAPIKey(legacy))
	default:
		return nil, tuxbuddy.ErrCredential
	}
	return tuxbuddy.NewClient(env("TUXBUDDY_URL"), opts...)
}

type result struct {
	AgentID int64           `json:"agent_id"`
	Reason  tuxbuddy.Reason `json:"reason"`
}

type output struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
	Ready         bool            `json:"ready"`
	Error         string          `json:"error,omitempty"`
	Status        int             `json:"http_status,omitempty"`
	Code          int             `json:"code,omitempty"`
	TraceID       string          `json:"trace_id,omitempty"`
	Environment   string          `json:"environment,omitempty"`
	ProjectID     int64           `json:"project_id,omitempty"`
	ObservedAt    int64           `json:"observed_at,omitempty"`
	CheckedAt     int64           `json:"checked_at,omitempty"`
	ValidUntil    int64           `json:"valid_until,omitempty"`
	Results       []result        `json:"results,omitempty"`
	Units         []fuxi.HostUnit `json:"host_units,omitempty"`
	Skipped       int             `json:"skipped_kubernetes,omitempty"`
}

func category(err error) string {
	switch {
	case errors.Is(err, tuxbuddy.ErrInvalidArgument):
		return "invalid_argument"
	case errors.Is(err, tuxbuddy.ErrCredential):
		return "credential"
	case errors.Is(err, tuxbuddy.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, tuxbuddy.ErrForbidden):
		return "forbidden"
	case errors.Is(err, tuxbuddy.ErrNotFound):
		return "not_found"
	case errors.Is(err, tuxbuddy.ErrInvalidResponse):
		return "invalid_response"
	case errors.Is(err, tuxbuddy.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	default:
		return "unavailable"
	}
}

func run(ctx context.Context, args []string, env envFunc, in io.Reader, out io.Writer) int {
	reply := output{SchemaVersion: 1, Kind: "host_preflight"}
	send := func(rc int) int {
		if json.NewEncoder(out).Encode(reply) != nil {
			return 1
		}
		return rc
	}
	fail := func(err error) int {
		reply.Error = category(err)
		var e *tuxbuddy.Error
		if errors.As(err, &e) {
			reply.Status = e.Status
			reply.Code = e.Code
			reply.TraceID = e.TraceID
		}
		return send(1)
	}
	o, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		_, _ = io.WriteString(out, help)
		return 0
	}
	if err != nil {
		return fail(tuxbuddy.ErrInvalidArgument)
	}
	if o.showVersion {
		_, _ = fmt.Fprintln(out, buildVersion())
		return 0
	}
	h, err := o.hosts(in, env)
	if err != nil {
		return fail(err)
	}
	c, err := client(o, env)
	if err != nil {
		return fail(err)
	}
	report, err := tuxbuddy.Preflight(ctx, c, h.Plan)
	if err != nil && !errors.Is(err, tuxbuddy.ErrNotReady) {
		return fail(err)
	}
	reply.Environment, reply.ProjectID, reply.Units, reply.Skipped = h.Environment, report.ProjectID, h.Units, h.SkippedKubernetes
	reply.ObservedAt, reply.CheckedAt, reply.ValidUntil = report.ObservedAt, report.CheckedAt, report.ValidUntil
	for _, v := range report.Results {
		reply.Results = append(reply.Results, result{AgentID: v.AgentID, Reason: v.Reason})
	}
	if err != nil {
		return send(2)
	}
	if !report.ReadyAt(time.Now()) {
		return fail(tuxbuddy.ErrInvalidResponse)
	}
	reply.Ready = true
	return send(0)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	rc := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout)
	stop()
	os.Exit(rc)
}
