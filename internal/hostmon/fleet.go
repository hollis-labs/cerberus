package hostmon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hollis-labs/cerberus/internal/config"
	sshconn "github.com/hollis-labs/cerberus/internal/connector/ssh"
	"github.com/hollis-labs/cerberus/internal/fleetprobe"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/internal/redact"
	"github.com/hollis-labs/cerberus/pkg/resource"
)

// The fleet inventory and probe staging, main's cerbapi fleet_inventory.go moved: the inventory
// probes the local host in process and every other host over its reach.ssh with a fixed command
// that runs a probe staged there, and staging copies this build to the hosts as that probe. The
// inventory is a read (the API records it as one); staging is a write, gated and audited as the
// host contract's fleet_stage_probe, as main's was. The wire types are main's.

// FleetInventorySchema identifies the inventory format.
const FleetInventorySchema = "cerberus.fleet.inventory.v1"

// fleetProbeRel is where a staged probe lives on a host, relative to $HOME. Cerberus owns the
// path; staging never touches the operator's bin dirs.
const fleetProbeRel = ".local/share/cerberus/fleet-probe/cerberus"

// fleetBinDirsLabel is the host label naming installed-binary directories to report
// (colon-separated); unset means the probe's default (~/.local/bin).
const fleetBinDirsLabel = "fleet.bin_dirs"

const noProbeMarker = "CERBERUS_FLEET_NO_PROBE"

// Fleet host statuses.
const (
	FleetHostOK          = "ok"
	FleetHostNoProbe     = "no_probe"
	FleetHostNoReach     = "no_reach"
	FleetHostUnreachable = "unreachable"
	FleetHostError       = "error"
)

// FleetInventoryQuery selects hosts for an inventory.
type FleetInventoryQuery struct {
	// Hosts limits the inventory to these host names; empty is every host.
	Hosts []string `json:"hosts,omitempty"`
	Role  string   `json:"role,omitempty"`
	// Refresh bypasses the short-lived cache.
	Refresh bool `json:"refresh,omitempty"`
}

// FleetInventory is what runs where across the fleet.
type FleetInventory struct {
	Schema      string      `json:"schema"`
	GeneratedAt time.Time   `json:"generated_at"`
	Cached      bool        `json:"cached"`
	Hosts       []FleetHost `json:"hosts"`
	// Drift lists Go executables present on two or more hosts at different builds.
	Drift []fleetprobe.Drift `json:"drift"`
	// RepoModules is how many local checkouts upstream data was read from.
	RepoModules int    `json:"repo_modules"`
	Duration    string `json:"duration"`
}

// FleetHost is one host's part of the inventory.
type FleetHost struct {
	Name   string             `json:"name"`
	Role   string             `json:"role,omitempty"`
	Status string             `json:"status"`
	Reason string             `json:"reason,omitempty" cerb:"untrusted"`
	Report *fleetprobe.Report `json:"report,omitempty"`
}

// FleetStageArgs select hosts to stage the probe on.
type FleetStageArgs struct {
	Hosts        []string `json:"hosts,omitempty"`
	Role         string   `json:"role,omitempty"`
	Acknowledged bool     `json:"acknowledged,omitempty"`
	ApprovalID   string   `json:"approval_id,omitempty"`
}

// FleetStageResult is one host's staging outcome.
type FleetStageResult struct {
	Name   string `json:"name"`
	Status string `json:"status"` // staged, current, skipped, error
	Reason string `json:"reason,omitempty" cerb:"untrusted"`
}

// SSHPut is the upload half of the ssh connector, which staging needs beside Exec.
type SSHPut interface {
	Put(ctx context.Context, res *resource.Resource, localPath, remotePath string) (*sshconn.TransferResult, error)
}

