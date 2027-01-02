package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	sshconn "github.com/hollis-labs/cerberus/internal/connector/ssh"
	"github.com/hollis-labs/cerberus/internal/fleetprobe"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/hostmon"
	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/pkg/resource"
)

// stageSSH plays the fleet hosts over ssh: each answers the staging's fixed commands for its
// platform and probe, and the probe command with a report. It records commands and uploads, and
// whether each upload carried the write intent.
type stageSSH struct {
	mu       sync.Mutex
	digest   string
	commands []string
	puts     []string
	intent   []bool
}

func (s *stageSSH) Exec(_ context.Context, res *resource.Resource, command string) (*sshconn.ExecResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, res.ID+": "+command)
	uname := map[string]string{"linux": "Linux", "darwin": "Darwin"}[runtime.GOOS] + " " + map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	switch {
	case strings.HasPrefix(command, `printf '%s\n' "$HOME"`):
		switch res.ID {
		case "w2-ssh":
			return &sshconn.ExecResult{Stdout: "/srv/op\n" + uname + "\n" + s.digest + "\n"}, nil
		case "w3-ssh":
			return &sshconn.ExecResult{Stdout: "/srv/op\nPlan9 mips\n"}, nil
		}
		return &sshconn.ExecResult{Stdout: "/srv/op\n" + uname + "\n"}, nil
	case strings.HasPrefix(command, "mkdir -p "):
		return &sshconn.ExecResult{}, nil
	case strings.HasPrefix(command, "chmod 755 "):
		return &sshconn.ExecResult{Stdout: s.digest + "\n"}, nil
	}
	report, _ := json.Marshal(fleetprobe.Report{Schema: fleetprobe.Schema, Host: strings.TrimSuffix(res.ID, "-ssh")})
	return &sshconn.ExecResult{Stdout: string(report)}, nil
}

func (s *stageSSH) Put(ctx context.Context, res *resource.Resource, localPath, remotePath string) (*sshconn.TransferResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts = append(s.puts, res.ID+": "+localPath+" -> "+remotePath)
	s.intent = append(s.intent, hostmon.WriteIntent(ctx))
	return &sshconn.TransferResult{}, nil
}

