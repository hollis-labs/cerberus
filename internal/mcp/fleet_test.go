package mcp_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/hostmon"
	cmcp "github.com/hollis-labs/cerberus/internal/mcp"
)

// The fleet tools (main's cerberus_fleet_inventory and cerberus_fleet_snapshot) read their routes
// with main's arguments and answer the route's JSON, indented. Snapshot's offset and limit must be
// nonnegative integers (main's tool check); both are reads, so cerberus.read is enough.
func TestFleetTools(t *testing.T) {
	var got []string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		switch r.URL.Path {
		case "/api/fleet/inventory":
			_ = json.NewEncoder(w).Encode(hostmon.FleetInventory{Schema: hostmon.FleetInventorySchema, Hosts: []hostmon.FleetHost{{Name: "w1", Status: "ok"}}})
		case "/api/hosts/_fleet_snapshot":
			_ = json.NewEncoder(w).Encode(hostmon.FleetSnapshot{Schema: hostmon.FleetSnapshotSchema, StepSeconds: 300, Hosts: []hostmon.FleetSnapshotHost{}})
		default:
			http.Error(w, "unexpected", http.StatusBadRequest)
		}
	})
	app := mcpApp(t)
	if err := cmcp.Register(app, cmcp.MuxBackend{Handler: h}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, []string{api.ScopeRead})

	out, isErr := call(t, cs, "cerberus_fleet_inventory", map[string]any{"hosts": " w1, ,w2 ", "role": "worker", "refresh": true})
	var inv hostmon.FleetInventory
	if isErr || json.Unmarshal([]byte(out), &inv) != nil || inv.Schema != hostmon.FleetInventorySchema || !strings.Contains(out, "\n  \"schema\"") {
		t.Fatalf("inventory: %v %s", isErr, out)
	}
	if want := "GET /api/fleet/inventory?hosts=w1%2Cw2&refresh=true&role=worker"; got[len(got)-1] != want {
		t.Fatalf("inventory request %q, want %q", got[len(got)-1], want)
	}

	out, isErr = call(t, cs, "cerberus_fleet_snapshot", map[string]any{"offset": 2, "limit": 3})
	var snap hostmon.FleetSnapshot
	if isErr || json.Unmarshal([]byte(out), &snap) != nil || snap.Schema != hostmon.FleetSnapshotSchema {
		t.Fatalf("snapshot: %v %s", isErr, out)
	}
	if want := "GET /api/hosts/_fleet_snapshot?limit=3&offset=2"; got[len(got)-1] != want {
		t.Fatalf("snapshot request %q, want %q", got[len(got)-1], want)
	}
	n := len(got)
	for _, args := range []map[string]any{{"offset": -1.0}, {"offset": 0.1}, {"limit": "3"}} {
		if out, isErr := call(t, cs, "cerberus_fleet_snapshot", args); !isErr {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
	if len(got) != n {
		t.Fatalf("a refused call reached the route: %v", got[n:])
	}
}

func TestFleetSSHTools(t *testing.T) {
	app := mcpApp(t)
	var path string
	var input api.FleetSSHBody
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		input = api.FleetSSHBody{}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"ok":2,"failures":[]}`))
	})
	if err := cmcp.Register(app, cmcp.MuxBackend{Handler: h}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, stdioScopes)
	for _, action := range []string{"plan", "sync", "check"} {
		args := map[string]any{"hosts": "sample"}
		if action == "sync" {
			args["acknowledged"] = true
		}
		out, failed := call(t, cs, "cerberus_fleet_ssh_"+action, args)
		if failed || !strings.Contains(out, `"ok": 2`) || input.Hosts != "sample" || input.Acknowledged != (action == "sync") || path != "POST /api/fleet/ssh/"+action {
			t.Fatalf("%s %+v %s", path, input, out)
		}
	}
}
