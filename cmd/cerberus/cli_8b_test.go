package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/libs/core/store/migrate"
	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/hostmon"
	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/internal/scheduling"
	"github.com/hollis-labs/cerberus/internal/storage"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// Slice 8b's verbs as clients of the served routes (cli_host_write.go, cli_pipeline.go,
// cli_portfolio.go, cli_schedule.go). The end-to-end tests are main's cmd_host_write_test.go,
// cmd_pipeline_test.go and cmd_schedule_test.go, moved onto a served API; the output tests pin
// main's printers (cmd_host_write.go, cmd_component.go, cmd_host.go printCapacity,
// cmd_portfolio.go) for fixed inputs.

// hostWriteWorld serves the hosts lane in supervise mode (gate, writer, reads) over hostsYAML.
func hostWriteWorld(t *testing.T, hostsYAML string) (func() (*apiClient, error), string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), ".cerberus")
	if err := os.MkdirAll(filepath.Join(root, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	hostsPath, statePath := filepath.Join(root, "hosts.yaml"), filepath.Join(root, "state", "hosts.json")
	if err := os.WriteFile(hostsPath, []byte(hostsYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cfg := store.Config{Driver: store.DriverSQLite, SQLite: store.SQLiteConfig{Path: filepath.Join(t.TempDir(), "cerberus.db"), CreateParentDir: true}}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fsys, mroot := storage.Migrations()
	if err = migrate.Ensure(ctx, cfg, st, migrate.Source{FS: fsys, Root: mroot}); err != nil {
		t.Fatal(err)
	}
	prober, err := hostmon.NewProber(hostmon.ProbeOptions{HostsPath: hostsPath, StatePath: statePath})
	if err != nil {
		t.Fatal(err)
	}
	ms := hosts.DefaultMonitorSettings()
	samples := hosts.NewSampleStore(st)
	reads := &hostmon.Reads{Prober: prober, Store: samples, Monitor: hostmon.New(hostmon.Options{Prober: prober, Store: samples, Settings: ms}), Settings: ms}
	g := gatetest.New(t, gatetest.Options{})
	a, err := api.New(api.Options{Resources: func() ([]config.ResourceDef, error) { return nil, nil }, Home: t.TempDir(),
		Hosts: api.FileHosts{HostsPath: hostsPath, StatePath: statePath}, HostReads: reads, Gate: g.Gate,
		HostWriter: &hostmon.Writer{HostsPath: hostsPath, Gate: g.Gate, Prober: prober}})
	if err != nil {
		t.Fatal(err)
	}
	mux := a.Mux()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(libauth.WithPrincipal(r.Context(), cliKey)))
	}))
	t.Cleanup(srv.Close)
	c := &apiClient{base: srv.URL + "/api", key: "test", keyFile: "/keys/cli.key", http: srv.Client()}
	return func() (*apiClient, error) { return c, nil }, hostsPath
}

const writeHostsYAML = `version: 1
hosts:
  - name: box-a
    role: worker
    provider: homelab
  - name: box-b
    role: worker
    reach: {ssh: box-b-ssh}
`

func hostCmds(client func() (*apiClient, error)) []*cobra.Command {
	return []*cobra.Command{hostCommand(client), componentCommand(client)}
}