// Fleet answers the fleet inventory and stages the probe. Prober loads hosts.yaml and reaches a
// host's ssh resource; Gate (supervise mode only) gates staging.
type Fleet struct {
	Prober *Prober
	Gate   *gate.Gate
	// Resources looks a resource up for the gate's target labels.
	Resources gate.ResourceLookup
	// Declared lists the registry's resources, to attribute the local host's services. Optional.
	Declared func() []config.ResourceDef
	// RepoRoots are directories searched for local checkouts (go.mod), to compute how far each
	// build is behind its default branch (cerberus.fleet.repo_roots).
	RepoRoots []string
	// LocalBinDirs are the local host's installed-binary directories when its hosts.yaml entry
	// has no fleet.bin_dirs label (cerberus.fleet.bin_dirs).
	LocalBinDirs []string
	// HashCachePath is where the local probe caches executable digests; empty caches nothing
	// (observe mode writes nothing).
	HashCachePath string
	// Executable is the binary staging copies; empty is this process's own.
	Executable string
	// LocalHost reports whether a host is the machine this process runs on; nil compares names
	// with os.Hostname.
	LocalHost func(hosts.Host) bool
	CacheTTL  time.Duration
	// HostTimeout bounds one host's probe.
	HostTimeout time.Duration

	mu    sync.Mutex
	cache map[string]fleetCached
}

type fleetCached struct {
	at  time.Time
	inv *FleetInventory
}

func (f *Fleet) cacheTTL() time.Duration {
	if f.CacheTTL <= 0 {
		return time.Minute
	}
	return f.CacheTTL
}

func (f *Fleet) hostTimeout() time.Duration {
	if f.HostTimeout <= 0 {
		return 90 * time.Second
	}
	return f.HostTimeout
}

func (f *Fleet) isLocal(h hosts.Host) bool {
	if f.LocalHost != nil {
		return f.LocalHost(h)
	}
	return isLocalHost(h)
}

// Inventory probes the selected hosts and reports what runs where. It is a read: the remote
// command is fixed by Cerberus and runs a probe binary already staged on the host (Stage).
func (f *Fleet) Inventory(ctx context.Context, q FleetInventoryQuery) (*FleetInventory, error) {
	key := strings.Join(append(append([]string(nil), q.Hosts...), "|"+q.Role), ",")
	if !q.Refresh {
		f.mu.Lock()
		c, ok := f.cache[key]
		f.mu.Unlock()
		if ok && time.Since(c.at) < f.cacheTTL() {
			inv := *c.inv
			inv.Cached = true
			return &inv, nil
		}
	}

	start := time.Now()
	file, err := f.Prober.Load()
	if err != nil {
		return nil, err
	}
	selected, err := selectFleetHosts(file.Hosts, q)
	if err != nil {
		return nil, err
	}
	var repos *fleetprobe.RepoIndex
	var repoWG sync.WaitGroup
	if len(f.RepoRoots) > 0 {
		repoWG.Add(1)
		go func() { defer repoWG.Done(); repos = fleetprobe.NewRepoIndex(expandHome(f.RepoRoots)) }()
	}

	results := make([]FleetHost, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i, h := range selected {
		wg.Add(1)
		go func(i int, h hosts.Host) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			hctx, cancel := context.WithTimeout(ctx, f.hostTimeout())
			defer cancel()
			results[i] = f.fleetHost(hctx, h)
		}(i, h)
	}
	wg.Wait()
	repoWG.Wait()

	reports := map[string]*fleetprobe.Report{}
	for i := range results {
		if r := results[i].Report; r != nil {
			repos.Annotate(ctx, r)
			reports[results[i].Name] = r
		}
	}
	inv := &FleetInventory{Schema: FleetInventorySchema, GeneratedAt: start.UTC().Truncate(time.Second), Hosts: results,
		Drift: fleetprobe.FindDrift(reports)}
	if inv.Drift == nil {
		inv.Drift = []fleetprobe.Drift{}
	}
	if repos != nil {
		inv.RepoModules = repos.Len()
	}
	inv.Duration = time.Since(start).Round(time.Millisecond).String()
	f.mu.Lock()
	if f.cache == nil {
		f.cache = map[string]fleetCached{}
	}
	f.cache[key] = fleetCached{at: time.Now(), inv: inv}
	f.mu.Unlock()
	return inv, nil
}

