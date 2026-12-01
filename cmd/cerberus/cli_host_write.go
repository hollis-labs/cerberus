package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/hostmon"
	"github.com/hollis-labs/cerberus/internal/hosts"
	"github.com/hollis-labs/cerberus/pkg/outpost"
)

// The host writes, history, capacity and Outpost unit actions, and the `component` group, on the
// CLI: main's cmd_host_write.go, cmd_component.go, cmd_host_actions.go and host capacity
// (cmd_host.go), with main's flags and output, as clients of slice 8b's routes with the CLI's
// key: PATCH and DELETE /api/hosts/{name}, POST /api/hosts/{name}/inventory, GET
// /api/hosts/{name}/history, POST /api/hosts/capacity, POST /api/hosts/{name}/actions/{verb}[/plan],
// and /api/components…. The writes need cerberus.admin and pass the gate; in observe mode the
// server answers 409 observe_mode. A policy approval is decided by a holder of cerberus.approve:
// the first write is answered approval_pending, and the same command with --approval-id <id> runs it.

// hostWriteFlags are shared by every write command (main's writeFlags).
type hostWriteFlags struct {
	ack      bool
	approval string
	revision string
}

func (w *hostWriteFlags) add(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&w.ack, "ack", false, "acknowledge this change to hosts.yaml (required)")
	cmd.Flags().StringVar(&w.approval, "approval-id", "", "out-of-band approval bound to this change")
	cmd.Flags().StringVar(&w.revision, "revision", "", "hosts.yaml revision this change is based on (default: the current one)")
}

// hostWriteBody is the routes' body (api writeBody).
type hostWriteBody struct {
	Revision     string                   `json:"revision,omitempty"`
	Acknowledged bool                     `json:"acknowledged,omitempty"`
	ApprovalID   string                   `json:"approval_id,omitempty"`
	Patch        map[string]any           `json:"patch,omitempty"`
	Create       bool                     `json:"create,omitempty"`
	DryRun       bool                     `json:"dry_run,omitempty"`
	Component    map[string]any           `json:"component,omitempty"`
	To           *hosts.ComponentLocation `json:"to,omitempty"`
}

// body resolves the revision as main's did: the one pinned with --revision, else the current
// one, read just before the write. The change itself is a patch applied to the file as it is
// under the lock, so a stale default cannot overwrite another writer's fields.
func (w *hostWriteFlags) body(ctx context.Context, cl *apiClient) (hostWriteBody, error) {
	rev := w.revision
	if rev == "" {
		var got struct {
			Revision string `json:"revision"`
		}
		if err := cl.get(ctx, "/hosts/_revision", &got); err != nil {
			return hostWriteBody{}, err
		}
		rev = got.Revision
	}
	return hostWriteBody{Revision: rev, Acknowledged: w.ack, ApprovalID: w.approval}, nil
}

// hostWrite sends one write and prints its result.
func hostWrite(cmd *cobra.Command, client func() (*apiClient, error), w *hostWriteFlags, asJSON func() bool, method, path string, fill func(*hostWriteBody)) error {
	cl, err := client()
	if err != nil {
		return err
	}
	body, err := w.body(cmd.Context(), cl)
	if err != nil {
		return err
	}
	fill(&body)
	var res hostmon.WriteResult
	if err = cl.do(cmd.Context(), method, path, body, &res); err != nil {
		return pendingHintFlag(err, w.approval, "--approval-id")
	}
	return printWrite(cmd.OutOrStdout(), res, asJSON())
}