// main's TestHostSetNeedsAckAndRecordsHistory, over PATCH /api/hosts/{name} and its history.
func TestHostSetNeedsAckAndRecordsHistory(t *testing.T) {
	client, hostsPath := hostWriteWorld(t, writeHostsYAML)
	run := func(args ...string) (string, error) {
		out, _, err := runCLI(t, hostCmds(client), "", args...)
		return out, err
	}
	if _, err := run("host", "set", "box-a", "--label", "zone=a"); err == nil || !strings.Contains(err.Error(), "acknowledg") {
		t.Fatalf("without --ack: %v", err)
	}
	out, err := run("host", "set", "box-a", "--ack", "--label", "zone=a", "--patch", `{"declared":{"memory":"16GiB"}}`)
	if err != nil || !strings.Contains(out, "labels.zone: (unset) -> \"a\"") || !strings.Contains(out, "declared.memory") || !strings.HasPrefix(out, "host box-a: host_update (revision ") {
		t.Fatalf("set: %v\n%s", err, out)
	}
	out, err = run("host", "history", "box-a")
	if err != nil || !strings.Contains(out, "host_update") || !strings.Contains(out, "labels.zone") {
		t.Fatalf("history: %v\n%s", err, out)
	}
	out, err = run("host", "history", "box-a", "-o", "json", "--limit", "1")
	var changes []hosts.Change
	if err != nil || json.Unmarshal([]byte(out), &changes) != nil || len(changes) != 1 || changes[0].Op != "host_update" {
		t.Fatalf("history -o json: %v\n%s", err, out)
	}
	out, err = run("host", "set", "box-a", "--ack", "--owner", "ops", "--json")
	var res hostmon.WriteResult
	if err != nil || json.Unmarshal([]byte(out), &res) != nil || res.Op != "host_update" || !res.Changed {
		t.Fatalf("set --json: %v\n%s", err, out)
	}
	if _, err = run("host", "set", "box-a"); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Fatalf("an empty set: %v", err)
	}
	before, _ := os.ReadFile(hostsPath) //nolint:gosec // the test's own file
	if _, err = run("host", "set", "box-a", "--ack", "--role", "wizard"); err == nil {
		t.Fatal("bad role accepted")
	}
	if _, err = run("host", "set", "box-a", "--ack", "--role", "builder", "--revision", "stale"); err == nil || !strings.Contains(err.Error(), "revision_conflict") {
		t.Fatalf("a pinned stale revision: %v", err)
	}
	if after, _ := os.ReadFile(hostsPath); string(after) != string(before) { //nolint:gosec // the test's own file
		t.Fatal("a refused change altered hosts.yaml")
	}
	if out, err = run("host", "remove", "box-a", "--ack"); err != nil || !strings.HasPrefix(out, "host box-a: host_remove (revision ") {
		t.Fatalf("remove: %v\n%s", err, out)
	}
}

// main's TestComponentCommandsEndToEnd, over /api/components.
func TestComponentCommandsEndToEnd(t *testing.T) {
	client, _ := hostWriteWorld(t, writeHostsYAML)
	run := func(args ...string) (string, error) {
		out, _, err := runCLI(t, hostCmds(client), "", args...)
		return out, err
	}
	if _, err := run("component", "create", "--ack", "--id", "ram-1", "--kind", "ram", "--size", "8GiB", "--spare"); err != nil {
		t.Fatal(err)
	}
	out, err := run("component", "list", "--spare")
	if err != nil || !strings.Contains(out, "ram-1") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if out, err = run("component", "get", "ram-1", "-o", "json"); err != nil || !strings.Contains(out, `"id": "ram-1"`) {
		t.Fatalf("get -o json: %v\n%s", err, out)
	}
	if out, err = run("component", "update", "ram-1", "--ack", "--size", "16GiB"); err != nil || !strings.Contains(out, "size:") {
		t.Fatalf("update: %v\n%s", err, out)
	}
	if _, err = run("component", "update", "ram-1", "--ack"); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Fatalf("an empty update: %v", err)
	}
	if _, err = run("component", "move", "ram-1", "--ack", "--host", "box-a", "--slot", "dimm0"); err == nil {
		t.Fatal("box-a records no memory slots; the move must be refused")
	}
	if _, err = run("component", "move", "ram-1", "--ack", "--host", "box-a"); err == nil || !strings.Contains(err.Error(), "say where") {
		t.Fatalf("a move with no slot: %v", err)
	}
	out, err = run("component", "history", "ram-1")
	if err != nil || strings.Count(out, "component_") != 2 {
		t.Fatalf("history: %v\n%s", err, out)
	}
	if _, err = run("component", "remove", "ram-1", "--ack"); err != nil {
		t.Fatal(err)
	}
	if out, err = run("component", "list"); err != nil || out != "No components match. Components are declared in ~/.cerberus/hosts.yaml (see docs/hosts.md).\n" {
		t.Fatalf("an empty list: %v %q", err, out)
	}
}

