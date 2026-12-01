package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/opsref"
)

func TestOpsRefsFromCommandFlagThenEnv(t *testing.T) {
	cmd := &cobra.Command{Use: "x"}
	addOpsFlags(cmd)
	t.Setenv("OPS_ID", "env-ops")
	t.Setenv("TETHER_WORKSTREAM_ID", "workstream:ENV")
	t.Setenv("TETHER_TASK_ID", "CW-ENV")
	if got := opsRefsFromCommand(cmd); got != (opsref.Refs{OpsID: "env-ops", WorkstreamID: "workstream:ENV", Task: "CW-ENV"}) {
		t.Fatalf("env only: %+v", got)
	}
	if err := cmd.Flags().Set("task", "CW-FLAG"); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Flags().Set("ops-id", "flag-ops"); err != nil {
		t.Fatal(err)
	}
	if got := opsRefsFromCommand(cmd); got != (opsref.Refs{OpsID: "flag-ops", WorkstreamID: "workstream:ENV", Task: "CW-FLAG"}) {
		t.Fatalf("flag over env, each id separately: %+v", got)
	}
}

// deploy, apply, reload and ensure-fresh take the Ops flags, as on main; stop, sync and remove do
// not.
func TestResourceVerbsTakeOpsFlags(t *testing.T) {
	cmds := append(resourceMutationCommands(nil), resourceReadCommands(nil, nil)...)
	want := map[string]bool{"deploy": true, "apply": true, "reload": true, "ensure-fresh": true, "stop": false, "sync": false, "remove": false}
	seen := 0
	for _, c := range cmds {
		has, ok := want[c.Name()]
		if !ok {
			continue
		}
		seen++
		for _, f := range []string{"ops-id", "workstream", "task"} {
			if got := c.Flags().Lookup(f) != nil; got != has {
				t.Errorf("resource %s --%s present: %v, want %v", c.Name(), f, got, has)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("saw %d of the %d verbs", seen, len(want))
	}
}

// A deploy sends the identifiers it resolved (flag over environment) in the mutation body; the
// server completes the rest from its mapping.
func TestResourceDeploySendsOpsIdentifiers(t *testing.T) {
	a := &adviceServer{}
	c := a.client(t)
	t.Setenv("OPS_ID", "env-ops")
	t.Setenv("TETHER_WORKSTREAM_ID", "")
	t.Setenv("TETHER_TASK_ID", "CW-ENV")
	r := &cobra.Command{Use: "resource"}
	r.AddCommand(resourceMutationCommands(func() (*apiClient, error) { return c, nil })...)
	if _, _, err := runCLI(t, []*cobra.Command{r}, "", "resource", "deploy", "web", "--ack", "--task", "CW-1"); err != nil {
		t.Fatal(err)
	}
	if len(a.bodies) != 1 || a.bodies[0].OpsID != "env-ops" || a.bodies[0].Task != "CW-1" || a.bodies[0].WorkstreamID != "" || !a.bodies[0].Acknowledged {
		t.Fatalf("bodies: %+v", a.bodies)
	}
	a.bodies = nil
	if _, _, err := runCLI(t, []*cobra.Command{r}, "", "resource", "stop", "web", "--ack"); err != nil {
		t.Fatal(err)
	}
	if len(a.bodies) != 1 || a.bodies[0].OpsID != "" || a.bodies[0].Task != "" {
		t.Fatalf("stop carries identifiers: %+v", a.bodies)
	}
}

// `cerberus deploy record` posts the record to the serving Cerberus and prints main's line; a
// missing or intermediate outcome is refused before anything is sent.
func TestDeployRecordAtTheCLI(t *testing.T) {
	var got []api.DeployRecordArgs
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/deploys/record", func(w http.ResponseWriter, r *http.Request) {
		var b api.DeployRecordArgs
		_ = json.NewDecoder(r.Body).Decode(&b)
		got = append(got, b)
		_ = json.NewEncoder(w).Encode(api.DeployRecordResult{OperationID: "op-7", Resource: b.Resource, Outcome: b.Outcome})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := &apiClient{base: srv.URL + "/api", key: "test", keyFile: "test.key", http: srv.Client()}
	cmds := []*cobra.Command{deployCommand(func() (*apiClient, error) { return c, nil })}
	t.Setenv("OPS_ID", "")
	t.Setenv("TETHER_WORKSTREAM_ID", "workstream:ENV")
	t.Setenv("TETHER_TASK_ID", "")

	out, _, err := runCLI(t, cmds, "", "deploy", "record", "--resource", "tether-hub", "--revision", "abc1234", "--outcome", "rolled_back",
		"--health", "http://h/healthz 503", "--ops-id", "ops-x", "--task", "CW-5")
	if err != nil || out != "Recorded rolled_back abc1234 for tether-hub (operation op-7)\n" {
		t.Fatalf("record: %v %q", err, out)
	}
	want := api.DeployRecordArgs{Resource: "tether-hub", Revision: "abc1234", Outcome: "rolled_back", Health: "http://h/healthz 503",
		OpsID: "ops-x", WorkstreamID: "workstream:ENV", Task: "CW-5"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("sent %+v, want %+v", got, want)
	}
	for _, args := range [][]string{{"deploy", "record", "--resource", "x", "--outcome", "started"}, {"deploy", "record", "--outcome", "deployed"}} {
		if _, _, err := runCLI(t, []*cobra.Command{deployCommand(func() (*apiClient, error) { return c, nil })}, "", args...); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if len(got) != 1 {
		t.Fatalf("a refused record was sent: %+v", got)
	}
}