// hostWriteCommands are host set, remove, inventory and history, capacity, plan and act, added
// under `host`; asJSON is the group's --json / -o json.
func hostWriteCommands(client func() (*apiClient, error), asJSON func() bool) []*cobra.Command {
	var setFlags hostWriteFlags
	var role, owner, patchJSON, patchFile string
	var labels, unlabels []string
	var create bool
	set := &cobra.Command{
		Use:   "set <name>",
		Short: "Change a host in hosts.yaml (validated, backed up, recorded in the history)",
		Long: `Change one host with flags and/or a JSON merge patch (--patch, --patch-file;
objects merge, null deletes a field, lists replace). The whole resulting
hosts.yaml is validated before anything is written; a bad change writes
nothing. Example:

  cerberus host set worker-1 --ack --patch '{"hardware":{"memory":{"total":"16GiB"}}}'`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			patch, err := readPatch(patchJSON, patchFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			if role != "" {
				patch["role"] = role
			}
			if owner != "" {
				patch["owner"] = owner
			}
			kv, err := parseLabels(labels)
			if err != nil {
				return err
			}
			for k, v := range kv {
				setPath(patch, "labels."+k, v)
			}
			for _, k := range unlabels {
				setPath(patch, "labels."+k, nil)
			}
			if len(patch) == 0 && !create {
				return fmt.Errorf("nothing to change: give --role, --owner, --label, --unlabel, --patch or --patch-file")
			}
			return hostWrite(cmd, client, &setFlags, asJSON, http.MethodPatch, "/hosts/"+url.PathEscape(args[0]), func(b *hostWriteBody) {
				b.Patch, b.Create = patch, create
			})
		},
	}
	setFlags.add(set)
	f := set.Flags()
	f.StringVar(&role, "role", "", "set the role")
	f.StringVar(&owner, "owner", "", "set the owner")
	f.StringArrayVar(&labels, "label", nil, "set a label, key=value (repeatable)")
	f.StringArrayVar(&unlabels, "unlabel", nil, "remove a label by key (repeatable)")
	f.StringVar(&patchJSON, "patch", "", "JSON merge patch of the host record")
	f.StringVar(&patchFile, "patch-file", "", "file with the JSON merge patch (- for stdin)")
	f.BoolVar(&create, "create", false, "create the host when it does not exist")

	var removeFlags hostWriteFlags
	remove := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a host from hosts.yaml (refused while components are located on it)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return hostWrite(cmd, client, &removeFlags, asJSON, http.MethodDelete, "/hosts/"+url.PathEscape(args[0]), func(*hostWriteBody) {})
		},
	}
	removeFlags.add(remove)

	var invFlags hostWriteFlags
	var dryRun bool
	inventory := &cobra.Command{
		Use:   "inventory <name>",
		Short: "Collect a host's hardware over ssh and record it (keeps notes, storage_slots, vendor ceilings, components)",
		Long: `Runs a fixed read-only collection script on the host over its reach.ssh
(dmidecode and lsblk under ` + "`sudo -n`" + `; without passwordless sudo only the
non-root facts are collected and the recorded serials and memory layout are
kept) and records the result through the same validated, backed-up, audited
and recorded write as ` + "`host set`" + `. --dry-run collects and shows the change
without writing. Replaces sysadmin/fleet/fleet-inventory.py.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := client()
			if err != nil {
				return err
			}
			// As main's: the revision is the pinned one, or none (the inventory reads the
			// file under its lock).
			body := hostWriteBody{Revision: invFlags.revision, Acknowledged: invFlags.ack, ApprovalID: invFlags.approval, DryRun: dryRun}
			var res hostmon.InventoryResult
			if err = cl.post(cmd.Context(), "/hosts/"+url.PathEscape(args[0])+"/inventory", body, &res); err != nil {
				return pendingHintFlag(err, invFlags.approval, "--approval-id")
			}
			if dryRun && !asJSON() {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "dry run: nothing was written")
			}
			return printWrite(cmd.OutOrStdout(), res.WriteResult, asJSON())
		},
	}
	invFlags.add(inventory)
	inventory.Flags().BoolVar(&dryRun, "dry-run", false, "collect and show the change; write nothing")

	history := historyCommand("history <name>", "Show the change history of a host, newest first", "/hosts/", client, asJSON)

	return []*cobra.Command{set, remove, inventory, history, capacityCommand(client, asJSON), hostActionCommand(client, true), hostActionCommand(client, false)}
}

// historyCommand is host or component history: GET <prefix>{name}/history.
func historyCommand(use, short, prefix string, client func() (*apiClient, error), asJSON func() bool) *cobra.Command {
	var limit int
	c := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := prefix + url.PathEscape(args[0]) + "/history"
			if limit != 0 {
				path += "?limit=" + strconv.Itoa(limit)
			}
			var changes []hosts.Change
			if err := getWith(cmd, client, path, &changes); err != nil {
				return err
			}
			if changes == nil {
				changes = []hosts.Change{}
			}
			return printHistory(cmd.OutOrStdout(), changes, asJSON())
		},
	}
	c.Flags().IntVar(&limit, "limit", 0, "most entries (default 100)")
	return c
}

// hostActionCommand is main's `host plan` (planning) or `host act`: one Outpost unit operation,
// printed as the server's JSON answer, one line.
func hostActionCommand(client func() (*apiClient, error), planning bool) *cobra.Command {
	name := "act"
	if planning {
		name = "plan"
	}
	var ack bool
	var approval string
	var lines int
	cmd := &cobra.Command{
		Use:   name + " <host> <units|logs|start|stop|restart> [unit]",
		Short: "Plan or execute a scoped Outpost unit operation through Cerberus policy",
		Args:  cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := outpost.Request{Verb: args[1], Lines: lines}
			if len(args) > 2 {
				request.Unit = args[2]
			}
			// The verb is a path segment here, so it is checked before it names a route, with
			// the check main's service ran.
			if err := request.Validate(); err != nil {
				return err
			}
			if request.Verb == "probe" {
				return errors.New("use the host probe operation")
			}
			path := "/hosts/" + url.PathEscape(args[0]) + "/actions/" + url.PathEscape(request.Verb)
			if planning {
				path += "/plan"
			}
			cl, err := client()
			if err != nil {
				return err
			}
			var out json.RawMessage
			body := hostmon.ActionArgs{Request: request, Acknowledged: ack, ApprovalID: approval}
			if err = cl.post(cmd.Context(), path, body, &out); err != nil {
				return pendingHintFlag(err, approval, "--approval-id")
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
	cmd.Flags().BoolVar(&ack, "ack", false, "acknowledge the requested operation")
	cmd.Flags().StringVar(&approval, "approval-id", "", "out-of-band approval bound to the plan")
	cmd.Flags().IntVar(&lines, "lines", 0, "log line limit (logs only; zero uses 100)")
	return cmd
}

// capacityOpts are the host capacity flags.
type capacityOpts struct {
	minMemory, minDisk, role, provider string
	minCPU                             int
	labels, tools                      []string
	maxAge                             time.Duration
	includeOffline, explain            bool

	minMemoryTotal, minMemoryUpgrade, minDiskSize string
	freeMemorySlots                               int
	freeSlots, diskTypes, statusIn                []string
	recentWindow                                  time.Duration
	recentMaxLoad                                 float64
	recentMinMemory, recentMinDisk                string
}

func capacityCommand(client func() (*apiClient, error), asJSON func() bool) *cobra.Command {
	var o capacityOpts
	c := &cobra.Command{
		Use:   "capacity",
		Short: "List the hosts that satisfy constraints, from recorded facts",
		Long: `Lists the hosts whose recorded facts satisfy every constraint given, in name
order. This is a filter, not a placement: Cerberus does not rank, reserve or
choose a host, and a consumer decides where work goes.

It reads recorded facts and does not probe. A host with no probe data, or data
older than --max-age, is listed as unknown with the reason; it is never
guessed to fit. Run 'cerberus host probe <name>' for fresh facts.
--explain also lists the excluded hosts and why.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q, err := capacityQuery(o)
			if err != nil {
				return err
			}
			cl, err := client()
			if err != nil {
				return err
			}
			var res api.CapacityResult
			if err = cl.post(cmd.Context(), "/hosts/capacity", q, &res); err != nil {
				return err
			}
			return printCapacity(cmd.OutOrStdout(), res, asJSON(), time.Now())
		},
	}
	f := c.Flags()
	f.StringVar(&o.minMemory, "min-memory", "", "minimum available memory, such as 4GiB")
	f.StringVar(&o.minDisk, "min-disk", "", "minimum free disk on the data mount, such as 50GB")
	f.IntVar(&o.minCPU, "min-cpu", 0, "minimum probed logical cores")
	f.StringVar(&o.role, "role", "", "declared role")
	f.StringVar(&o.provider, "provider", "", "provider")
	f.StringArrayVar(&o.labels, "label", nil, "label that must match, key=value (repeatable)")
	f.StringArrayVar(&o.tools, "tool", nil, "probed tool that must be installed: docker|tmux|tailscale|caddy (repeatable)")
	f.DurationVar(&o.maxAge, "max-age", 0, "oldest probe to judge on (default 5m)")
	f.BoolVar(&o.includeOffline, "include-offline", false, "judge offline hosts on their last measurement")
	f.StringVar(&o.minMemoryTotal, "min-memory-total", "", "installed memory at least this, such as 16GiB")
	f.StringVar(&o.minMemoryUpgrade, "min-memory-upgrade", "", "room to add at least this much memory (ceiling minus installed)")
	f.IntVar(&o.freeMemorySlots, "free-memory-slots", 0, "at least this many empty memory slots")
	f.StringArrayVar(&o.freeSlots, "free-slot", nil, "free storage slots by kind, kind=N, such as nvme_m2=1 (repeatable)")
	f.StringArrayVar(&o.diskTypes, "disk-type", nil, "a recorded disk of this type: ssd|hdd|nvme|emmc|usb|other (repeatable)")
	f.StringVar(&o.minDiskSize, "min-disk-size", "", "a recorded disk at least this large, such as 500GB")
	f.StringArrayVar(&o.statusIn, "status", nil, "monitor status must be one of: online|degraded|offline|unknown (repeatable)")
	f.DurationVar(&o.recentWindow, "recent-window", 0, "judge headroom on the worst sample in this window (default 15m when a recent limit is given)")
	f.Float64Var(&o.recentMaxLoad, "recent-max-load", 0, "load per core must stay at or below this over the window")
	f.StringVar(&o.recentMinMemory, "recent-min-memory", "", "memory available must stay at or above this over the window")
	f.StringVar(&o.recentMinDisk, "recent-min-disk", "", "free disk must stay at or above this over the window")
	f.BoolVar(&o.explain, "explain", false, "also list excluded hosts with the reason for each")
	return c
}