// main's TestHostInventoryNeedsAnSSHReach, over POST /api/hosts/{name}/inventory.
func TestHostInventoryNeedsAnSSHReach(t *testing.T) {
	client, _ := hostWriteWorld(t, writeHostsYAML)
	_, _, err := runCLI(t, hostCmds(client), "", "host", "inventory", "box-a", "--ack", "--dry-run")
	if err == nil || !strings.Contains(err.Error(), "reach.ssh") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err = runCLI(t, hostCmds(client), "", "host", "inventory", "box-a", "--dry-run"); err == nil || !strings.Contains(err.Error(), "acknowledg") {
		t.Fatalf("without --ack: %v", err)
	}
}

// main's TestHostCapacityHardwareFlags, over POST /api/hosts/capacity.
func TestHostCapacityHardwareFlags(t *testing.T) {
	client, _ := hostWriteWorld(t, `version: 1
hosts:
  - name: big
    role: worker
    hardware:
      memory: {type: DDR4, total: 32GiB, slots: 4, slots_used: 2}
      disks: [{name: nvme0n1, size: 1TB, type: nvme}]
  - name: small
    role: worker
    hardware:
      memory: {type: DDR4, total: 8GiB, slots: 2, slots_used: 2}
      disks: [{name: sda, size: 500GB, type: hdd}]
`)
	run := func(args ...string) (string, error) {
		out, _, err := runCLI(t, hostCmds(client), "", args...)
		return out, err
	}
	out, err := run("host", "capacity", "--min-memory-total", "16GiB", "--free-memory-slots", "2", "--disk-type", "nvme", "--explain")
	if err != nil || !strings.Contains(out, "1 matched, 0 unknown") || !strings.Contains(out, "excluded small") {
		t.Fatalf("%v\n%s", err, out)
	}
	if out, err = run("host", "capacity", "--min-memory-total", "16GiB", "-o", "json"); err != nil || !strings.Contains(out, `"total_hosts": 2`) {
		t.Fatalf("-o json: %v\n%s", err, out)
	}
	if _, err = run("host", "capacity", "--free-slot", "nvme_m2"); err == nil || !strings.Contains(err.Error(), "kind=N") {
		t.Fatalf("a malformed --free-slot: %v", err)
	}
	if _, err = run("host", "capacity", "--free-slot", "floppy=1"); err == nil || !strings.Contains(err.Error(), "unknown storage slot kind") {
		t.Fatalf("an unknown kind: %v", err)
	}
	if _, err = run("host", "capacity", "--min-memory", "lots"); err == nil || !strings.Contains(err.Error(), "--min-memory") {
		t.Fatalf("a bad size: %v", err)
	}
}

// host plan and act check the request as main's service did before naming a route, and reach
// the Outpost action routes (observe mode here: no actions are served).
func TestHostActionsReachTheirRoutes(t *testing.T) {
	client, _ := hostWriteWorld(t, writeHostsYAML)
	for _, verb := range []string{"plan", "act"} {
		if _, _, err := runCLI(t, hostCmds(client), "", "host", verb, "box-a", "units"); err == nil || !strings.Contains(err.Error(), "observe_mode") {
			t.Fatalf("host %s: %v", verb, err)
		}
		if _, _, err := runCLI(t, hostCmds(client), "", "host", verb, "box-a", "probe"); err == nil || strings.Contains(err.Error(), "observe_mode") {
			t.Fatalf("host %s probe reached the server: %v", verb, err)
		}
	}
	// The answer is printed as main printed it: the server's JSON on one line.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args hostmon.ActionArgs
		if r.URL.Path != "/api/hosts/box-a/actions/logs/plan" || json.NewDecoder(r.Body).Decode(&args) != nil || args.Request.Unit != "web.service" || args.Request.Lines != 20 || !args.Acknowledged {
			http.Error(w, `{"code":"bad"}`, 400)
			return
		}
		_, _ = w.Write([]byte(`{"plan_hash":"h1","plan":{"lane":"admin"},"computed_by":"socket"}` + "\n"))
	}))
	t.Cleanup(srv.Close)
	c := &apiClient{base: srv.URL + "/api", key: "k", keyFile: "k", http: srv.Client()}
	out, _, err := runCLI(t, hostCmds(func() (*apiClient, error) { return c, nil }), "", "host", "plan", "box-a", "logs", "web.service", "--lines", "20", "--ack")
	if err != nil || out != `{"plan_hash":"h1","plan":{"lane":"admin"},"computed_by":"socket"}`+"\n" {
		t.Fatalf("host plan: %v %q", err, out)
	}
}

