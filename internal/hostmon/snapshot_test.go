package hostmon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/pkg/outpost"
)

// Main's fleet_snapshot_test.go and fleet_outpost_metrics_test.go (#127, #128), over the port's
// monitor and Telemetry store: each host's metrics come from stored samples, its reachability from
// the monitor's status, and nothing is probed to answer.

// snapshotRig is a monitor over hosts.yaml with a fake Outpost executor answering the probe verb
// with output, a migrated SQLite store and a hand-driven clock.
type snapshotRig struct {
	path   string
	store  *hosts.SampleStore
	mon    *Monitor
	reads  *Reads
	clock  atomic.Int64
	probes atomic.Int32
	set    hosts.MonitorSettings
}

func (r *snapshotRig) now() time.Time { return time.Unix(r.clock.Load(), 0).UTC() }

func (r *snapshotRig) advance(d time.Duration) { r.clock.Add(int64(d / time.Second)) }

func (r *snapshotRig) tick() {
	r.mon.tick(context.Background())
	r.mon.wg.Wait()
}

// newSnapshotRig serves hostsYAML, where "@URL@" and "@TOKEN@" are the fake executor's address
// and token file.
func newSnapshotRig(t *testing.T, hostsYAML, output string) *snapshotRig {
	t.Helper()
	r := &snapshotRig{}
	r.clock.Store(time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC).Unix())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var in outpost.Request
		if err := json.NewDecoder(req.Body).Decode(&in); err != nil || in.Verb != "probe" || req.Header.Get("Authorization") != "Bearer fixture-token" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		r.probes.Add(1)
		_ = json.NewEncoder(w).Encode(outpost.Result{Output: output})
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	if err := os.WriteFile(token, []byte("fixture-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.path = filepath.Join(dir, "hosts.yaml")
	body := strings.NewReplacer("@URL@", server.URL, "@TOKEN@", token).Replace(hostsYAML)
	if err := os.WriteFile(r.path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	prober, err := NewProber(ProbeOptions{HostsPath: r.path, StatePath: filepath.Join(dir, "state.json"), Now: r.now})
	if err != nil {
		t.Fatal(err)
	}
	r.store = sqliteStore(t)
	r.set = hosts.DefaultMonitorSettings()
	r.set.Enabled = true
	r.mon = New(Options{Prober: prober, Store: r.store, Settings: r.set, Now: r.now, Rand: func() float64 { return 0 }})
	r.reads = &Reads{Prober: prober, Store: r.store, Monitor: r.mon, Settings: r.set, Now: r.now}
	return r
}

const oneOutpostHost = "version: 1\nhosts:\n  - {name: box-a, role: worker, reach: {transport: outpost, outpost: {url: \"@URL@\", token_file: \"@TOKEN@\"}}}\n"

// probeTwice stages the host on the first tick and probes it on the second, as the monitor does.
func (r *snapshotRig) probeTwice(t *testing.T) {
	t.Helper()
	r.tick()
	r.advance(r.set.OutpostInterval)
	r.tick()
	if r.probes.Load() != 1 {
		t.Fatalf("outpost probes = %d, want 1", r.probes.Load())
	}
}

func TestFleetSnapshotMetricsAndBuckets(t *testing.T) {
	r := newSnapshotRig(t, oneOutpostHost, goodProbeOutput+"cpu_percent=0\nmount_kb=/ 1000 300\nmount_kb=/var/tmp 2000 1500\n")
	r.probeTwice(t)
	now := r.now()
	// Distinct samples within a bucket: only the newest survives. A sample on the left boundary is
	// included; one before it and future data are excluded.
	for i, ago := range []time.Duration{61 * time.Minute, 60 * time.Minute, 59 * time.Minute, 56 * time.Minute, 55 * time.Minute, 1 * time.Minute, -time.Minute} {
		n := float64(i + 10)
		x := hosts.Sample{Host: "box-a", At: now.Add(-ago), CPU: 64, CPUPercent: &n, MemoryTotal: 100, MemoryAvailable: 25, Load1: &n, Mounts: []hosts.MountSample{{Mount: "/var/tmp", Used: 20, Total: 100}}}
		if err := r.store.AppendSample(context.Background(), x); err != nil {
			t.Fatal(err)
		}
	}
	probes := r.probes.Load()
	out, err := r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Schema != FleetSnapshotSchema || out.TotalHosts != 1 || out.StepSeconds != 300 || len(out.Hosts) != 1 {
		t.Fatalf("envelope: %+v", out)
	}
	if r.probes.Load() != probes {
		t.Fatal("the snapshot probed a host")
	}
	h := out.Hosts[0]
	if h.Reachable == nil || !*h.Reachable || h.Stale || h.LastSeen == nil || !h.LastSeen.Equal(now) {
		t.Fatalf("health: %+v", h)
	}
	if h.Latest == nil || h.Latest.CPUPercent == nil || *h.Latest.CPUPercent != 0 || len(h.Latest.Disks) != 2 || h.Latest.Disks[1].Mount != "/var/tmp" || h.Latest.Disks[1].Used != 1500*1024 {
		t.Fatalf("latest: %+v", h.Latest)
	}
	if len(h.Series) != 12 || h.Series[0].CPUPercent == nil || *h.Series[0].CPUPercent != 13 || h.Series[1].CPUPercent == nil || *h.Series[1].CPUPercent != 14 || h.Series[2].SampleAt != nil || h.Series[11].SampleAt == nil {
		t.Fatalf("series: %+v", h.Series)
	}
	if *h.Series[0].MemoryUsed != 75 || *h.Series[0].MemoryTotal != 100 || len(h.Series[0].Disks) != 1 {
		t.Fatalf("metrics: %+v", h.Series[0])
	}
	if !h.Series[0].TS.Equal(now.Add(-time.Hour)) || !h.Series[0].SampleAt.Equal(now.Add(-56*time.Minute)) {
		t.Fatalf("timestamps: %+v", h.Series[0])
	}
	// Failure changes current reachability without erasing last good metrics.
	st, _, _ := r.store.Status(context.Background(), "box-a")
	st.ConsecutiveFailures = 1
	at := now.Add(time.Second)
	st.LastAttempt = &at
	r.advance(time.Second)
	if perr := r.store.PutStatus(context.Background(), st); perr != nil {
		t.Fatal(perr)
	}
	out, err = r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Hosts[0].Reachable == nil || *out.Hosts[0].Reachable {
		t.Fatalf("failed attempt: %+v", out.Hosts[0])
	}
	r.advance(time.Hour)
	out, err = r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Hosts[0].Reachable != nil || !out.Hosts[0].Stale || out.Hosts[0].Latest == nil {
		t.Fatalf("stale: %+v", out.Hosts[0])
	}
}

func TestFleetSnapshotEveryHostPaginationUnknownAndNoSecrets(t *testing.T) {
	r := newSnapshotRig(t, `version: 1
hosts:
  - {name: zeta, role: worker, labels: {secret: private-value}, reach: {ssh: box-a-ssh}}
  - {name: alpha, role: service, reach: {ssh: box-a-ssh}}
  - {name: never}
`, "")
	// An old sample has a core count and an anonymous disk, NOT CPU percent or an attributable
	// mount. Never fabricate either.
	if err := r.store.AppendSample(context.Background(), hosts.Sample{Host: "alpha", At: r.now().Add(-time.Minute), CPU: 64, DiskTotal: 100, DiskFree: 30}); err != nil {
		t.Fatal(err)
	}
	out, err := r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if out.TotalHosts != 3 || len(out.Hosts) != 2 || out.NextOffset == nil || *out.NextOffset != 2 || out.Hosts[0].Name != "alpha" || out.Hosts[1].Name != "never" {
		t.Fatalf("page: %+v", out)
	}
	h := out.Hosts[0]
	if h.Latest.CPUPercent != nil || len(h.Latest.Disks) != 0 || h.Reachable != nil {
		t.Fatalf("legacy: %+v", h)
	}
	h = out.Hosts[1]
	if h.Latest != nil || h.LastSeen != nil || h.Reachable != nil || len(h.Roles) != 0 || len(h.Series) != 12 {
		t.Fatalf("never observed: %+v", h)
	}
	out, err = r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{Offset: 2, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if out.NextOffset != nil || len(out.Hosts) != 1 || out.Hosts[0].Roles[0] != "worker" {
		t.Fatalf("last page: %+v", out)
	}
	b, _ := json.Marshal(out)
	for _, bad := range []string{"private-value", "resource", "token", "session", "labels", "ssh"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("private field %q in %s", bad, b)
		}
	}
	for _, q := range []FleetSnapshotQuery{{Offset: -1}, {Limit: 101}, {Limit: -1}} {
		if _, queryErr := r.reads.FleetSnapshot(context.Background(), q); !errors.Is(queryErr, ErrInvalid) {
			t.Fatalf("accepted %+v: %v", q, queryErr)
		}
	}
	out, err = r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{Offset: 999})
	if err != nil || len(out.Hosts) != 0 || out.TotalHosts != 3 {
		t.Fatalf("past end: %+v %v", out, err)
	}
	// Known hosts remain visible with monitoring globally disabled.
	r.reads.Settings.Enabled = false
	out, err = r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil || len(out.Hosts) != 3 {
		t.Fatalf("disabled: %+v %v", out, err)
	}
}

// Empty arrays stay in the wire shape, including a genuinely empty fleet.
func TestFleetSnapshotEmptyFleet(t *testing.T) {
	r := newSnapshotRig(t, "version: 1\nhosts: []\n", "")
	out, err := r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil || out.Hosts == nil || len(out.Hosts) != 0 {
		t.Fatalf("empty fleet: %+v %v", out, err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), `"hosts":[]`) || !strings.Contains(string(b), `"next_offset":null`) {
		t.Fatalf("wire shape: %s", b)
	}
}

func TestFleetSnapshotDefaultPageBound(t *testing.T) {
	var b strings.Builder
	b.WriteString("version: 1\nhosts:\n")
	for i := 0; i < 105; i++ {
		fmt.Fprintf(&b, "  - {name: node-%03d}\n", i)
	}
	r := newSnapshotRig(t, b.String(), "")
	out, err := r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Hosts) != 100 || out.TotalHosts != 105 || out.NextOffset == nil || *out.NextOffset != 100 || out.Hosts[99].Name != "node-099" {
		t.Fatalf("bound: %+v", out)
	}
}