// capacityQuery reads the flags into the query, as main's RunE and capacityHardwareFlags did.
func capacityQuery(o capacityOpts) (api.CapacityQuery, error) {
	q := api.CapacityQuery{MinCPU: o.minCPU, Role: o.role, Provider: o.provider, RequireTools: o.tools,
		MaxStaleAge: o.maxAge, IncludeOffline: o.includeOffline, Explain: o.explain}
	size := func(flag, v string, dst *hosts.Size) error {
		if v == "" {
			return nil
		}
		z, err := hosts.ParseSize(v)
		if err != nil {
			return fmt.Errorf("--%s: %w", flag, err)
		}
		*dst = z
		return nil
	}
	if err := size("min-memory", o.minMemory, &q.MinMemoryAvailable); err != nil {
		return q, err
	}
	if err := size("min-disk", o.minDisk, &q.MinDiskFree); err != nil {
		return q, err
	}
	var err error
	if q.Labels, err = parseLabels(o.labels); err != nil {
		return q, err
	}
	for _, f := range []struct {
		flag, v string
		dst     *hosts.Size
	}{{"min-memory-total", o.minMemoryTotal, &q.MinMemoryTotal}, {"min-memory-upgrade", o.minMemoryUpgrade, &q.MinMemoryUpgrade}, {"min-disk-size", o.minDiskSize, &q.MinDiskSize}} {
		if err := size(f.flag, f.v, f.dst); err != nil {
			return q, err
		}
	}
	q.FreeMemorySlots, q.DiskTypes, q.StatusIn = o.freeMemorySlots, o.diskTypes, o.statusIn
	for _, fs := range o.freeSlots {
		kind, n, ok := strings.Cut(fs, "=")
		count, err := strconv.Atoi(n)
		if !ok || err != nil {
			return q, fmt.Errorf("--free-slot %q must be kind=N, such as nvme_m2=1", fs)
		}
		q.FreeStorageSlots = append(q.FreeStorageSlots, api.SlotNeed{Kind: kind, Min: count})
	}
	if o.recentMaxLoad > 0 || o.recentMinMemory != "" || o.recentMinDisk != "" || o.recentWindow > 0 {
		r := &api.RecentNeed{Window: o.recentWindow, MaxLoadPerCore: o.recentMaxLoad}
		if r.Window == 0 {
			r.Window = 15 * time.Minute
		}
		if err := size("recent-min-memory", o.recentMinMemory, &r.MinMemoryAvailable); err != nil {
			return q, err
		}
		if err := size("recent-min-disk", o.recentMinDisk, &r.MinDiskFree); err != nil {
			return q, err
		}
		q.Recent = r
	}
	return q, nil
}