// main's printers for the writes, history, components and capacity, for fixed inputs.
func TestHostWritePrintersAreMains(t *testing.T) {
	var out bytes.Buffer
	res := hostmon.WriteResult{Op: "host_update", Kind: "host", Name: "box-a", Changed: true, Revision: "r2",
		Before: map[string]any{"role": "worker"}, After: map[string]any{"role": "builder", "labels.zone": "a"}, Backup: "hosts.yaml.bak", Warnings: []string{"w1"}}
	if err := printWrite(&out, res, false); err != nil {
		t.Fatal(err)
	}
	want := "host box-a: host_update (revision r2)\n  labels.zone: (unset) -> \"a\"\n  role: \"worker\" -> \"builder\"\n  backup: hosts.yaml.bak\n  warning: w1\n"
	if out.String() != want {
		t.Fatalf("printWrite = %q, want %q", out.String(), want)
	}
	out.Reset()
	_ = printWrite(&out, hostmon.WriteResult{Kind: "component", Name: "ram-1", Revision: "r3"}, false)
	if out.String() != "component ram-1: no change (revision r3)\n" {
		t.Fatalf("no change = %q", out.String())
	}
	out.Reset()
	at := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	_ = printHistory(&out, []hosts.Change{{Time: at, Caller: "agent/api/key:cli", Op: "component_move", Kind: "component", Name: "ram-1",
		Before: map[string]any{"location": map[string]any{"spare": true}}, After: map[string]any{"location": map[string]any{"host": "box-a", "slot": "dimm0"}}}}, false)
	want = "2026-11-30T12:00:00Z  component_move  component ram-1  by agent/api/key:cli\n    location: {\"spare\":true} -> {\"host\":\"box-a\",\"slot\":\"dimm0\"}\n"
	if out.String() != want {
		t.Fatalf("printHistory = %q, want %q", out.String(), want)
	}
	out.Reset()
	_ = printHistory(&out, nil, false)
	if out.String() != "No recorded changes.\n" {
		t.Fatalf("empty history = %q", out.String())
	}
	out.Reset()
	_ = printComponentTable(&out, []hosts.Component{
		{ID: "ram-1", Kind: "ram", Size: 16 << 30, Type: "DDR4", Speed: "3200", Location: hosts.ComponentLocation{Spare: true}},
		{ID: "ssd-1", Kind: "disk", Serial: "S1", Location: hosts.ComponentLocation{Host: "box-a", Slot: "m2-0"}},
	})
	want = "ID     KIND  SIZE     TYPE  SPEED  SERIAL  LOCATION\nram-1  ram   16.0GiB  DDR4  3200   -       spare\nssd-1  disk  -        -     -      S1      box-a/m2-0\n"
	if out.String() != want {
		t.Fatalf("printComponentTable = %q, want %q", out.String(), want)
	}
	out.Reset()
	_ = printCapacity(&out, api.CapacityResult{Total: 3, MaxStaleAge: "5m0s",
		Unknown:  []api.HostVerdict{{Name: "u", Reasons: []string{"never probed"}, NextStep: "run `cerberus host probe u`"}},
		Excluded: []api.HostVerdict{{Name: "x", Reasons: []string{"role is db", "too small"}}},
		Judged:   map[string]api.RecentFacts{"m": {Window: "15m0s", Samples: 3, Expected: 3, WorstLoadPerCore: 0.25, MinMemoryAvailable: 1 << 30, MinDiskFree: 2 << 30}},
	}, false, time.Now())
	want = "0 matched, 1 unknown, of 3 declared hosts (probe age limit 5m0s). Facts only: not ranked, nothing reserved.\n" +
		"\nunknown  u: never probed\n         run `cerberus host probe u`\n" +
		"\nexcluded x: role is db; too small\n" +
		"\nheadroom each matched host was judged on (worst sample in the window; facts, not a ranking):\n" +
		"  m: 3 of 3 samples in 15m0s, worst load/core 0.25, memory available min 1.0GiB, disk free min 2.0GiB\n"
	if out.String() != want {
		t.Fatalf("printCapacity = %q, want %q", out.String(), want)
	}
}

