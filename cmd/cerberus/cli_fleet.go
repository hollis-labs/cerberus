package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/fleetprobe"
	"github.com/hollis-labs/cerberus/internal/hostmon"
	"github.com/hollis-labs/cerberus/internal/registry"
)

// The fleet verbs (main's cmd_fleet.go and cmd_fleet_inventory.go, #122, #123, #125), with main's
// flags and output:
//
//   - `fleet probe` runs in process, as main's: this host's services and installed binaries,
//     attributed to the registry's resources in the adopted root. It is also what a staged probe
//     runs on a fleet host (`fleet probe --json --no-registry`).
//   - `fleet inventory` reads GET /api/fleet/inventory from the serving Cerberus with the CLI's
//     key. Main fell back to an in-process inventory with the daemon down; this build has no
//     in-process host service, so the verb needs the server, as the other host reads do.
//   - `fleet stage-probe` is POST /api/fleet/stage-probe: a write the server gates and records as
//     fleet_stage_probe (main ran it in process through the same gate). --approval runs it under
//     an approval the owner decided on the console, as the resource verbs do.
//   - `fleet audit` is in cli_fleet_audit.go.

// fleetTimeout bounds a fleet call: a probe of each host may take up to 90 seconds, and staging
// up to three minutes per host.
const fleetTimeout = 15 * time.Minute

func (c *cerberus) fleetCommand() *cobra.Command {
	client := func() (*apiClient, error) {
		cl, err := newAPIClient(c.app, c.home)
		if err != nil {
			return nil, err
		}
		cl.http = &http.Client{Timeout: fleetTimeout}
		return cl, nil
	}
	group := &cobra.Command{
		Use:   "fleet",
		Short: "Fleet: what runs where, and what it was built from",
		Long: `Fleet commands report what runs on a host and its build provenance.

Subcommands:
  ssh          plan, sync and check fleet SSH access
  probe        report this host's running services and installed binaries
  inventory    what runs on every host, how far behind main, and drift
  stage-probe  copy this build to hosts as their fleet probe (a write; --ack)
  audit        provenance findings across the fleet, marking what is new`,
	}
	group.AddCommand(fleetSSHCommand(client), c.fleetProbeCommand(), fleetInventoryCommand(client), fleetStageProbeCommand(client), c.fleetAuditCommand(client))
	return group
}