// printCapacity is main's.
func printCapacity(out io.Writer, res api.CapacityResult, asJSON bool, now time.Time) error {
	if asJSON {
		return printJSON(out, res)
	}
	_, _ = fmt.Fprintf(out, "%d matched, %d unknown, of %d declared hosts (probe age limit %s). Facts only: not ranked, nothing reserved.\n",
		len(res.Matched), len(res.Unknown), res.Total, res.MaxStaleAge)
	if len(res.Matched) > 0 {
		_, _ = fmt.Fprintln(out)
		if err := printHostTable(out, res.Matched, now); err != nil {
			return err
		}
	}
	for _, u := range res.Unknown {
		_, _ = fmt.Fprintf(out, "\nunknown  %s: %s\n         %s\n", u.Name, strings.Join(u.Reasons, "; "), u.NextStep)
	}
	for _, x := range res.Excluded {
		_, _ = fmt.Fprintf(out, "\nexcluded %s: %s\n", x.Name, strings.Join(x.Reasons, "; "))
	}
	if len(res.Judged) > 0 {
		names := make([]string, 0, len(res.Judged))
		for n := range res.Judged {
			names = append(names, n)
		}
		sort.Strings(names)
		_, _ = fmt.Fprintln(out, "\nheadroom each matched host was judged on (worst sample in the window; facts, not a ranking):")
		for _, n := range names {
			j := res.Judged[n]
			_, _ = fmt.Fprintf(out, "  %s: %d of %d samples in %s, worst load/core %.2f, memory available min %s, disk free min %s\n",
				n, j.Samples, j.Expected, j.Window, j.WorstLoadPerCore, humanBytes(j.MinMemoryAvailable), humanBytes(j.MinDiskFree))
		}
	}
	return nil
}

