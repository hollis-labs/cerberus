package main

import (
	"encoding/json"
	"fmt"
	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/fleetssh"
	"github.com/spf13/cobra"
	"strings"
)

func fleetSSHCommand(client func() (*apiClient, error)) *cobra.Command {
	group := &cobra.Command{Use: "ssh", Short: "Manage SSH access between registered hosts"}
	for _, action := range []string{"plan", "sync", "check"} {
		var names []string
		var body api.FleetSSHBody
		var asJSON bool
		cmd := &cobra.Command{Use: action + " [host ...]", Short: map[string]string{"plan": "Preview SSH file changes", "sync": "Back up and synchronize SSH files", "check": "Check SSH pairs involving selected hosts"}[action],
			RunE: func(cmd *cobra.Command, args []string) error {
				if action == "sync" && !body.Acknowledged {
					return fmt.Errorf("pass --ack to update fleet SSH files")
				}
				cl, err := client()
				if err != nil {
					return err
				}
				body.Hosts = strings.Join(append(names, args...), ",")
				var out fleetssh.Report
				if err := cl.post(cmd.Context(), "/fleet/ssh/"+action, body, &out); err != nil {
					return pendingHint(err, body.ApprovalID)
				}
				w := cmd.OutOrStdout()
				if asJSON {
					if err := json.NewEncoder(w).Encode(out); err != nil {
						return err
					}
				} else {
					if out.Stamp != "" {
						fmt.Fprintln(w, "backup stamp", out.Stamp)
					}
					for _, r := range out.Results {
						files := strings.Join(r.Files, ", ")
						if files == "" {
							files = "unchanged"
						}
						fmt.Fprintln(w, r.Name, files)
						if r.Rollback != "" {
							fmt.Fprintln(w, "  rollback on", r.Name, r.Rollback)
						}
					}
					for _, note := range out.Notes {
						fmt.Fprintln(w, "note", note)
					}
					for _, failure := range out.Failures {
						fmt.Fprintln(w, "FAIL", failure)
					}
					fmt.Fprintf(w, "%d ok, %d failed\n", out.OK, len(out.Failures))
				}
				if len(out.Failures) > 0 {
					return fmt.Errorf("fleet SSH %s incomplete", action)
				}
				return nil
			}}
		cmd.Flags().StringSliceVar(&names, "host", nil, "select hosts (repeatable or comma-separated)")
		cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
		if action == "sync" {
			cmd.Flags().BoolVar(&body.Acknowledged, "ack", false, "acknowledge changes")
			cmd.Flags().StringVar(&body.ApprovalID, "approval", "", "approval ID")
		}
		group.AddCommand(cmd)
	}
	return group
}
