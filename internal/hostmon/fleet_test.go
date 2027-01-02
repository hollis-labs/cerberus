package hostmon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/hollis-labs/cerberus/internal/config"
	sshconn "github.com/hollis-labs/cerberus/internal/connector/ssh"
	"github.com/hollis-labs/cerberus/internal/fleetprobe"
	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/pkg/resource"
)

// Main's fleet_inventory_test.go, moved with the code.

func TestFleetProbeCommandQuotesBinDirs(t *testing.T) {
	cmd := fleetProbeCommand([]string{"/opt/my tools/bin", "/x'y"})
	if !strings.Contains(cmd, `--bin-dir '/opt/my tools/bin'`) || !strings.Contains(cmd, `--bin-dir '/x'\''y'`) {
		t.Fatalf("command = %s", cmd)
	}
	if !strings.Contains(cmd, "--no-registry") || !strings.Contains(cmd, noProbeMarker) || !strings.Contains(cmd, fleetProbeRel) {
		t.Fatalf("command = %s", cmd)
	}
}

func TestSelectFleetHosts(t *testing.T) {
	all := []hosts.Host{{Name: "w2", Role: "worker"}, {Name: "hub", Role: "hub"}, {Name: "w1", Role: "worker"}}
	got, err := selectFleetHosts(all, FleetInventoryQuery{Role: "worker"})
	if err != nil || len(got) != 2 || got[0].Name != "w1" || got[1].Name != "w2" {
		t.Fatalf("role select = %+v %v", got, err)
	}
	// Selecting by name returns exactly the named hosts, wherever they sit in the file.
	for _, names := range [][]string{{"w2"}, {"hub"}, {"w1"}, {"w1", "w2"}} {
		got, err := selectFleetHosts(all, FleetInventoryQuery{Hosts: names})
		if err != nil || len(got) != len(names) {
			t.Fatalf("select %v = %+v %v", names, got, err)
		}
		for _, h := range got {
			ok := false
			for _, n := range names {
				ok = ok || h.Name == n
			}
			if !ok {
				t.Fatalf("select %v returned %s", names, h.Name)
			}
		}
	}
	if _, err := selectFleetHosts(all, FleetInventoryQuery{Hosts: []string{"w1", "nope"}}); err == nil || !strings.Contains(err.Error(), "nope") || !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown host not refused: %v", err)
	}
}

func TestHostBinDirsLabel(t *testing.T) {
	h := hosts.Host{Labels: map[string]string{fleetBinDirsLabel: " /a : /b/c ::"}}
	if got := hostBinDirs(h); len(got) != 2 || got[0] != "/a" || got[1] != "/b/c" {
		t.Fatalf("dirs = %v", got)
	}
	if hostBinDirs(hosts.Host{}) != nil {
		t.Fatal("no label should mean the probe default")
	}
}

func TestFleetResourceRefs(t *testing.T) {
	refs := FleetResourceRefs([]config.ResourceDef{
		{ID: "warden", Project: "warden", Config: map[string]any{"service_name": "warden", "health_check": map[string]any{"url": "http://127.0.0.1:1/healthz"}, "url": "https://example.invalid"}},
		{ID: "grafana", Project: "otel", Config: map[string]any{"container": "grafana", "url": "https://grafana.example.invalid"}},
		{ID: "tcp", Config: map[string]any{"url": "tcp://x"}},
	})
	if refs[0].Units[0] != "warden" || refs[0].HealthURL != "http://127.0.0.1:1/healthz" {
		t.Fatalf("warden = %+v", refs[0])
	}
	if refs[1].Containers[0] != "grafana" || refs[1].HealthURL != "https://grafana.example.invalid" {
		t.Fatalf("grafana = %+v", refs[1])
	}
	if refs[2].HealthURL != "" {
		t.Fatalf("non-http url used for health: %+v", refs[2])
	}
}