func (c *cerberus) fleetProbeCommand() *cobra.Command {
	var opts struct {
		json        bool
		binDirs     []string
		systemUnits bool
		noHealth    bool
		noRegistry  bool
	}
	cmd := &cobra.Command{
		Use:   "probe",
		Short: "Report this host's running services and installed binaries with build provenance",
		Long: `Probe reports, for this host, every running systemd service and container and
the executables in the installed-binary directories, with:

  - the executable a service runs, its sha256, and whether it was replaced on
    disk after the process started (a restart is pending);
  - Go build info: module, VCS revision and time, and whether the tree was dirty;
  - for interpreted services, the script and the git state of its work tree;
  - for containers, the image reference, ID and digests;
  - the Cerberus resource the service belongs to, and its declared health URL's
    answer, when this host has a Cerberus registry.

It is read-only and never reads process environments or config values.
Installed-binary directories default to ~/.local/bin, or the colon-separated
list in CERBERUS_FLEET_BIN_DIRS. The JSON schema is documented in docs/fleet.md.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			po := fleetprobe.Options{
				BinDirs:     fleetBinDirs(cmd, opts.binDirs),
				SystemUnits: opts.systemUnits,
				Health:      !opts.noHealth,
			}
			if cache, err := os.UserCacheDir(); err == nil {
				po.HashCachePath = filepath.Join(cache, "cerberus", "fleet-probe-hashes.json")
			}
			var warnings []string
			if !opts.noRegistry {
				refs, warn := c.fleetResourceRefs()
				po.Resources = refs
				if warn != "" {
					warnings = append(warnings, warn)
				}
			}
			rep, err := fleetprobe.Probe(cmd.Context(), po)
			if err != nil {
				return err
			}
			rep.Warnings = append(warnings, rep.Warnings...)
			if opts.json {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(rep)
			}
			printFleetProbe(cmd.OutOrStdout(), rep)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&opts.json, "json", false, "print the report as JSON ("+fleetprobe.Schema+")")
	f.StringSliceVar(&opts.binDirs, "bin-dir", nil, "installed-binary directory to report (repeatable; default ~/.local/bin or $CERBERUS_FLEET_BIN_DIRS)")
	f.BoolVar(&opts.systemUnits, "system-units", true, "include system services whose executable is not part of the OS")
	f.BoolVar(&opts.noHealth, "no-health", false, "skip GETs against declared health URLs")
	f.BoolVar(&opts.noRegistry, "no-registry", false, "do not attribute services to Cerberus resources")
	return cmd
}

// fleetBinDirs is main's: --bin-dir, else CERBERUS_FLEET_BIN_DIRS (colon-separated), else
// ~/.local/bin. The probe also runs on fleet hosts with no Cerberus config, so it keeps main's
// environment variable; the serving Cerberus reads cerberus.fleet.bin_dirs instead.
func fleetBinDirs(cmd *cobra.Command, flag []string) []string {
	if cmd.Flags().Changed("bin-dir") {
		return flag
	}
	if env := os.Getenv("CERBERUS_FLEET_BIN_DIRS"); env != "" {
		return splitDirs(env)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{filepath.Join(home, ".local", "bin")}
}

func splitDirs(v string) []string {
	var dirs []string
	for _, d := range strings.Split(v, ":") {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// fleetResourceRefs reads this host's Cerberus registry in the adopted root. A host without one
// (a fleet worker) is normal and yields no refs and no warning.
func (c *cerberus) fleetResourceRefs() ([]fleetprobe.ResourceRef, string) {
	reg, err := registryFor(c)
	if err != nil {
		return nil, "cerberus registry: " + err.Error()
	}
	if _, serr := os.Stat(reg.IndexPath()); serr != nil {
		return nil, ""
	}
	resolved, err := reg.Resolve()
	if err != nil {
		return nil, "cerberus registry: " + err.Error()
	}
	host, _ := os.Hostname()
	var here []config.ResourceDef
	for _, r := range resolved.Config.Resources {
		if r.Host != "" && r.Host != host && r.Host != "local" {
			continue
		}
		here = append(here, r)
	}
	return hostmon.FleetResourceRefs(here), ""
}

func printFleetProbe(w io.Writer, r *fleetprobe.Report) {
	fmt.Fprintf(w, "host %s · %d services · %d binaries · %s\n\n", r.Host, len(r.Services), len(r.Binaries), r.Duration)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tKIND\tRESOURCE\tBUILD\tFLAGS\tUP\tHEALTH")
	for _, s := range r.Services {
		build, flags := "-", []string{}
		switch {
		case s.Image != nil:
			build = s.Image.Ref
			if s.Image.Health != "" && s.Image.Health != "healthy" {
				flags = append(flags, s.Image.Health)
			}
		case s.Artifact != nil:
			build, flags = artifactSummary(*s.Artifact)
		}
		flags = append(flags, childFlags(s)...)
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, s.Kind, valueOrDash(s.ResourceID), build,
			valueOrDash(strings.Join(flags, ",")), since(s.StartedAt), healthCell(s.Health))
	}
	_ = tw.Flush()
	if len(r.Binaries) > 0 {
		fmt.Fprintln(w)
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "BINARY\tKIND\tBUILD\tFLAGS")
		for _, b := range r.Binaries {
			build, flags := artifactSummary(b)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", filepath.Base(b.Path), b.Kind, build, valueOrDash(strings.Join(flags, ",")))
		}
		_ = tw.Flush()
	}
	for _, warn := range r.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

// childFlags are a service's child processes running a replaced or dirty binary.
func childFlags(s fleetprobe.Service) []string {
	var flags []string
	for _, c := range s.Children {
		if c.ReplacedOnDisk {
			flags = append(flags, "child-replaced:"+filepath.Base(c.Path))
		}
		if c.Go != nil && c.Go.Modified {
			flags = append(flags, "child-dirty:"+filepath.Base(c.Path))
		}
	}
	return flags
}

func healthCell(h *fleetprobe.Health) string {
	switch {
	case h == nil:
		return "-"
	case h.Error != "":
		return "error"
	}
	return fmt.Sprint(h.Status)
}

// artifactSummary renders an artifact's identity in one cell plus flags.
func artifactSummary(a fleetprobe.Artifact) (string, []string) {
	var flags []string
	if a.ReplacedOnDisk {
		flags = append(flags, "replaced-on-disk")
	}
	if a.Error != "" {
		flags = append(flags, "unreadable")
	}
	switch {
	case a.Go != nil:
		if a.Go.Modified {
			flags = append(flags, "dirty")
		}
		if a.Go.Unstamped() {
			flags = append(flags, "unstamped")
		}
		build := shortModule(a.Go.Module)
		if a.Go.Revision != "" {
			build += "@" + short(a.Go.Revision)
		} else if a.Go.ModuleVersion != "" && a.Go.ModuleVersion != "(devel)" {
			build += "@" + a.Go.ModuleVersion
		}
		if a.Release != nil {
			build += " (" + a.Release.Version + ")"
		}
		return build, flags
	case a.Script != nil:
		build := a.Script.Interpreter + " " + filepath.Base(a.Script.Path)
		if g := a.Script.Git; g != nil {
			build += "@" + short(g.Revision)
			if g.Dirty {
				flags = append(flags, "dirty")
			}
		}
		return build, flags
	case a.SHA256 != "":
		return a.Kind + " sha256:" + a.SHA256[:12], flags
	}
	return "-", flags
}

func shortModule(m string) string {
	parts := strings.Split(m, "/")
	if len(parts) > 2 {
		return strings.Join(parts[len(parts)-2:], "/")
	}
	return m
}

func short(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func since(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// ---- inventory ----

type fleetInvOptions struct {
	json     bool
	hosts    []string
	role     string
	service  string
	issues   bool
	binaries bool
	refresh  bool
}

// fetchFleetInventory reads the inventory from the serving Cerberus.
func fetchFleetInventory(cmd *cobra.Command, client func() (*apiClient, error), q hostmon.FleetInventoryQuery) (*api.FleetInventory, error) {
	cl, err := client()
	if err != nil {
		return nil, err
	}
	vals := url.Values{}
	if len(q.Hosts) > 0 {
		vals.Set("hosts", strings.Join(q.Hosts, ","))
	}
	if q.Role != "" {
		vals.Set("role", q.Role)
	}
	if q.Refresh {
		vals.Set("refresh", "true")
	}
	path := "/fleet/inventory"
	if enc := vals.Encode(); enc != "" {
		path += "?" + enc
	}
	var inv api.FleetInventory
	if err := cl.get(cmd.Context(), path, &inv); err != nil {
		return nil, err
	}
	return &inv, nil
}

func fleetInventoryCommand(client func() (*apiClient, error)) *cobra.Command {
	var opts fleetInvOptions
	cmd := &cobra.Command{
		Use:   "inventory",
		Short: "What runs on every host and what it was built from",
		Long: `Inventory probes every host in hosts.yaml (or --host / --role) and reports each
service, container and installed binary with its build, flags (dirty,
unstamped, replaced-on-disk), how many commits it is behind its repository's
default branch with the merged pull requests it lacks, and executables that
differ across hosts.

The serving Cerberus probes its own host in process. Other hosts are probed
over their reach.ssh with a fixed command that runs a probe staged by
'cerberus fleet stage-probe'. A host's fleet.bin_dirs label (colon-separated)
names the installed-binary directories to report there.

"Behind" is computed from local checkouts found under cerberus.fleet.repo_roots
(default ~/dev) against their last fetch of origin's default branch.
Results are cached for a minute; --refresh probes again.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inv, err := fetchFleetInventory(cmd, client, hostmon.FleetInventoryQuery{Hosts: opts.hosts, Role: opts.role, Refresh: opts.refresh})
			if err != nil {
				return err
			}
			if opts.json {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(inv)
			}
			printFleetInventory(cmd.OutOrStdout(), inv, opts)
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&opts.json, "json", false, "print the inventory as JSON ("+hostmon.FleetInventorySchema+")")
	f.StringSliceVar(&opts.hosts, "host", nil, "only these hosts (repeatable or comma-separated)")
	f.StringVar(&opts.role, "role", "", "only hosts with this role")
	f.StringVar(&opts.service, "service", "", "only services and binaries whose name or resource contains this")
	f.BoolVar(&opts.issues, "issues", false, "only rows with a flag or commits behind")
	f.BoolVar(&opts.binaries, "binaries", false, "also list installed binaries")
	f.BoolVar(&opts.refresh, "refresh", false, "probe again instead of using the one-minute cache")
	return cmd
}