type fixturePipelineClient struct {
	detail *supervise.PipelineDetail
	raw    []byte
	runErr error
	calls  *int
}

func (f fixturePipelineClient) ListPipelines(context.Context) ([]supervise.PipelineInfo, error) {
	return nil, nil
}

func (f fixturePipelineClient) GetPipeline(context.Context, string) (*supervise.PipelineDetail, error) {
	return f.detail, nil
}

func (f fixturePipelineClient) RunPipeline(context.Context, string, mutationBody) (*supervise.PipelineRunResult, error) {
	if f.calls != nil {
		*f.calls++
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	return &supervise.PipelineRunResult{Success: true, Raw: f.raw}, nil
}

// main's TestPipelineRunOutput.
func TestPipelineRunOutput(t *testing.T) {
	client := fixturePipelineClient{
		detail: &supervise.PipelineDetail{Definition: config.PipelineDef{ID: "release", Name: "Release"}},
		raw:    []byte(`{"pipeline_id":"release","status":"failed","stages":[{"name":"build","status":"running","duration_ms":2000000},{"name":"verify","status":"failed","duration_ms":3000000,"error":"bad exit"},{"name":"deploy","status":"stopped","duration_ms":0}],"duration_ms":5000000,"error":"bad exit"}`),
	}
	var out bytes.Buffer
	err := runPipelineCommand(context.Background(), client, "release", &out, mutationBody{})
	if err == nil || err.Error() != "pipeline failed: bad exit" {
		t.Fatalf("error = %v", err)
	}
	want := "Pipeline: Release (release)\n\n  build                ok (2ms)\n  verify               FAILED (3ms)\n    error: bad exit\n  deploy               skipped (0s)\n\nPipeline release: failed (5ms)\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

// main's TestRefusedPipelineRunAnnouncesNothing: a refused run prints the refusal and nothing
// else.
func TestRefusedPipelineRunAnnouncesNothing(t *testing.T) {
	client := fixturePipelineClient{
		detail: &supervise.PipelineDetail{Definition: config.PipelineDef{ID: "release", Name: "Release"}},
		runErr: errors.New(`pipeline run: acknowledgment_required: exec operation "run" on "release" requires operator acknowledgment`),
	}
	var out bytes.Buffer
	if err := runPipelineCommand(context.Background(), client, "release", &out, mutationBody{}); err == nil {
		t.Fatal("refused run returned no error")
	}
	if out.Len() != 0 {
		t.Fatalf("a refused run printed %q", out.String())
	}
}

// main's TestPipelineRunSendsInvalidAndUnknownPipelinesToTheRuntime.
func TestPipelineRunSendsInvalidAndUnknownPipelinesToTheRuntime(t *testing.T) {
	for name, detail := range map[string]*supervise.PipelineDetail{
		"invalid": {ValidationError: "resolve pipeline: missing resource"},
		"unknown": nil,
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			client := fixturePipelineClient{detail: detail, runErr: errors.New("runtime refused"), calls: &calls}
			var out bytes.Buffer
			err := runPipelineCommand(context.Background(), client, "p", &out, mutationBody{})
			if calls != 1 {
				t.Fatalf("the runtime was called %d times, want 1: the attempt must be recorded", calls)
			}
			wantHint := "hint: resolve pipeline: missing resource"
			if detail == nil {
				wantHint = `hint: pipeline "p" not found in config`
			}
			if err == nil || !strings.Contains(err.Error(), "runtime refused") || !strings.Contains(err.Error(), wantHint) || out.Len() != 0 {
				t.Fatalf("output = %q, error = %v", out.String(), err)
			}
		})
	}
}