func TestMatchesPlatform(t *testing.T) {
	if !matchesPlatform(unameOS(), unameArch()) {
		t.Fatal("own platform not matched")
	}
	if matchesPlatform("Plan9", "x86_64") {
		t.Fatal("foreign OS matched")
	}
}

// unameOS and unameArch are `uname -sm` for this build's platform.
func unameOS() string { return map[string]string{"linux": "Linux", "darwin": "Darwin"}[runtime.GOOS] }

func unameArch() string {
	return map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
}

// fleetSSH answers the fleet's fixed commands per resource: the probe's report, or the marker of a
// host with no probe staged. It records what ran.
type fleetSSH struct {
	mu       sync.Mutex
	commands []string
	answers  map[string]string // resource id to the probe command's stdout
}

func (f *fleetSSH) Exec(_ context.Context, res *resource.Resource, command string) (*sshconn.ExecResult, error) {
	f.mu.Lock()
	f.commands = append(f.commands, res.ID+": "+command)
	f.mu.Unlock()
	out, ok := f.answers[res.ID]
	if !ok {
		return nil, errors.New("dial tcp: connection refused")
	}
	if strings.Contains(out, noProbeMarker) {
		return &sshconn.ExecResult{Stdout: out, ExitCode: 3}, nil
	}
	return &sshconn.ExecResult{Stdout: out}, nil
}

// fleetHostsFile writes hosts.yaml and the resources its hosts reach.
func fleetHostsFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sshResources(id string) (*config.ResourceDef, bool) {
	if !strings.HasSuffix(id, "-ssh") {
		return nil, false
	}
	return &config.ResourceDef{ID: id, Name: id, Type: "server", Connector: "ssh", Config: map[string]any{"host": id + ".invalid"}}, true
}