// componentCommand is main's `component` group: list and get (the read side) and the writes.
func componentCommand(client func() (*apiClient, error)) *cobra.Command {
	var jsonFlag bool
	var output string
	asJSON := func() bool { return jsonFlag || output == outputJSON }
	group := &cobra.Command{
		Use:   "component",
		Short: "Spare and installed parts recorded in hosts.yaml (read-only)",
	}
	group.PersistentFlags().BoolVar(&jsonFlag, "json", false, "print JSON")
	group.PersistentFlags().StringVarP(&output, "output", "o", outputText, "output format: text|json")

	var kind, host string
	var spare bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List components (RAM, disks, CPUs, other), installed and spare",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			if kind != "" {
				q.Set("kind", kind)
			}
			if host != "" {
				q.Set("host", host)
			}
			if spare {
				q.Set("spare", "true")
			}
			path := "/components"
			if len(q) > 0 {
				path += "?" + q.Encode()
			}
			var comps []hosts.Component
			if err := getWith(cmd, client, path, &comps); err != nil {
				return err
			}
			if comps == nil {
				comps = []hosts.Component{}
			}
			if asJSON() {
				return printJSON(cmd.OutOrStdout(), comps)
			}
			return printComponentTable(cmd.OutOrStdout(), comps)
		},
	}
	list.Flags().StringVar(&kind, "kind", "", "ram|disk|cpu|other")
	list.Flags().StringVar(&host, "host", "", "only components located on this host")
	list.Flags().BoolVar(&spare, "spare", false, "only spare components")

	get := &cobra.Command{
		Use:   "get <id>",
		Short: "Show one component",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var c hosts.Component
			if err := getWith(cmd, client, "/components/"+url.PathEscape(args[0]), &c); err != nil {
				return err
			}
			if asJSON() {
				return printJSON(cmd.OutOrStdout(), c)
			}
			return printComponentTable(cmd.OutOrStdout(), []hosts.Component{c})
		},
	}

	group.AddCommand(list, get)
	group.AddCommand(componentWriteCommands(client, asJSON)...)
	group.AddCommand(historyCommand("history <id>", "Show the change history of a part, newest first", "/components/", client, asJSON))
	return group
}