// main's TestPipelineListAndShowOutput.
func TestPipelineListAndShowOutput(t *testing.T) {
	var out bytes.Buffer
	if err := printPipelineList(&out, []supervise.PipelineInfo{{ID: "test", Name: "Test", Stages: 2, Description: "Checks"}}); err != nil {
		t.Fatal(err)
	}
	want := "ID    NAME  STAGES  DESCRIPTION\n--    ----  ------  -----------\ntest  Test  2       Checks\n"
	if out.String() != want {
		t.Fatalf("list = %q, want %q", out.String(), want)
	}
	out.Reset()
	if err := printPipelineList(&out, nil); err != nil {
		t.Fatal(err)
	}
	if out.String() != "No pipelines defined. Add pipelines to your config under the 'pipelines:' key.\n" {
		t.Fatalf("empty list = %q", out.String())
	}
	out.Reset()
	detail := &supervise.PipelineDetail{Definition: config.PipelineDef{ID: "test", Name: "Test"}, ValidationError: "no stages"}
	if err := printPipelineDetail(&out, detail); err != nil {
		t.Fatal(err)
	}
	want = "{\n  \"Description\": \"\",\n  \"ID\": \"test\",\n  \"Name\": \"Test\",\n  \"Stages\": null\n}\n"
	if out.String() != want {
		t.Fatalf("show = %q, want %q", out.String(), want)
	}
}

// main's TestPipelineRunTakesAnApproval: run takes --approval; plan plans only.
func TestPipelineRunTakesAnApproval(t *testing.T) {
	group := pipelineCommand(func() (*apiClient, error) { return nil, errors.New("unused") })
	run, _, err := group.Find([]string{"run"})
	if err != nil || run.Flags().Lookup("approval") == nil || run.Flags().Lookup("ack") == nil {
		t.Fatalf("pipeline run has no --approval: %v", err)
	}
	plan, _, err := group.Find([]string{"plan"})
	if err != nil || plan.Name() != "plan" || plan.Flags().Lookup("approval") != nil {
		t.Fatalf("pipeline plan: %v", err)
	}
}

// fakePipelines is the supervision lane's runner, recording what it was asked.
type fakePipelines struct{ last supervise.PipelineRequest }

func (f *fakePipelines) ListPipelines() ([]supervise.PipelineInfo, error) {
	return []supervise.PipelineInfo{{ID: "release", Name: "Release", Stages: 1}}, nil
}

func (f *fakePipelines) GetPipeline(id string) (*supervise.PipelineDetail, error) {
	if id != "release" {
		return nil, nil
	}
	return &supervise.PipelineDetail{Definition: config.PipelineDef{ID: "release", Name: "Release"}}, nil
}

func (f *fakePipelines) RunPipeline(_ context.Context, req supervise.PipelineRequest) (*supervise.PipelineRunResult, error) {
	f.last = req
	if req.Plan {
		return &supervise.PipelineRunResult{Success: true, Plan: nil}, nil
	}
	if !req.Acknowledged {
		return nil, &supervise.Refusal{Status: http.StatusPreconditionRequired, Code: "acknowledgment_required", Message: "a pipeline run needs --ack"}
	}
	return &supervise.PipelineRunResult{Success: true, Raw: []byte(`{"pipeline_id":"release","status":"stopped","stages":[{"name":"build","status":"stopped","duration_ms":1000000}],"duration_ms":1000000}`)}, nil
}

