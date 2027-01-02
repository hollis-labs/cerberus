package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/substrate/boot"

	"github.com/hollis-labs/cerberus/internal/fleetaudit"
	"github.com/hollis-labs/cerberus/internal/fleetprobe"
	"github.com/hollis-labs/cerberus/internal/hostmon"
)

// fleetServer answers the fleet routes the way the serving Cerberus does, with inv as the
// inventory, and records each request and body.
func fleetServer(t *testing.T, inv hostmon.FleetInventory) (func() (*apiClient, error), *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		switch r.URL.Path {
		case "/api/fleet/ssh/check", "/api/fleet/ssh/sync", "/api/fleet/ssh/plan":
			_, _ = io.WriteString(w, `{"ok":2,"failures":[]}`)
		case "/api/fleet/inventory":
			_ = json.NewEncoder(w).Encode(inv)
		case "/api/fleet/stage-probe":
			_ = json.NewEncoder(w).Encode([]hostmon.FleetStageResult{{Name: "w1", Status: "staged"}, {Name: "w2", Status: "skipped", Reason: "no reach.ssh"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client := func() (*apiClient, error) {
		return &apiClient{base: srv.URL + "/api", key: "test", keyFile: "test.key", http: srv.Client()}, nil
	}
	return client, &seen
}

func fleetFixture() hostmon.FleetInventory {
	behind := 30
	return hostmon.FleetInventory{Schema: hostmon.FleetInventorySchema, Duration: "1.2s", Drift: []fleetprobe.Drift{}, Hosts: []hostmon.FleetHost{
		{Name: "hub", Role: "hub", Status: hostmon.FleetHostOK, Report: &fleetprobe.Report{Host: "hub", Services: []fleetprobe.Service{
			{Kind: fleetprobe.KindSystemdUser, Name: "u-app", ResourceID: "app", Artifact: &fleetprobe.Artifact{Kind: fleetprobe.ArtifactGo, Path: "/srv/bin/app",
				Go:       &fleetprobe.GoBuild{Module: "example.invalid/org/app", Revision: "0123456789abcdef", Modified: true},
				Upstream: &fleetprobe.Upstream{Branch: "origin/main", Behind: &behind, Merged: []fleetprobe.MergedPR{{Number: 7}}}}},
			{Kind: fleetprobe.KindContainer, Name: "db", Image: &fleetprobe.Image{Ref: "postgres:17"}},
		}}},
		{Name: "w1", Role: "worker", Status: hostmon.FleetHostNoProbe, Reason: "no probe staged on the host"},
	}}
}

func runFleet(t *testing.T, cmd interface {
	SetArgs([]string)
	SetOut(io.Writer)
	SetErr(io.Writer)
	ExecuteContext(context.Context) error
}, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

// fleet inventory reads GET /api/fleet/inventory with main's query and prints main's tables:
// the hosts, then each service's build, flags and commits behind, --issues keeping the rows
// with a flag or commits behind.
func TestFleetInventoryVerb(t *testing.T) {
	client, seen := fleetServer(t, fleetFixture())
	out, err := runFleet(t, fleetInventoryCommand(client), "--host", "hub,w1", "--role", "hub", "--refresh", "--issues")
	if err != nil {
		t.Fatal(err)
	}
	if got := (*seen)[0]; !strings.HasPrefix(got, "GET /api/fleet/inventory?hosts=hub%2Cw1&refresh=true&role=hub") {
		t.Fatalf("request %q", got)
	}
	for _, want := range []string{"fleet inventory · 2 hosts · 1.2s", "HOST  ROLE    STATUS    SERVICES  BINARIES  NOTE",
		"w1    worker  no_probe  -         -         no probe staged on the host", "org/app@0123456789ab", "dirty", "30 (#7)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "postgres:17") {
		t.Errorf("--issues kept a row with no flag:\n%s", out)
	}
	out, err = runFleet(t, fleetInventoryCommand(client), "--json")
	var inv hostmon.FleetInventory
	if err != nil || json.Unmarshal([]byte(out), &inv) != nil || inv.Schema != hostmon.FleetInventorySchema {
		t.Fatalf("--json: %v %s", err, out)
	}
}

// fleet stage-probe refuses without --ack before calling anything (main's message), and with it
// posts the selection acknowledged and prints main's table.
func TestFleetStageProbeVerb(t *testing.T) {
	client, seen := fleetServer(t, fleetFixture())
	if _, err := runFleet(t, fleetStageProbeCommand(client), "--host", "w1"); err == nil || !strings.Contains(err.Error(), "pass --ack to proceed") || len(*seen) != 0 {
		t.Fatalf("without --ack: %v %v", err, *seen)
	}
	out, err := runFleet(t, fleetStageProbeCommand(client), "--host", "w1", "--host", "w2", "--ack")
	if err != nil {
		t.Fatal(err)
	}
	if got := (*seen)[0]; got != `POST /api/fleet/stage-probe {"hosts":"w1,w2","acknowledged":true}` {
		t.Fatalf("request %q", got)
	}
	if !strings.Contains(out, "HOST  STATUS   REASON") || !strings.Contains(out, "w1    staged   -") || !strings.Contains(out, "w2    skipped  no reach.ssh") {
		t.Fatalf("output:\n%s", out)
	}
}

// fleet audit takes a fresh inventory, reports main's findings, keeps the IDs in --state-dir and
// runs --notify-command only when something is new.
func TestFleetAuditVerb(t *testing.T) {
	client, seen := fleetServer(t, fleetFixture())
	ctx := context.Background()
	started, err := boot.StartWith(ctx, substrateApp, pickModules(readOnlyModules), substrateConfigJSON, boot.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = started.Stop(ctx) })
	c := &cerberus{app: started.App, home: t.TempDir()}
	state := filepath.Join(t.TempDir(), "fleet-audit")
	notified := filepath.Join(t.TempDir(), "notified")
	args := []string{"--state-dir", state, "--descriptor-dir", t.TempDir(), "--notify-command", `cat > ` + notified + `; echo "$FLEET_AUDIT_SUBJECT" >> ` + notified}

	out, err := runFleet(t, c.fleetAuditCommand(client), args...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains((*seen)[0], "refresh=true") {
		t.Fatalf("the audit did not refresh: %q", (*seen)[0])
	}
	for _, want := range []string{"fleet audit · 2 hosts · 3 findings (1 high, 0 medium, 2 low) · 3 new · 0 resolved", "dirty_build", "no_probe"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	msg, err := os.ReadFile(notified) //nolint:gosec // the test's own file
	if err != nil || !strings.Contains(string(msg), "fleet audit: 3 new finding(s)") || !strings.Contains(string(msg), "state in "+state) {
		t.Fatalf("notify: %v %s", err, msg)
	}
	if rerr := os.Remove(notified); rerr != nil {
		t.Fatal(rerr)
	}

	out, err = runFleet(t, c.fleetAuditCommand(client), append(args, "--json")...)
	var rep fleetaudit.Report
	if err != nil || json.Unmarshal([]byte(out), &rep) != nil || rep.Schema != fleetaudit.Schema || len(rep.Findings) != 3 {
		t.Fatalf("second run: %v %s", err, out)
	}
	for _, f := range rep.Findings {
		if f.New {
			t.Errorf("finding %s is new on the second run", f.ID)
		}
	}
	if _, err := os.Stat(notified); !os.IsNotExist(err) {
		t.Fatal("the notify command ran with nothing new")
	}
	reports, _ := os.ReadDir(filepath.Join(state, "reports"))
	if len(reports) == 0 {
		t.Fatal("no report kept")
	}
}

func TestFleetSSHVerbs(t *testing.T) {
	client, seen := fleetServer(t, fleetFixture())
	if _, err := runFleet(t, fleetSSHCommand(client), "sync"); err == nil || len(*seen) != 0 {
		t.Fatal("unacknowledged sync")
	}
	for _, action := range []string{"plan", "sync", "check"} {
		args := []string{action, "--host", "alpha", "beta", "--json"}
		if action == "sync" {
			args = append(args, "--ack")
		}
		out, err := runFleet(t, fleetSSHCommand(client), args...)
		if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, `"ok":2`) {
			t.Fatalf("%s %v", out, err)
		}
		req := (*seen)[len(*seen)-1]
		if !strings.HasPrefix(req, "POST /api/fleet/ssh/"+action+" ") || !strings.Contains(req, `"hosts":"alpha,beta"`) || strings.Contains(req, `"acknowledged":true`) != (action == "sync") {
			t.Fatal(req)
		}
	}
}