// componentOpts are main's: one set shared by the component writes.
type componentOpts struct {
	hostWriteFlags
	id, kind, size, typ, speed, serial, notes string
	host, slot                                string
	spare                                     bool
	patch, patchFile                          string
}

// fields are the part's fields from --patch / --patch-file and the field flags.
func (o *componentOpts) fields(cmd *cobra.Command) (map[string]any, error) {
	m, err := readPatch(o.patch, o.patchFile, cmd.InOrStdin())
	if err != nil {
		return nil, err
	}
	for k, v := range map[string]string{"kind": o.kind, "size": o.size, "type": o.typ, "speed": o.speed, "serial": o.serial, "notes": o.notes} {
		if v != "" {
			m[k] = v
		}
	}
	return m, nil
}

func componentWriteCommands(client func() (*apiClient, error), asJSON func() bool) []*cobra.Command {
	o := &componentOpts{}
	create := &cobra.Command{
		Use:   "create --id ID --kind ram|disk|cpu|other (--spare | --host H --slot S) [--size 16GiB ...]",
		Short: "Add a spare or installed part",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			m, err := o.fields(cmd)
			if err != nil {
				return err
			}
			if o.id != "" {
				m["id"] = o.id
			}
			loc := map[string]any{}
			switch {
			case o.spare:
				loc["spare"] = true
			case o.host != "" || o.slot != "":
				loc["host"], loc["slot"] = o.host, o.slot
			}
			m["location"] = loc
			return hostWrite(cmd, client, &o.hostWriteFlags, asJSON, http.MethodPost, "/components", func(b *hostWriteBody) { b.Component = m })
		},
	}
	update := &cobra.Command{
		Use:   "update <id> [--size 16GiB] [--type ...] [--serial ...] [--notes ...] [--patch JSON]",
		Short: "Change a part's fields (not its location: use move)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := o.fields(cmd)
			if err != nil {
				return err
			}
			if len(m) == 0 {
				return fmt.Errorf("nothing to change: give --size, --type, --speed, --serial, --notes or --patch")
			}
			return hostWrite(cmd, client, &o.hostWriteFlags, asJSON, http.MethodPatch, "/components/"+url.PathEscape(args[0]), func(b *hostWriteBody) { b.Patch = m })
		},
	}
	move := &cobra.Command{
		Use:   "move <id> (--spare | --host H --slot S)",
		Short: "Move a part to a slot on a host, or to the spares",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var to hosts.ComponentLocation
			switch {
			case o.spare:
				to.Spare = true
			case o.host != "" && o.slot != "":
				to.Host, to.Slot = o.host, o.slot
			default:
				return fmt.Errorf("say where: --spare, or --host and --slot")
			}
			return hostWrite(cmd, client, &o.hostWriteFlags, asJSON, http.MethodPost, "/components/"+url.PathEscape(args[0])+"/move", func(b *hostWriteBody) { b.To = &to })
		},
	}
	remove := &cobra.Command{
		Use:   "remove <id>",
		Short: "Delete a part and free the slot it held",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return hostWrite(cmd, client, &o.hostWriteFlags, asJSON, http.MethodDelete, "/components/"+url.PathEscape(args[0]), func(*hostWriteBody) {})
		},
	}
	for _, c := range []*cobra.Command{create, update, move, remove} {
		o.add(c)
	}
	for _, c := range []*cobra.Command{create, update} {
		fl := c.Flags()
		fl.StringVar(&o.kind, "kind", "", "ram|disk|cpu|other")
		fl.StringVar(&o.size, "size", "", "size, such as 16GiB or 2TB")
		fl.StringVar(&o.typ, "type", "", "type, such as DDR4 or hdd")
		fl.StringVar(&o.speed, "speed", "", "speed, such as 3200")
		fl.StringVar(&o.serial, "serial", "", "serial number")
		fl.StringVar(&o.notes, "notes", "", "notes")
		fl.StringVar(&o.patch, "patch", "", "JSON object of further fields")
		fl.StringVar(&o.patchFile, "patch-file", "", "file with a JSON object of further fields (- for stdin)")
	}
	create.Flags().StringVar(&o.id, "id", "", "component id")
	for _, c := range []*cobra.Command{create, move} {
		fl := c.Flags()
		fl.StringVar(&o.host, "host", "", "host the part is installed in")
		fl.StringVar(&o.slot, "slot", "", "slot on that host")
		fl.BoolVar(&o.spare, "spare", false, "the part is a spare")
	}
	return []*cobra.Command{create, update, move, remove}
}