// fleetOf is a Fleet over its own hosts.yaml, with an ssh connector that plays the hosts and an
// executable to stage.
func fleetOf(t *testing.T, g *gatetest.World) (*hostmon.Fleet, *stageSSH) {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "cerberus")
	if err := os.WriteFile(exe, []byte("this build"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("this build"))
	ssh := &stageSSH{digest: hex.EncodeToString(sum[:])}
	path := filepath.Join(dir, "hosts.yaml")
	if err := os.WriteFile(path, []byte(`version: 1
hosts:
  - {name: w1, role: worker, reach: {ssh: w1-ssh}}
  - {name: w2, role: worker, reach: {ssh: w2-ssh}}
  - {name: w3, role: worker, reach: {ssh: w3-ssh}}
  - {name: w4, role: worker}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	prober, err := hostmon.NewProber(hostmon.ProbeOptions{HostsPath: path, StatePath: filepath.Join(dir, "hosts.json"),
		Resources: func(id string) (*config.ResourceDef, bool) {
			return &config.ResourceDef{ID: id, Name: id, Type: "server", Connector: "ssh"}, strings.HasSuffix(id, "-ssh")
		},
		SSH: func(context.Context) (hostmon.SSH, error) { return ssh, nil }})
	if err != nil {
		t.Fatal(err)
	}
	f := &hostmon.Fleet{Prober: prober, Executable: exe, LocalHost: func(hosts.Host) bool { return false }}
	if g != nil {
		f.Gate = g.Gate
	}
	return f, ssh
}

func recordedOps(g *gatetest.World) string {
	var out []string
	for _, r := range g.Records(audit.KindIntent) {
		out = append(out, r.Connector+"."+r.Operation)
	}
	return strings.Join(out, " ")
}

// GET /api/fleet/inventory answers main's inventory, recorded as the host contract's
// fleet_inventory read; an unknown host is 404. In observe mode it answers, unrecorded.
func TestFleetInventoryRoute(t *testing.T) {
	w := newHostWorld(t)
	g := gatetest.New(t, gatetest.Options{})
	a := w.api(t, g)
	f, _ := fleetOf(t, g)
	a.o.Fleet = f
	code, body := get(t, a, "GET", "/api/fleet/inventory?hosts=w1,w2&refresh=true")
	var inv hostmon.FleetInventory
	if code != 200 || json.Unmarshal([]byte(body), &inv) != nil || inv.Schema != hostmon.FleetInventorySchema || len(inv.Hosts) != 2 || inv.Hosts[0].Status != hostmon.FleetHostOK {
		t.Fatalf("inventory: %d %s", code, body)
	}
	if !strings.Contains(recordedOps(g), "host.fleet_inventory") {
		t.Fatalf("not recorded: %s", recordedOps(g))
	}
	if code, body := get(t, a, "GET", "/api/fleet/inventory?hosts=nope"); code != 404 || !strings.Contains(body, "nope") {
		t.Fatalf("unknown host: %d %s", code, body)
	}
	observe := w.api(t, nil)
	observe.o.Fleet = f
	if code, body := get(t, observe, "GET", "/api/fleet/inventory?role=worker"); code != 200 || !strings.Contains(body, `"name":"w4"`) {
		t.Fatalf("observe mode: %d %s", code, body)
	}
	none := w.api(t, nil)
	if code, body := get(t, none, "GET", "/api/fleet/inventory"); code != http.StatusServiceUnavailable || !strings.Contains(body, "fleet_unavailable") {
		t.Fatalf("no fleet: %d %s", code, body)
	}
}

// GET /api/hosts/_fleet_snapshot refuses a bad page before anything is recorded (main's 400s), and
// answers a page recorded as fleet_snapshot.
func TestFleetSnapshotRoute(t *testing.T) {
	w := newHostWorld(t)
	g := gatetest.New(t, gatetest.Options{})
	a := w.api(t, g)
	for _, query := range []string{"offset=no", "limit=1.2", "offset=-1", "limit=101"} {
		if code, body := get(t, a, "GET", "/api/hosts/_fleet_snapshot?"+query); code != 400 || !strings.Contains(body, `"code":"invalid_args"`) {
			t.Fatalf("%s: %d %s", query, code, body)
		}
	}
	if ops := recordedOps(g); ops != "" {
		t.Fatalf("a refused page was recorded: %s", ops)
	}
	code, body := get(t, a, "GET", "/api/hosts/_fleet_snapshot?limit=2")
	var snap hostmon.FleetSnapshot
	if code != 200 || json.Unmarshal([]byte(body), &snap) != nil || snap.Schema != hostmon.FleetSnapshotSchema || len(snap.Hosts) != 2 || snap.NextOffset == nil {
		t.Fatalf("snapshot: %d %s", code, body)
	}
	if *w.probes != 0 {
		t.Fatal("the snapshot probed a host")
	}
	if !strings.Contains(recordedOps(g), "host.fleet_snapshot") {
		t.Fatalf("not recorded: %s", recordedOps(g))
	}
}

// POST /api/fleet/stage-probe is a gated write: without acknowledgment nothing runs; with it, the
// probe is uploaded to the hosts that need it with the write intent, the others are current or
// skipped, and the call is recorded as fleet_stage_probe, acknowledged. Observe mode stages
// nothing.
func TestFleetStageProbeIsAGatedWrite(t *testing.T) {
	w := newHostWorld(t)
	g := gatetest.New(t, gatetest.Options{})
	a := w.api(t, g)
	f, ssh := fleetOf(t, g)
	a.o.Fleet = f

	if code, body := send(t, a, apiKey, "POST", "/api/fleet/stage-probe", `{"role":"worker"}`); code != http.StatusConflict || !strings.Contains(body, `"code":"acknowledgment_required"`) {
		t.Fatalf("without ack: %d %s", code, body)
	}
	if len(ssh.commands) != 0 || len(ssh.puts) != 0 {
		t.Fatalf("ran without ack: %v %v", ssh.commands, ssh.puts)
	}
	if code, body := send(t, a, apiKey, "POST", "/api/fleet/stage-probe", `{"acknowledged":true,"bogus":1}`); code != 400 {
		t.Fatalf("unknown field: %d %s", code, body)
	}

	code, body := send(t, a, apiKey, "POST", "/api/fleet/stage-probe", `{"role":"worker","acknowledged":true}`)
	var res []hostmon.FleetStageResult
	if code != 200 || json.Unmarshal([]byte(body), &res) != nil || len(res) != 4 {
		t.Fatalf("stage: %d %s", code, body)
	}
	want := map[string]string{"w1": "staged", "w2": "current", "w3": "skipped", "w4": "skipped"}
	for _, r := range res {
		if r.Status != want[r.Name] {
			t.Errorf("%s: %s (%s), want %s", r.Name, r.Status, r.Reason, want[r.Name])
		}
	}
	if len(ssh.puts) != 1 || !strings.HasPrefix(ssh.puts[0], "w1-ssh: "+f.Executable+" -> /srv/op/.local/share/cerberus/fleet-probe/cerberus.staging") || !ssh.intent[0] {
		t.Fatalf("uploads %v, write intent %v", ssh.puts, ssh.intent)
	}
	var staged bool
	for _, r := range g.Records(audit.KindIntent) {
		staged = staged || (r.Connector == "host" && r.Operation == hostmon.OpFleetStageProbe && r.Acknowledged)
	}
	ok := false
	for _, r := range g.Records(audit.KindOutcome) {
		ok = ok || (r.Operation == hostmon.OpFleetStageProbe && r.OutcomeCode == audit.OutcomeOK)
	}
	if !staged || !ok {
		t.Fatalf("not recorded as an acknowledged fleet_stage_probe: %s", recordedOps(g))
	}
	if code, body := send(t, a, apiKey, "POST", "/api/fleet/stage-probe", `{"hosts":"nope","acknowledged":true}`); code != 404 {
		t.Fatalf("unknown host: %d %s", code, body)
	}

	observe := w.api(t, nil)
	observe.o.Fleet, _ = fleetOf(t, nil)
	if code, body := send(t, observe, apiKey, "POST", "/api/fleet/stage-probe", `{"acknowledged":true}`); code != http.StatusConflict || !strings.Contains(body, `"code":"observe_mode"`) {
		t.Fatalf("observe mode: %d %s", code, body)
	}
}

func TestFleetSSHWriteGate(t *testing.T) {
	w := newHostWorld(t)
	g := gatetest.New(t, gatetest.Options{})
	a := w.api(t, g)
	a.o.Fleet, _ = fleetOf(t, g)
	for body, want := range map[string]int{`{}`: 409, `{"acknowledged":true,"host":"sample"}`: 400, `{"acknowledged":true,"hosts":" , "}`: 400, `{"acknowledged":true}`: 400} {
		if code, msg := send(t, a, apiKey, "POST", "/api/fleet/ssh/sync", body); code != want {
			t.Fatalf("%s: %d %s", body, code, msg)
		}
	}
	if !strings.Contains(recordedOps(g), "host.fleet_ssh_sync") {
		t.Fatal(recordedOps(g))
	}
}