func TestFleetMetricsMemoryAvailabilityStaysUnknown(t *testing.T) {
	cases := []struct {
		name, out string
		known     bool
		used      int64
	}{
		{"missing", "mem_total_kb=1024\n", false, 0},
		{"invalid", "mem_total_kb=1024\nmem_available_kb=invalid\n", false, 0},
		{"negative", "mem_total_kb=1024\nmem_available_kb=-5\n", false, 0},
		{"measured zero", "mem_total_kb=1024\nmem_available_kb=0\n", true, 1 << 20},
		{"measured", "mem_total_kb=1024\nmem_available_kb=256\n", true, 768 << 10},
	}
	for _, c := range cases {
		p := hosts.ParsePosixProbe(c.out)
		m := fleetMetrics(hosts.SampleFrom("h", time.Unix(1000, 0), &p, 1))
		if m.MemoryTotal == nil || *m.MemoryTotal != 1<<20 {
			t.Fatalf("%s: total must stay available: %+v", c.name, m.MemoryTotal)
		}
		if c.known != (m.MemoryUsed != nil) || (c.known && *m.MemoryUsed != c.used) {
			t.Fatalf("%s: used = %v, want known=%v %d", c.name, m.MemoryUsed, c.known, c.used)
		}
	}
}

func TestFleetMetricsUnknownMemoryEncodesNull(t *testing.T) {
	p := hosts.ParsePosixProbe("mem_total_kb=1024\n")
	b, err := json.Marshal(fleetMetrics(hosts.SampleFrom("h", time.Unix(1000, 0), &p, 1)))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["memory_used"]; !ok || v != nil || m["memory_total"] != float64(1<<20) {
		t.Fatalf("memory_used must be null with total kept: %s", b)
	}
	none := hosts.ParsePosixProbe("")
	b, _ = json.Marshal(fleetMetrics(hosts.SampleFrom("h", time.Unix(1000, 0), &none, 1)))
	if !strings.Contains(string(b), `"memory_used":null`) || !strings.Contains(string(b), `"memory_total":null`) {
		t.Fatalf("missing total must be null too: %s", b)
	}
}