// The pipeline verbs over GET /api/pipelines, GET /api/pipelines/{id} and POST
// /api/pipelines/{id}/run: the list, show, an unknown pipeline, a refused and an acknowledged
// run, and plan's "no plan".
func TestPipelineVerbsOverTheAPI(t *testing.T) {
	p := &fakePipelines{}
	a, err := api.New(api.Options{Resources: func() ([]config.ResourceDef, error) { return nil, nil }, Home: t.TempDir(), Pipelines: p})
	if err != nil {
		t.Fatal(err)
	}
	client := serverFor(t, a)
	cmds := func() []*cobra.Command { return []*cobra.Command{pipelineCommand(client)} }
	out, _, err := runCLI(t, cmds(), "", "pipeline", "list")
	if err != nil || out != "ID       NAME     STAGES  DESCRIPTION\n--       ----     ------  -----------\nrelease  Release  1       \n" {
		t.Fatalf("list: %v %q", err, out)
	}
	if out, _, err = runCLI(t, cmds(), "", "pipeline", "show", "release"); err != nil || !strings.Contains(out, `"ID": "release"`) {
		t.Fatalf("show: %v %q", err, out)
	}
	if _, _, err = runCLI(t, cmds(), "", "pipeline", "show", "nope"); err == nil || err.Error() != `pipeline "nope" not found` {
		t.Fatalf("show nope: %v", err)
	}
	if out, _, err = runCLI(t, cmds(), "", "pipeline", "run", "release"); err == nil || !strings.Contains(err.Error(), "acknowledgment_required") || out != "" {
		t.Fatalf("run without --ack: %v %q", err, out)
	}
	out, _, err = runCLI(t, cmds(), "", "pipeline", "run", "release", "--ack", "--approval", "apr_1")
	if err != nil || out != "Pipeline: Release (release)\n\n  build                skipped (1ms)\n\nPipeline release: stopped (1ms)\n" || p.last.ApprovalID != "apr_1" || !p.last.Acknowledged {
		t.Fatalf("run: %v %q %+v", err, out, p.last)
	}
	if _, _, err = runCLI(t, cmds(), "", "pipeline", "plan", "release", "--ack"); err == nil || !strings.Contains(err.Error(), "returned no plan") || !p.last.Plan || !p.last.Acknowledged {
		t.Fatalf("plan: %v %+v", err, p.last)
	}
}

// portfolio health sends main's query and prints main's text projection, or the JSON.
func TestPortfolioHealthOverTheAPI(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(api.PortfolioHealthProjection{Contract: api.PortfolioHealthContract, ControllerID: "c1", GeneratedAt: "2026-11-30T12:00:00Z",
			Summary:     api.PortfolioSummary{OverallStatus: "degraded", ByStatus: map[string]int{"healthy": 1, "degraded": 1}},
			Hosts:       []api.PortfolioHostHealth{{Name: "box-a", Lifecycle: "active", Reachability: "reachable", Readiness: "ready", ReadinessSource: "probe", RollupStatus: "healthy"}},
			Projects:    []api.PortfolioProjectHealth{{ID: "shop", RollupStatus: "degraded", ResourceCounts: map[string]int{"healthy": 1, "degraded": 1}}},
			Deployments: []api.PortfolioDeploymentHealth{{ID: "web", Host: "box-a", Kind: "local_service", DesiredState: "running", ObservedState: "running", Readiness: "ready", RollupStatus: "healthy"}}})
	}))
	t.Cleanup(srv.Close)
	c := &apiClient{base: srv.URL + "/api", key: "k", keyFile: "k", http: srv.Client()}
	cmds := func() []*cobra.Command {
		return []*cobra.Command{portfolioCommand(func() (*apiClient, error) { return c, nil })}
	}
	out, _, err := runCLI(t, cmds(), "", "portfolio", "health", "--project", "shop", "--include-unsupervised=false")
	if err != nil || query != "include_unsupervised=false&mode=cached&project=shop" {
		t.Fatalf("health: %v, query %q", err, query)
	}
	want := "Portfolio Health (cerberus.portfolio.health.v1) — controller=c1 overall=degraded generated=2026-11-30T12:00:00Z\n" +
		"Hosts: 1 | Projects: 1 | Deployments: 1 (healthy=1 degraded=1 down=0 expected_stopped=0 unsupervised=0 unknown=0)\n\n" +
		"HOST   LIFECYCLE  REACHABILITY  READINESS      ROLLUP   TRANSPORT\n" +
		"box-a  active     reachable     ready (probe)  healthy  -\n\n" +
		"PROJECT  ROLLUP    HEALTHY  DEGRADED  DOWN  EXP_STOPPED  UNSUPERVISED\n" +
		"shop     degraded  1        1         0     0            0\n\n" +
		"DEPLOYMENT  PROJECT  HOST   KIND           DESIRED  OBSERVED  READINESS  ROLLUP\n" +
		"web         -        box-a  local_service  running  running   ready      healthy\n"
	if out != want {
		t.Fatalf("health:\n got %q\nwant %q", out, want)
	}
	for _, args := range [][]string{{"portfolio", "health", "-o", "json"}, {"portfolio", "health", "--json"}} {
		out, _, err = runCLI(t, cmds(), "", args...)
		var p api.PortfolioHealthProjection
		if err != nil || json.Unmarshal([]byte(out), &p) != nil || p.ControllerID != "c1" || query != "include_unsupervised=true&mode=cached" {
			t.Fatalf("%v: %v %q %q", args, err, out, query)
		}
	}
}