func fleetStageProbeCommand(client func() (*apiClient, error)) *cobra.Command {
	var hostsFlag []string
	var role, approvalID string
	var ack bool
	cmd := &cobra.Command{
		Use:   "stage-probe",
		Short: "Copy this cerberus build to hosts as their fleet probe",
		Long: `Stage-probe copies the serving cerberus binary to each selected host over its
reach.ssh, as ~/.local/share/cerberus/fleet-probe/cerberus, so 'cerberus fleet
inventory' can probe it. Hosts of another OS or architecture and hosts already
at this build are skipped. It writes to the hosts, so it needs --ack.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !ack {
				return fmt.Errorf("stage-probe writes a file on each selected host; pass --ack to proceed")
			}
			cl, err := client()
			if err != nil {
				return err
			}
			var res []api.FleetStageResult
			body := api.FleetStageBody{Hosts: strings.Join(hostsFlag, ","), Role: role, Acknowledged: true, ApprovalID: approvalID}
			if err := cl.post(cmd.Context(), "/fleet/stage-probe", body, &res); err != nil {
				return pendingHint(err, approvalID)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "HOST\tSTATUS\tREASON")
			for _, r := range res {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, r.Status, valueOrDash(r.Reason))
			}
			return tw.Flush()
		},
	}
	g := cmd.Flags()
	g.StringSliceVar(&hostsFlag, "host", nil, "only these hosts (repeatable or comma-separated)")
	g.StringVar(&role, "role", "", "only hosts with this role")
	g.BoolVar(&ack, "ack", false, "acknowledge that this writes the probe to each host")
	g.StringVar(&approvalID, "approval", "", "run under this approval, once the owner has approved it on the console")
	return cmd
}

type invRow struct {
	host, name, kind, resource, build, flags, behind, up, health string
	interesting                                                  bool
}

func printFleetInventory(w io.Writer, inv *api.FleetInventory, opts fleetInvOptions) {
	cached := ""
	if inv.Cached {
		cached = " (cached)"
	}
	fmt.Fprintf(w, "fleet inventory · %d hosts · %s%s\n\n", len(inv.Hosts), inv.Duration, cached)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tROLE\tSTATUS\tSERVICES\tBINARIES\tNOTE")
	for _, h := range inv.Hosts {
		ns, nb := "-", "-"
		if h.Report != nil {
			ns, nb = fmt.Sprint(len(h.Report.Services)), fmt.Sprint(len(h.Report.Binaries))
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", h.Name, valueOrDash(h.Role), h.Status, ns, nb, valueOrDash(h.Reason))
	}
	_ = tw.Flush()

	var rows []invRow
	match := func(parts ...string) bool {
		if opts.service == "" {
			return true
		}
		for _, p := range parts {
			if strings.Contains(strings.ToLower(p), strings.ToLower(opts.service)) {
				return true
			}
		}
		return false
	}
	for _, h := range inv.Hosts {
		if h.Report == nil {
			continue
		}
		for _, s := range h.Report.Services {
			if !match(s.Name, s.ResourceID) {
				continue
			}
			row := invRow{host: h.Name, name: s.Name, kind: s.Kind, resource: valueOrDash(s.ResourceID), up: since(s.StartedAt), behind: "-"}
			var flags []string
			switch {
			case s.Image != nil:
				row.build = s.Image.Ref
			case s.Artifact != nil:
				row.build, flags = artifactSummary(*s.Artifact)
				row.behind = behindCell(s.Artifact.Upstream)
			}
			flags = append(flags, childFlags(s)...)
			row.health = healthCell(s.Health)
			row.flags = valueOrDash(strings.Join(flags, ","))
			row.interesting = len(flags) > 0 || (row.behind != "-" && row.behind != "0")
			rows = append(rows, row)
		}
		if opts.binaries {
			for _, b := range h.Report.Binaries {
				name := filepath.Base(b.Path)
				if !match(name) {
					continue
				}
				build, flags := artifactSummary(b)
				row := invRow{host: h.Name, name: name, kind: "binary", resource: "-", build: build, up: "-", health: "-",
					flags: valueOrDash(strings.Join(flags, ",")), behind: behindCell(b.Upstream)}
				row.interesting = len(flags) > 0 || (row.behind != "-" && row.behind != "0")
				rows = append(rows, row)
			}
		}
	}
	if opts.issues {
		kept := rows[:0]
		for _, r := range rows {
			if r.interesting {
				kept = append(kept, r)
			}
		}
		rows = kept
	}
	if len(rows) > 0 {
		fmt.Fprintln(w)
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "HOST\tSERVICE\tKIND\tRESOURCE\tBUILD\tFLAGS\tBEHIND\tUP\tHEALTH")
		for _, r := range rows {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.host, r.name, r.kind, r.resource, r.build, r.flags, r.behind, r.up, r.health)
		}
		_ = tw.Flush()
	}
	if len(inv.Drift) > 0 {
		fmt.Fprintln(w, "\nDRIFT (same executable, different builds across hosts)")
		for _, d := range inv.Drift {
			if !match(d.Name, d.Module) {
				continue
			}
			builds := make([]string, 0, len(d.Builds))
			for b := range d.Builds {
				builds = append(builds, b)
			}
			sort.Strings(builds)
			parts := make([]string, 0, len(builds))
			for _, b := range builds {
				parts = append(parts, b+" on "+strings.Join(d.Builds[b], ","))
			}
			fmt.Fprintf(w, "  %s (%s): %s\n", d.Name, shortModule(d.Module), strings.Join(parts, "; "))
		}
	}
}

// behindCell renders commits behind, with the first merged PRs it lacks.
func behindCell(u *fleetprobe.Upstream) string {
	if u == nil || u.Behind == nil {
		return "-"
	}
	cell := fmt.Sprint(*u.Behind)
	if n := len(u.Merged); n > 0 {
		var prs []string
		for i, pr := range u.Merged {
			if i == 3 {
				prs = append(prs, fmt.Sprintf("+%d", n-3))
				break
			}
			prs = append(prs, fmt.Sprintf("#%d", pr.Number))
		}
		cell += " (" + strings.Join(prs, " ") + ")"
	}
	return cell
}

// registryIndexPaths are the config paths the registry index loads, for the audit's
// stale-descriptor check.
func registryIndexPaths(reg *registry.Registry) ([]string, error) {
	idx, err := registry.LoadIndex(reg.IndexPath())
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(idx.Entries))
	for _, e := range idx.Entries {
		out = append(out, e.Path)
	}
	return out, nil
}