// printComponentTable is main's.
func printComponentTable(out io.Writer, comps []hosts.Component) error {
	if len(comps) == 0 {
		_, err := fmt.Fprintln(out, "No components match. Components are declared in ~/.cerberus/hosts.yaml (see docs/hosts.md).")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tKIND\tSIZE\tTYPE\tSPEED\tSERIAL\tLOCATION")
	for _, c := range comps {
		loc := "spare"
		if !c.Location.Spare {
			loc = c.Location.Host + "/" + c.Location.Slot
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Kind, hostCell(c.Size > 0, humanBytes(int64(c.Size))),
			hostCell(c.Type != "", c.Type), hostCell(c.Speed != "", c.Speed), hostCell(c.Serial != "", c.Serial), loc)
	}
	return w.Flush()
}

// printWrite is main's: the change field by field, or the result as JSON.
func printWrite(out io.Writer, res hostmon.WriteResult, asJSON bool) error {
	if asJSON {
		return printJSON(out, res)
	}
	if !res.Changed {
		_, err := fmt.Fprintf(out, "%s %s: no change (revision %s)\n", res.Kind, res.Name, res.Revision)
		return err
	}
	_, _ = fmt.Fprintf(out, "%s %s: %s (revision %s)\n", res.Kind, res.Name, res.Op, res.Revision)
	for _, k := range changedKeys(res.Before, res.After) {
		_, _ = fmt.Fprintf(out, "  %s: %v -> %v\n", k, showValue(res.Before[k]), showValue(res.After[k]))
	}
	if res.Backup != "" {
		_, _ = fmt.Fprintf(out, "  backup: %s\n", res.Backup)
	}
	for _, w := range res.Warnings {
		_, _ = fmt.Fprintf(out, "  warning: %s\n", w)
	}
	return nil
}

// printHistory is main's: newest first, each change field by field.
func printHistory(out io.Writer, changes []hosts.Change, asJSON bool) error {
	if asJSON {
		return printJSON(out, changes)
	}
	if len(changes) == 0 {
		_, err := fmt.Fprintln(out, "No recorded changes.")
		return err
	}
	for _, c := range changes {
		_, _ = fmt.Fprintf(out, "%s  %s  %s %s  by %s\n", c.Time.Format("2006-01-02T15:04:05Z"), c.Op, c.Kind, c.Name, c.Caller)
		for _, k := range changedKeys(c.Before, c.After) {
			_, _ = fmt.Fprintf(out, "    %s: %s -> %s\n", k, showValue(c.Before[k]), showValue(c.After[k]))
		}
	}
	return nil
}

func changedKeys(before, after map[string]any) []string {
	keys := map[string]bool{}
	for k := range before {
		keys[k] = true
	}
	for k := range after {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	return sorted
}

func showValue(v any) string {
	if v == nil {
		return "(unset)"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// readPatch builds a merge patch from --patch / --patch-file ("-" is stdin).
func readPatch(inline, file string, in io.Reader) (map[string]any, error) {
	var data []byte
	switch {
	case inline != "":
		data = []byte(inline)
	case file == "-":
		b, err := io.ReadAll(in)
		if err != nil {
			return nil, err
		}
		data = b
	case file != "":
		b, err := os.ReadFile(file) //nolint:gosec // operator-named file
		if err != nil {
			return nil, err
		}
		data = b
	default:
		return map[string]any{}, nil
	}
	var m map[string]any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("the patch is not a JSON object: %w", err)
	}
	return m, nil
}

func setPath(m map[string]any, path string, v any) {
	parts := strings.Split(path, ".")
	for _, p := range parts[:len(parts)-1] {
		next, _ := m[p].(map[string]any)
		if next == nil {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}

// parseLabels reads repeated key=value flags.
func parseLabels(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("label %q must be key=value", p)
		}
		out[k] = v
	}
	return out, nil
}