// selectFleetHosts is main's: the named hosts (every one when none is named) with the role, in
// name order; a name hosts.yaml does not declare is refused.
func selectFleetHosts(all []hosts.Host, q FleetInventoryQuery) ([]hosts.Host, error) {
	want := map[string]bool{}
	for _, n := range q.Hosts {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	found := map[string]bool{}
	var out []hosts.Host
	for _, h := range all {
		if len(want) > 0 && !want[h.Name] {
			continue
		}
		found[h.Name] = true
		if q.Role != "" && h.Role != q.Role {
			continue
		}
		out = append(out, h)
	}
	var missing []string
	for n := range want {
		if !found[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("%w: %w", ErrNotFound, redact.Guidance("unknown host(s) %s; run `cerberus host list`", strings.Join(missing, ", ")))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// isLocalHost reports whether h names the machine this process runs on.
func isLocalHost(h hosts.Host) bool {
	name, err := os.Hostname()
	if err != nil {
		return false
	}
	short := strings.SplitN(name, ".", 2)[0]
	for _, n := range []string{h.Name, h.Hostname, h.TailnetName} {
		if n != "" && (n == name || strings.SplitN(n, ".", 2)[0] == short) {
			return true
		}
	}
	return false
}

func hostBinDirs(h hosts.Host) []string {
	v := strings.TrimSpace(h.Labels[fleetBinDirsLabel])
	if v == "" {
		return nil
	}
	var dirs []string
	for _, d := range strings.Split(v, ":") {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

func (f *Fleet) fleetHost(ctx context.Context, h hosts.Host) FleetHost {
	out := FleetHost{Name: h.Name, Role: h.Role}
	if f.isLocal(h) {
		bins := hostBinDirs(h)
		if len(bins) == 0 {
			bins = f.LocalBinDirs
		}
		po := fleetprobe.Options{BinDirs: expandHome(bins), SystemUnits: true, Health: true, HashCachePath: f.HashCachePath}
		if f.Declared != nil {
			po.Resources = FleetResourceRefs(f.Declared())
		}
		r, err := fleetprobe.Probe(ctx, po)
		if err != nil {
			out.Status, out.Reason = FleetHostError, err.Error()
			return out
		}
		out.Status, out.Report = FleetHostOK, r
		return out
	}
	if h.Reach.SSH == "" {
		out.Status, out.Reason = FleetHostNoReach, "no reach.ssh: the fleet probe runs over ssh"
		return out
	}
	def, err := f.Prober.reach(h)
	if err != nil {
		out.Status, out.Reason = FleetHostNoReach, err.Error()
		return out
	}
	stdout, code, err := f.exec(ctx, def, fleetProbeCommand(hostBinDirs(h)))
	switch {
	case err != nil:
		out.Status, out.Reason = FleetHostUnreachable, err.Error()
	case strings.Contains(stdout, noProbeMarker):
		out.Status, out.Reason = FleetHostNoProbe, "no probe staged on the host; run `cerberus fleet stage-probe --host "+h.Name+" --ack`"
	case code != 0:
		out.Status, out.Reason = FleetHostError, fmt.Sprintf("probe exited %d", code)
	default:
		var r fleetprobe.Report
		if err := json.Unmarshal([]byte(stdout), &r); err != nil {
			out.Status, out.Reason = FleetHostError, "probe output is not a report: "+err.Error()
		} else if r.Schema != fleetprobe.Schema {
			out.Status, out.Reason = FleetHostError, "probe reported schema "+r.Schema+"; restage the probe"
		} else {
			out.Status, out.Report = FleetHostOK, &r
		}
	}
	return out
}

// fleetProbeCommand is the fixed remote command: run the staged probe, or say it is missing.
// Bin dirs come from the operator's hosts.yaml label.
func fleetProbeCommand(binDirs []string) string {
	var flags strings.Builder
	for _, d := range binDirs {
		flags.WriteString(" --bin-dir ")
		flags.WriteString(shellQuote(d))
	}
	return fmt.Sprintf(`p="$HOME/%s"; if [ -x "$p" ]; then exec "$p" fleet probe --json --no-registry%s; fi; echo %s; exit 3`,
		fleetProbeRel, flags.String(), noProbeMarker)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func expandHome(dirs []string) []string {
	home, _ := os.UserHomeDir()
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if home != "" && (d == "~" || strings.HasPrefix(d, "~/")) {
			d = filepath.Join(home, strings.TrimPrefix(d, "~"))
		}
		out = append(out, d)
	}
	return out
}

// exec runs one Cerberus-composed command on the ssh resource, returning stdout and the exit code.
func (f *Fleet) exec(ctx context.Context, def *config.ResourceDef, command string) (string, int, error) {
	if f.Prober.o.SSH == nil {
		return "", 0, redact.Guidance("the ssh connector is not available")
	}
	sshc, err := f.Prober.o.SSH(ctx)
	if err != nil {
		return "", 0, err
	}
	res := sshResource(def)
	out, err := sshc.Exec(ctx, &res, command)
	if err != nil {
		return "", 0, err
	}
	return out.Stdout, out.ExitCode, nil
}

func sshResource(def *config.ResourceDef) resource.Resource {
	cfg := make(map[string]any, len(def.Config)+2)
	for k, v := range def.Config {
		cfg[k] = v
	}
	cfg["id"], cfg["name"] = def.ID, def.Name
	return resource.Resource{ID: def.ID, Name: def.Name, Type: resource.Server, Connector: "ssh", Config: cfg}
}

// FleetResourceRefs maps declared resources to the probe's attribution refs.
func FleetResourceRefs(defs []config.ResourceDef) []fleetprobe.ResourceRef {
	refs := make([]fleetprobe.ResourceRef, 0, len(defs))
	for _, r := range defs {
		ref := fleetprobe.ResourceRef{ID: r.ID, Project: r.Project}
		if v, ok := r.Config["service_name"].(string); ok && v != "" {
			ref.Units = append(ref.Units, v)
		}
		if v, ok := r.Config["container"].(string); ok && v != "" {
			ref.Containers = append(ref.Containers, v)
		}
		if hc, ok := r.Config["health_check"].(map[string]any); ok {
			if u, ok := hc["url"].(string); ok {
				ref.HealthURL = u
			}
		}
		if ref.HealthURL == "" {
			if u, ok := r.Config["url"].(string); ok && strings.HasPrefix(u, "http") {
				ref.HealthURL = u
			}
		}
		refs = append(refs, ref)
	}
	return refs
}

// ---- staging (a write) ----

type writeIntentKey struct{}

// WithWriteIntent marks ctx as a write through the ssh connector: the SSH the serving process
// hands the prober resolves a call's credentials as a write, where a probe's resolve as a read.
func WithWriteIntent(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeIntentKey{}, true)
}

// WriteIntent reports whether ctx carries WithWriteIntent.
func WriteIntent(ctx context.Context) bool {
	v, _ := ctx.Value(writeIntentKey{}).(bool)
	return v
}

// fileDigest is the sha256 of a file, hex.
func fileDigest(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // this process's own executable
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ErrNoGate is the reason staging is refused without the gate (observe mode).
var ErrNoGate = errors.New("observe mode: this Cerberus stages no probe")

// Stage copies this cerberus build to each selected ssh host as its fleet probe
// (~/.local/share/cerberus/fleet-probe/cerberus). Hosts of another OS or architecture, and hosts
// already at this build, are skipped. It passes the gate as the host contract's
// fleet_stage_probe (a write: acknowledged, policy-gated and audited, as main's was).
func (f *Fleet) Stage(ctx context.Context, a FleetStageArgs) (_ []FleetStageResult, retErr error) {
	if f.Gate == nil {
		return nil, ErrNoGate
	}
	op, known := HostDefinition().Operation(OpFleetStageProbe)
	config := map[string]any{"hosts": strings.Join(a.Hosts, ","), "role": a.Role}
	call, err := f.Gate.Begin(ctx, gate.Spec{Connector: "host", Operation: OpFleetStageProbe, Op: op, Known: known, Config: config,
		Acknowledged: a.Acknowledged, ApprovalID: a.ApprovalID, Resources: f.Resources})
	if err != nil {
		return nil, err
	}
	defer func() { call.Finish(retErr) }()
	if op.RequiresAck && !a.Acknowledged {
		return nil, gate.NewError("host", OpFleetStageProbe, gate.CodeAckRequired,
			redact.Guidance("%s operation %q requires operator acknowledgment", op.Effect, OpFleetStageProbe))
	}

	file, err := f.Prober.Load()
	if err != nil {
		return nil, err
	}
	selected, err := selectFleetHosts(file.Hosts, FleetInventoryQuery{Hosts: a.Hosts, Role: a.Role})
	if err != nil {
		return nil, err
	}
	exe := f.Executable
	if exe == "" {
		if exe, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	digest, err := fileDigest(exe)
	if err != nil {
		return nil, err
	}
	out := make([]FleetStageResult, len(selected))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, h := range selected {
		wg.Add(1)
		go func(i int, h hosts.Host) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			hctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			out[i] = f.stageOne(hctx, h, exe, digest)
		}(i, h)
	}
	wg.Wait()
	return out, nil
}

// stageOne stages the probe on one host. Its ssh calls carry the write intent, so their
// credentials resolve as a write of the host's reach.ssh resource (WithWriteIntent).
func (f *Fleet) stageOne(ctx context.Context, h hosts.Host, exe, digest string) FleetStageResult {
	r := FleetStageResult{Name: h.Name}
	if f.isLocal(h) {
		r.Status, r.Reason = "skipped", "local host: the inventory probes it in process"
		return r
	}
	if h.Reach.SSH == "" {
		r.Status, r.Reason = "skipped", "no reach.ssh"
		return r
	}
	def, err := f.Prober.reach(h)
	if err != nil {
		r.Status, r.Reason = "skipped", err.Error()
		return r
	}
	ctx = WithWriteIntent(ctx)
	info, _, err := f.exec(ctx, def, fmt.Sprintf(`printf '%%s\n' "$HOME"; uname -sm; p="$HOME/%s"; if [ -f "$p" ]; then sha256sum "$p" 2>/dev/null | cut -d' ' -f1; fi`, fleetProbeRel))
	if err != nil {
		r.Status, r.Reason = "error", err.Error()
		return r
	}
	lines := strings.Split(strings.TrimSpace(info), "\n")
	if len(lines) < 2 {
		r.Status, r.Reason = "error", "unexpected answer from host"
		return r
	}
	home, osArch := strings.TrimSpace(lines[0]), strings.Fields(lines[1])
	if len(osArch) != 2 || !matchesPlatform(osArch[0], osArch[1]) {
		r.Status, r.Reason = "skipped", fmt.Sprintf("host is %s; this build is %s/%s", strings.Join(osArch, " "), runtime.GOOS, runtime.GOARCH)
		return r
	}
	if len(lines) >= 3 && strings.TrimSpace(lines[2]) == digest {
		r.Status = "current"
		return r
	}
	sshc, err := f.Prober.o.SSH(ctx)
	if err != nil {
		r.Status, r.Reason = "error", err.Error()
		return r
	}
	put, ok := sshc.(SSHPut)
	if !ok {
		r.Status, r.Reason = "error", "the ssh connector cannot upload files"
		return r
	}
	final := home + "/" + fleetProbeRel
	tmp := final + ".staging"
	if _, _, merr := f.exec(ctx, def, fmt.Sprintf(`mkdir -p %s`, shellQuote(filepath.Dir(final)))); merr != nil {
		r.Status, r.Reason = "error", merr.Error()
		return r
	}
	res := sshResource(def)
	if _, perr := put.Put(ctx, &res, exe, tmp); perr != nil {
		r.Status, r.Reason = "error", perr.Error()
		return r
	}
	check, code, err := f.exec(ctx, def, fmt.Sprintf(`chmod 755 %[1]s && sha256sum %[1]s | cut -d' ' -f1 && mv -f %[1]s %[2]s`, shellQuote(tmp), shellQuote(final)))
	switch {
	case err != nil:
		r.Status, r.Reason = "error", err.Error()
	case code != 0 || strings.TrimSpace(check) != digest:
		r.Status, r.Reason = "error", "uploaded file does not match this build"
	default:
		r.Status = "staged"
	}
	return r
}

func matchesPlatform(osName, arch string) bool {
	goos := map[string]string{"Linux": "linux", "Darwin": "darwin"}[osName]
	goarch := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[arch]
	return goos == runtime.GOOS && goarch == runtime.GOARCH
}