// main's TestScheduleCLIHelpAndNoFallback.
func TestScheduleCLIHelpAndNoFallback(t *testing.T) {
	cmd := scheduleCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetArgs([]string{"run-now", "--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte("request-id")) {
		t.Fatal(output.String())
	}
}

// main's TestScheduleCLIJSONErrorIsOneReportedDocument: here every verb is the scheduler-off
// answer, code unavailable as main's unbound service, naming the setting.
func TestScheduleCLIJSONErrorIsOneReportedDocument(t *testing.T) {
	for _, op := range scheduling.Operations {
		verb := strings.ReplaceAll(op, "_", "-")
		cmd := scheduleCommand()
		args := []string{"--json", verb}
		if op == "create" || op == "update" || op == "dry_run" {
			cmd.SetIn(strings.NewReader(`{}`))
		}
		if op == "register" {
			cmd.SetIn(strings.NewReader(`[]`))
		}
		cmd.SetArgs(args)
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		var reported *reportedCommandError
		if !errors.As(err, &reported) {
			t.Fatalf("%s: JSON error not marked as reported: %v", verb, err)
		}
		var body struct {
			Error scheduling.Error `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &body); err != nil {
			t.Fatal(stderr.String(), err)
		}
		if body.Error.Code != "unavailable" || !strings.Contains(body.Error.Message, "cerberus schedule "+verb+": the scheduler is off in this Cerberus (cerberus.scheduler.enabled)") || stdout.Len() != 0 {
			t.Fatalf("%s: %+v %q", verb, body, stdout.String())
		}
	}
	// Without --json the refusal is one prose line, through main's error print.
	cmd := scheduleCommand()
	cmd.SetArgs([]string{"list"})
	cmd.SetErr(&bytes.Buffer{})
	err := cmd.Execute()
	if err == nil || scheduling.ErrorCode(err) != "unavailable" || !strings.HasPrefix(err.Error(), "unavailable: cerberus schedule list: the scheduler is off") {
		t.Fatalf("schedule list: %v", err)
	}
}

// main's TestScheduleCLIOverLimitNeverResolvesService.
func TestScheduleCLIOverLimitNeverResolvesService(t *testing.T) {
	for _, suffix := range []string{"", "{}"} {
		called := false
		cmd := newScheduleCommand(func(*cobra.Command) (scheduling.Service, error) {
			called = true
			return scheduleOff{}, nil
		})
		cmd.SetArgs([]string{"create", "--ack", "--idempotency-key", "fixture"})
		cmd.SetIn(strings.NewReader(`{"id":"fixture"}` + strings.Repeat(" ", 1<<20) + suffix))
		err := cmd.Execute()
		if scheduling.ErrorCode(err) != "invalid" || called {
			t.Fatalf("oversized job error=%v service resolved=%v", err, called)
		}
	}
}
