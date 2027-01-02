package mcp

import (
	"context"
	"net/http"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/fleetssh"
)

func fleetSSHDefs() []Def {
	var defs []Def
	for _, action := range []string{"plan", "sync", "check"} {
		name := "cerberus_fleet_ssh_" + action
		props := map[string]any{"hosts": map[string]string{"type": "string", "description": "Comma-separated registered names. Defaults to all."}}
		write := action == "sync"
		if write {
			props["acknowledged"] = map[string]string{"type": "boolean", "description": "Required to change SSH files."}
			props["approval_id"] = map[string]string{"type": "string"}
		}
		desc := map[string]string{"plan": "Preview changes to managed SSH files.", "sync": "Back up and update SSH files on selected fleet members.", "check": "Run fixed SSH checks between fleet members, including pairs touching selected hosts."}
		defs = append(defs, Def{Name: name, Description: desc[action], InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": props}, ReadOnlyHint: !write, DestructiveHint: write, IdempotentHint: true, OpenWorldHint: true})
	}
	return defs
}

func init() {
	for _, action := range []string{"plan", "sync", "check"} {
		handlers["cerberus_fleet_ssh_"+action] = func(ctx context.Context, b Backend, args map[string]any) (any, error) {
			body := api.FleetSSHBody{Hosts: str(args, "hosts"), Acknowledged: boolArg(args, "acknowledged"), ApprovalID: str(args, "approval_id")}
			var result fleetssh.Report
			if err := b.Do(ctx, http.MethodPost, "/fleet/ssh/"+action, body, &result); err != nil {
				return nil, err
			}
			return indented(result)
		}
	}
}