// The inventory probes each selected host over its reach.ssh with the fixed command (the host's
// fleet.bin_dirs label passed as --bin-dir), reads a staged probe's report, says which hosts have
// no probe, no reach or no answer, and caches the answer for a minute unless refreshed.
func TestFleetInventoryOverSSH(t *testing.T) {
	report, _ := json.Marshal(fleetprobe.Report{Schema: fleetprobe.Schema, Host: "w1", Services: []fleetprobe.Service{{Kind: fleetprobe.KindSystemdUser, Name: "u-app"}}})
	ssh := &fleetSSH{answers: map[string]string{"w1-ssh": string(report), "w2-ssh": noProbeMarker + "\n", "w4-ssh": `{"schema":"other.v9"}`}}
	path := fleetHostsFile(t, `version: 1
hosts:
  - {name: w1, role: worker, labels: {fleet.bin_dirs: "/opt/bin:/srv/bin"}, reach: {ssh: w1-ssh}}
  - {name: w2, role: worker, reach: {ssh: w2-ssh}}
  - {name: w3, role: worker}
  - {name: w4, role: worker, reach: {ssh: w4-ssh}}
  - {name: w5, role: worker, reach: {ssh: w5-ssh}}
  - {name: hub, role: hub, reach: {ssh: hub-ssh}}
`)
	prober, err := NewProber(ProbeOptions{HostsPath: path, StatePath: filepath.Join(t.TempDir(), "hosts.json"), Resources: sshResources,
		SSH: func(context.Context) (SSH, error) { return ssh, nil }})
	if err != nil {
		t.Fatal(err)
	}
	f := &Fleet{Prober: prober, LocalHost: func(hosts.Host) bool { return false }}
	inv, err := f.Inventory(context.Background(), FleetInventoryQuery{Role: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if inv.Schema != FleetInventorySchema || inv.Cached || len(inv.Hosts) != 5 || inv.Drift == nil {
		t.Fatalf("inventory: %+v", inv)
	}
	want := map[string]string{"w1": FleetHostOK, "w2": FleetHostNoProbe, "w3": FleetHostNoReach, "w4": FleetHostError, "w5": FleetHostUnreachable}
	for _, h := range inv.Hosts {
		if h.Status != want[h.Name] {
			t.Errorf("%s: %s (%s), want %s", h.Name, h.Status, h.Reason, want[h.Name])
		}
	}
	if r := inv.Hosts[0].Report; r == nil || r.Host != "w1" || len(r.Services) != 1 {
		t.Fatalf("w1 report: %+v", inv.Hosts[0])
	}
	if !strings.Contains(inv.Hosts[1].Reason, "cerberus fleet stage-probe --host w2 --ack") {
		t.Fatalf("w2 reason: %q", inv.Hosts[1].Reason)
	}
	ran := strings.Join(ssh.commands, "\n")
	if !strings.Contains(ran, "w1-ssh: ") || !strings.Contains(ran, `--bin-dir '/opt/bin' --bin-dir '/srv/bin'`) || strings.Contains(ran, "hub-ssh") {
		t.Fatalf("commands:\n%s", ran)
	}

	n := len(ssh.commands)
	cached, err := f.Inventory(context.Background(), FleetInventoryQuery{Role: "worker"})
	if err != nil || !cached.Cached || len(ssh.commands) != n {
		t.Fatalf("second read: cached=%v, %d commands after %d", cached.Cached, len(ssh.commands), n)
	}
	fresh, err := f.Inventory(context.Background(), FleetInventoryQuery{Role: "worker", Refresh: true})
	if err != nil || fresh.Cached || len(ssh.commands) == n {
		t.Fatalf("refresh: cached=%v, %d commands", fresh.Cached, len(ssh.commands))
	}
	if _, err := f.Inventory(context.Background(), FleetInventoryQuery{Hosts: []string{"nope"}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown host: %v", err)
	}
}

// Staging needs the gate: without one (observe mode) it is refused before anything runs.
func TestFleetStageNeedsTheGate(t *testing.T) {
	ssh := &fleetSSH{answers: map[string]string{}}
	prober, err := NewProber(ProbeOptions{HostsPath: fleetHostsFile(t, "version: 1\nhosts:\n  - {name: w1, reach: {ssh: w1-ssh}}\n"),
		StatePath: filepath.Join(t.TempDir(), "hosts.json"), Resources: sshResources, SSH: func(context.Context) (SSH, error) { return ssh, nil }})
	if err != nil {
		t.Fatal(err)
	}
	f := &Fleet{Prober: prober}
	if _, err := f.Stage(context.Background(), FleetStageArgs{Acknowledged: true}); !errors.Is(err, ErrNoGate) || len(ssh.commands) != 0 {
		t.Fatalf("stage without a gate: %v, %d commands", err, len(ssh.commands))
	}
}

func TestWriteIntent(t *testing.T) {
	if WriteIntent(context.Background()) || !WriteIntent(WithWriteIntent(context.Background())) {
		t.Fatal("write intent")
	}
}

// Fleet SSH settings come from the private companion file next to hosts.yaml. Without a usable
// one the verbs refuse before any machine is contacted.
func TestFleetSSHNeedsCompanionFile(t *testing.T) {
	path := fleetHostsFile(t, "version: 1\nhosts:\n  - {name: w1}\n")
	prober, err := NewProber(ProbeOptions{HostsPath: path, StatePath: filepath.Join(t.TempDir(), "hosts.json")})
	if err != nil {
		t.Fatal(err)
	}
	f := &Fleet{Prober: prober, LocalHost: func(hosts.Host) bool { return false }}
	if _, err := f.SSH(t.Context(), "plan", nil, false, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "fleet-ssh.yaml") {
		t.Fatalf("missing companion: %v", err)
	}
	companion := filepath.Join(filepath.Dir(path), "fleet-ssh.yaml")
	//nolint:gosec // Fixed test fixture under a temporary directory.
	if err := os.WriteFile(companion, []byte("version: 1\nuser: sample\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SSH(t.Context(), "plan", nil, false, ""); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("loose companion: %v", err)
	}
}
