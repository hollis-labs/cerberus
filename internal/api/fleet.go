package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/hollis-labs/substrate/apierr"

	"github.com/hollis-labs/cerberus/internal/hostmon"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// The fleet routes (main's cerbapi fleet_inventory.go and fleet_snapshot_http.go, #123 and #127):
//
//   - GET /api/fleet/inventory (main's socket GET /v1/fleet/inventory), cerberus.read: what runs
//     on each host, recorded as the host contract's fleet_inventory read. Query hosts
//     (comma-separated), role and refresh, as main's.
//   - GET /api/hosts/_fleet_snapshot (main's socket GET /hosts/_fleet_snapshot), cerberus.read:
//     the bounded health page from stored samples, recorded as fleet_snapshot. Query offset and
//     limit; a bad value is 400 invalid_args before anything is recorded, as main's.
//   - POST /api/fleet/stage-probe, cerberus.admin: copies this build to the hosts as their probe,
//     gated as fleet_stage_probe (main ran it in process only, through the same gate). Body
//     {hosts, role, acknowledged, approval_id}; hosts is comma-separated, as the contract's input.
//     Observe mode answers 409 observe_mode.

// FleetInventory and the snapshot are main's shapes, defined beside the service (internal/hostmon).
type (
	FleetInventory   = hostmon.FleetInventory
	FleetSnapshot    = hostmon.FleetSnapshot
	FleetStageResult = hostmon.FleetStageResult
)

// FleetStageBody is the stage-probe body.
type FleetStageBody struct {
	Hosts        string `json:"hosts,omitempty"`
	Role         string `json:"role,omitempty"`
	Acknowledged bool   `json:"acknowledged,omitempty"`
	ApprovalID   string `json:"approval_id,omitempty"`
}

func (a *API) fleetRoutes() []Route {
	return []Route{
		{http.MethodPost, "/api/fleet/ssh/plan", ScopeRead, a.fleetSSH("plan", hostmon.OpFleetSSHPlan)},
		{http.MethodPost, "/api/fleet/ssh/check", ScopeRead, a.fleetSSH("check", hostmon.OpFleetSSHCheck)},
		{http.MethodPost, "/api/fleet/ssh/sync", ScopeAdmin, a.fleetSSH("sync", hostmon.OpFleetSSHSync)},
		{http.MethodGet, "/api/fleet/inventory", ScopeRead, a.fleetInventory},
		{http.MethodPost, "/api/fleet/stage-probe", ScopeAdmin, a.fleetStageProbe},
	}
}

// splitHosts is main's: comma-separated names, blanks dropped.
func splitHosts(s string) []string {
	var out []string
	for _, h := range strings.Split(s, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

func (a *API) fleetInventory(w http.ResponseWriter, r *http.Request) {
	if a.o.Fleet == nil {
		apierr.Write(w, http.StatusServiceUnavailable, "fleet_unavailable", "this Cerberus serves no fleet inventory", nil)
		return
	}
	v := r.URL.Query()
	q := hostmon.FleetInventoryQuery{Role: v.Get("role"), Refresh: v.Get("refresh") == "true" || v.Get("refresh") == "1",
		Hosts: splitHosts(v.Get("hosts"))}
	a.recordedRead(w, r, hostmon.OpFleetInventory, map[string]any{"hosts": strings.Join(q.Hosts, ","), "role": q.Role}, func() (any, error) {
		return a.o.Fleet.Inventory(r.Context(), q)
	})
}

func (a *API) fleetSnapshot(w http.ResponseWriter, r *http.Request) {
	q := hostmon.FleetSnapshotQuery{}
	for _, f := range []struct {
		key string
		dst *int
	}{{"offset", &q.Offset}, {"limit", &q.Limit}} {
		if raw := r.URL.Query().Get(f.key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				hostErr(w, fmt.Errorf("%w: %w", hostmon.ErrInvalid, redact.Guidance("%s must be an integer", f.key)))
				return
			}
			*f.dst = n
		}
	}
	if err := q.Validate(); err != nil {
		hostErr(w, err)
		return
	}
	limit := q.Limit
	if limit == 0 {
		limit = 100
	}
	a.hostRead(w, r, hostmon.OpFleetSnapshot, map[string]any{"offset": q.Offset, "limit": limit}, func() (any, error) {
		return a.o.HostReads.FleetSnapshot(r.Context(), q)
	})
}

func (a *API) fleetStageProbe(w http.ResponseWriter, r *http.Request) {
	if a.o.Gate == nil || a.o.Fleet == nil {
		apierr.Write(w, http.StatusConflict, "observe_mode",
			"this Cerberus is in observe mode, so it stages no fleet probe: the old Cerberus still runs every change", nil)
		return
	}
	var b FleetStageBody
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		hostErr(w, fmt.Errorf("%w: the request body could not be read", hostmon.ErrInvalid))
		return
	}
	if len(bytes.TrimSpace(data)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if derr := dec.Decode(&b); derr != nil {
			hostErr(w, fmt.Errorf("%w: the request body is not valid: %w", hostmon.ErrInvalid, derr))
			return
		}
	}
	ctx := GateContext(r.Context())
	out, err := a.o.Fleet.Stage(ctx, hostmon.FleetStageArgs{Hosts: splitHosts(b.Hosts), Role: b.Role,
		Acknowledged: b.Acknowledged, ApprovalID: b.ApprovalID})
	if errors.Is(err, hostmon.ErrNoGate) {
		apierr.Write(w, http.StatusConflict, "observe_mode", err.Error(), nil)
		return
	}
	if err != nil {
		hostErr(w, err)
		return
	}
	writeScoped(ctx, w, out)
}

type FleetSSHBody struct {
	Hosts        string `json:"hosts,omitempty"`
	Acknowledged bool   `json:"acknowledged,omitempty"`
	ApprovalID   string `json:"approval_id,omitempty"`
}

func (a *API) fleetSSH(action, op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.o.Fleet == nil || action == "sync" && a.o.Gate == nil {
			apierr.Write(w, http.StatusConflict, "fleet_unavailable", "fleet SSH operation unavailable in this mode", nil)
			return
		}
		var body FleetSSHBody
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || (body.Hosts != "" && len(splitHosts(body.Hosts)) == 0) {
			hostErr(w, fmt.Errorf("%w: invalid fleet SSH request", hostmon.ErrInvalid))
			return
		}
		ctx := GateContext(r.Context())
		run := func() (any, error) {
			return a.o.Fleet.SSH(ctx, action, splitHosts(body.Hosts), body.Acknowledged, body.ApprovalID)
		}
		if action != "sync" {
			a.recordedRead(w, r, op, map[string]any{"hosts": body.Hosts}, run)
			return
		}
		out, err := run()
		if err != nil {
			hostErr(w, err)
			return
		}
		writeScoped(ctx, w, out)
	}
}