const outpostProbeV2 = `probe_version=2
os=Linux
arch=x86_64
kernel=6.8.0
disk_mount=/
disk_kb=1000000 400000
mount_kb=/ 1000000 600000
mount_kb=/home 1000000 600000
mount_kb=/var 1000000 600000
mount_kb=/var/tmp 1000000 600000
cpu_percent=37.5
cpu=4
mem_total_kb=8000000
mem_available_kb=6000000
load=0.5 0.4 0.3
uptime_seconds=1000
`

const outpostProbeLegacy = `os=Linux
arch=x86_64
kernel=6.8.0
disk_mount=/
disk_kb=1000000 400000
cpu=4
mem_total_kb=8000000
mem_available_kb=6000000
load=0.5 0.4 0.3
uptime_seconds=1000
`

// outpostSnapshot monitors one outpost-transport host whose executor answers the probe verb with
// output, and returns its snapshot host.
func outpostSnapshot(t *testing.T, output string) (FleetSnapshotHost, *snapshotRig) {
	t.Helper()
	r := newSnapshotRig(t, oneOutpostHost, output)
	r.probeTwice(t)
	out, err := r.reads.FleetSnapshot(context.Background(), FleetSnapshotQuery{})
	if err != nil || len(out.Hosts) != 1 {
		t.Fatalf("snapshot: %+v %v", out, err)
	}
	return out.Hosts[0], r
}

