package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/opsref"
	"github.com/hollis-labs/cerberus/internal/opssink"
)

// `cerberus deploy record` and the Ops identifier flags (main #129, docs/ops-deploy-sink.md).
// Main ran deploy record in-process and waited for its Ops post; here it is a thin client over
// POST /api/deploys/record, so the serving Cerberus writes the record on its own audit chain and
// posts the outcome (cerberus.ops.enabled) in the background, past this command's exit.

// addOpsFlags adds --ops-id, --workstream and --task to a command.
func addOpsFlags(cmd *cobra.Command) {
	cmd.Flags().String("ops-id", "", "the Ops item this deploy belongs to (else $OPS_ID, then the ops mapping in the serving Cerberus's config)")
	cmd.Flags().String("workstream", "", "the workstream this deploy belongs to, workstream:<ULID> (else $TETHER_WORKSTREAM_ID, then the ops mapping)")
	cmd.Flags().String("task", "", "the Torque task this deploy belongs to (else $TETHER_TASK_ID)")
}

// opsRefsFromCommand resolves the identifiers the caller can see: the flag, then the caller's
// environment, each separately. The serving Cerberus completes the ones still empty from its
// configured mapping (cerberus.ops.map).
func opsRefsFromCommand(cmd *cobra.Command) opsref.Refs {
	flags := opsref.Refs{}
	flags.OpsID, _ = cmd.Flags().GetString("ops-id")
	flags.WorkstreamID, _ = cmd.Flags().GetString("workstream")
	flags.Task, _ = cmd.Flags().GetString("task")
	return flags.Fill(opsref.FromEnv(os.Getenv))
}

// deployCommand is `cerberus deploy` and its one verb, record, against the server client returns.
func deployCommand(client func() (*apiClient, error)) *cobra.Command {
	deploy := &cobra.Command{
		Use:   "deploy",
		Short: "Report deploys made outside `resource deploy`",
	}
	var resource, revision, outcome, health string
	record := &cobra.Command{
		Use:   "record --resource <id> --revision <sha|tag> --outcome deployed|deploy_failed|rolled_back --health <text>",
		Short: "Record a deploy done outside `resource deploy`",
		Long: `Records the outcome of a deploy that Cerberus did not run itself (its own
release scripts for the Tether hub, outposts and Surface). The serving Cerberus
writes the same audit record that ` + "`resource deploy`" + ` writes, which drives the
same deploy.state_changed event, and posts the outcome to Ops when
cerberus.ops.enabled is set. The post is best effort and runs in the serving
Cerberus after this command returns: an Ops refusal or outage is logged there
and never makes this command fail.

Nothing is deployed or restarted; this reports a fact.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if resource == "" || outcome == "" {
				return errors.New("deploy record: --resource and --outcome are required")
			}
			if !opssink.ValidOutcome(outcome) {
				return fmt.Errorf("deploy record: --outcome %q is not one of deployed, deploy_failed, rolled_back", outcome)
			}
			cl, err := client()
			if err != nil {
				return err
			}
			refs := opsRefsFromCommand(cmd)
			var res api.DeployRecordResult
			if err = cl.post(cmd.Context(), "/deploys/record", api.DeployRecordArgs{
				Resource: resource, Revision: revision, Outcome: outcome, Health: health,
				OpsID: refs.OpsID, WorkstreamID: refs.WorkstreamID, Task: refs.Task,
			}, &res); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recorded %s %s for %s (operation %s)\n", outcome, revision, resource, res.OperationID)
			return err
		},
	}
	record.Flags().StringVar(&resource, "resource", "", "the resource that was deployed")
	record.Flags().StringVar(&revision, "revision", "", "the commit or tag that was deployed")
	record.Flags().StringVar(&outcome, "outcome", "", "deployed, deploy_failed or rolled_back")
	record.Flags().StringVar(&health, "health", "", "what the health check said (a URL and status, or text)")
	addOpsFlags(record)
	deploy.AddCommand(record)
	return deploy
}