func TestOutpostTransportRecordsCPUAndMountsWithProbeVersion(t *testing.T) {
	h, r := outpostSnapshot(t, outpostProbeV2)
	ss, err := r.store.Samples(context.Background(), "box-a", time.Time{}, time.Time{}, 0)
	if err != nil || len(ss) != 1 {
		t.Fatalf("samples: %+v %v", ss, err)
	}
	s := ss[0]
	if s.ProbeVersion != 2 || s.CPUPercent == nil || *s.CPUPercent != 37.5 {
		t.Fatalf("sample: %+v", s)
	}
	got := map[string]int64{}
	for _, m := range s.Mounts {
		got[m.Mount] = m.Used
	}
	for _, m := range []string{"/", "/var/tmp", "/home"} {
		if got[m] != 600000*1024 {
			t.Fatalf("mount %s missing or wrong in %v", m, s.Mounts)
		}
	}
	if h.MetricsGap != nil || h.Latest == nil || h.Latest.CPUPercent == nil || len(h.Latest.Disks) != 4 {
		t.Fatalf("snapshot host: %+v", h)
	}
}

// A reachable host whose Outpost plugin predates probe_version 2 keeps null metrics and says why:
// the probe_outdated metrics gap (#128).
func TestOutpostLegacyPluginIsReportedProbeOutdated(t *testing.T) {
	h, r := outpostSnapshot(t, outpostProbeLegacy)
	ss, _ := r.store.Samples(context.Background(), "box-a", time.Time{}, time.Time{}, 0)
	if len(ss) != 1 || ss[0].ProbeVersion != 0 || ss[0].CPUPercent != nil || len(ss[0].Mounts) != 0 {
		t.Fatalf("legacy sample must keep null metrics: %+v", ss)
	}
	if h.Reachable == nil || !*h.Reachable {
		t.Fatalf("status semantics must be unchanged: %+v", h)
	}
	if h.Latest == nil || h.Latest.CPUPercent != nil || len(h.Latest.Disks) != 0 {
		t.Fatalf("metrics must stay null: %+v", h.Latest)
	}
	if h.MetricsGap == nil || h.MetricsGap.Code != MetricsGapProbeOutdated || h.MetricsGap.Detail == "" {
		t.Fatalf("metrics_gap: %+v", h.MetricsGap)
	}
	b, _ := json.Marshal(h)
	if !strings.Contains(string(b), `"metrics_gap":{"code":"probe_outdated"`) {
		t.Fatalf("wire: %s", b)
	}
}
