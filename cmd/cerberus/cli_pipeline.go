package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/domain"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/pipeline"
	"github.com/hollis-labs/cerberus/internal/redact"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// The pipeline verbs on the CLI: main's `pipeline list|show|plan|run` (cmd_pipeline.go), with
// main's flags and output, over slice 8b's GET /api/pipelines, GET /api/pipelines/{id} and POST
// /api/pipelines/{id}/run with the CLI's key. A run needs cerberus.operate and passes the gate;
// a policy approval is decided by a holder of cerberus.approve (approval_pending, then
// --approval <id>). A caller holding cerberus.approve can break glass with --break-glass
// --reason, on run/break-glass (cli_breakglass.go). Main's terminal confirm (tty_confirm) is not
// carried, as for the resource verbs.

// pipelineClient is what the pipeline verbs ask the serving Cerberus.
type pipelineClient interface {
	ListPipelines(ctx context.Context) ([]supervise.PipelineInfo, error)
	GetPipeline(ctx context.Context, id string) (*supervise.PipelineDetail, error)
	RunPipeline(ctx context.Context, id string, body mutationBody) (*supervise.PipelineRunResult, error)
}

// httpPipelines is pipelineClient over the API.
type httpPipelines struct{ cl *apiClient }

func (h httpPipelines) ListPipelines(ctx context.Context) ([]supervise.PipelineInfo, error) {
	var list []supervise.PipelineInfo
	return list, h.cl.get(ctx, "/pipelines", &list)
}

func (h httpPipelines) GetPipeline(ctx context.Context, id string) (*supervise.PipelineDetail, error) {
	var d *supervise.PipelineDetail
	return d, h.cl.get(ctx, "/pipelines/"+url.PathEscape(id), &d)
}

func (h httpPipelines) RunPipeline(ctx context.Context, id string, body mutationBody) (*supervise.PipelineRunResult, error) {
	var res supervise.PipelineRunResult
	if err := h.cl.post(ctx, mutationPath("/pipelines/"+url.PathEscape(id)+"/run", body), body, &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// pipelineCommand is `pipeline` against the server client returns.
func pipelineCommand(client func() (*apiClient, error)) *cobra.Command {
	pipelines := func() (pipelineClient, error) {
		cl, err := client()
		if err != nil {
			return nil, err
		}
		return httpPipelines{cl}, nil
	}
	group := &cobra.Command{
		Use:   "pipeline",
		Short: "Pipeline management",
		Long: `Pipeline definition and execution commands.

A pipeline is an ordered set of stages (each with one or more actions) defined
under 'pipelines:' in the v2 config. Stages run in dependency order with
parallel execution where possible. Pipelines are the right tool for orchestrating
multi-step deploys, releases, and operational workflows across resources.

Subcommands:
  list   list available pipelines
  show   show a pipeline definition (stages, actions, dependencies)
  run    execute a pipeline by ID`,
	}

	list := &cobra.Command{
		Use:   "list",
		Short: "List available pipelines",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := pipelines()
			if err != nil {
				return err
			}
			l, err := p.ListPipelines(cmd.Context())
			if err != nil {
				return err
			}
			return printPipelineList(cmd.OutOrStdout(), l)
		},
	}

	var ack bool
	var approval string
	var bg breakGlassFlags
	run := &cobra.Command{
		Use:   "run <pipeline-id>",
		Short: "Run a pipeline",
		Long:  "Executes a pipeline defined in the config. Stages run in dependency order with parallel execution where possible.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := pipelines()
			if err != nil {
				return err
			}
			body := mutationBody{Acknowledged: ack, ApprovalID: approval}
			if body, err = pipelineBreakGlass(cmd.Context(), p, args[0], cmd.InOrStdin(), cmd.ErrOrStderr(), body, bg); err != nil {
				return pendingHint(err, approval)
			}
			return runPipelineCommand(cmd.Context(), p, args[0], cmd.OutOrStdout(), body)
		},
	}
	// A run is exec: a stage can be a shell action (Decision 11).
	run.Flags().BoolVar(&ack, "ack", false, "acknowledge the run; a pipeline stage can run shell commands, so every run requires it")
	run.Flags().StringVar(&approval, "approval", "", "run under this approved approval id")
	bg.register(run)

	var planAck bool
	plan := &cobra.Command{
		Use:   "plan <pipeline-id>",
		Short: "Show the plan an approval of a pipeline run would bind to",
		Long: `Compute and print the plan for one pipeline run, and its hash, without
running it: every action of every stage in order (a shell command with its
directory, or the resource verb), and the pipeline's definition and each
named resource's definition as keyed digests.

This is the same function an approval is asked for and used with, so the hash
printed is the one an approval of the run would record. It is recorded like a
dry run, and runs nothing.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := pipelines()
			if err != nil {
				return err
			}
			result, err := p.RunPipeline(cmd.Context(), args[0], mutationBody{Acknowledged: planAck, Plan: true})
			if err != nil {
				return err
			}
			if result == nil || result.Plan == nil {
				if result != nil && result.Error != "" {
					return errors.New(result.Error)
				}
				return fmt.Errorf("pipeline plan %s: the serving Cerberus returned no plan", args[0])
			}
			return printJSON(cmd.OutOrStdout(), result.Plan)
		},
	}
	plan.Flags().BoolVar(&planAck, "ack", false, "plan the run as it would be sent with --ack")

	show := &cobra.Command{
		Use:   "show <pipeline-id>",
		Short: "Show pipeline details",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := pipelines()
			if err != nil {
				return err
			}
			detail, err := p.GetPipeline(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if detail == nil {
				return fmt.Errorf("pipeline %q not found", args[0])
			}
			return printPipelineDetail(cmd.OutOrStdout(), detail)
		},
	}
	group.AddCommand(list, plan, run, show)
	return group
}

// pipelineBreakGlass is body breaking glass on the run, when f asks for it: the run's plan is
// fetched and shown on errOut, and the target typed on in.
func pipelineBreakGlass(ctx context.Context, p pipelineClient, id string, in io.Reader, errOut io.Writer, body mutationBody, f breakGlassFlags) (mutationBody, error) {
	if !f.on {
		return body, nil
	}
	if err := f.check(); err != nil {
		return body, err
	}
	planBody := body
	planBody.Plan, planBody.ApprovalID, planBody.BreakGlass = true, "", nil
	shown, err := p.RunPipeline(ctx, id, planBody)
	if err != nil {
		return body, err
	}
	if shown != nil && shown.Plan == nil && shown.Error != "" {
		return body, errors.New(shown.Error)
	}
	var plan *gate.ConnectorPlan
	if shown != nil {
		plan = shown.Plan
	}
	typed, err := breakGlassTyped(in, errOut, plan, f)
	if err != nil {
		return body, err
	}
	body.BreakGlass = &gate.BreakGlassRequest{Reason: f.reason, Typed: typed}
	return body, nil
}

func printPipelineList(out io.Writer, list []supervise.PipelineInfo) error {
	if len(list) == 0 {
		_, err := fmt.Fprintln(out, "No pipelines defined. Add pipelines to your config under the 'pipelines:' key.")
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tNAME\tSTAGES\tDESCRIPTION")
	_, _ = fmt.Fprintln(w, "--\t----\t------\t-----------")
	for _, p := range list {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%s\n", p.ID, p.Name, p.Stages, p.Description)
	}
	return w.Flush()
}

func printPipelineDetail(out io.Writer, detail *supervise.PipelineDetail) error {
	data, err := redact.MarshalIndent(detail.Definition, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(data))
	return err
}

// runPipelineCommand is main's: the lookup is a hint only, the run goes to the server (which
// refuses an unknown or invalid pipeline and records the attempt), and nothing is announced
// until the run was let through.
func runPipelineCommand(ctx context.Context, client pipelineClient, id string, out io.Writer, body mutationBody) error {
	detail, err := client.GetPipeline(ctx, id)
	if err != nil {
		return err
	}
	var hint error
	switch {
	case detail == nil:
		hint = fmt.Errorf("pipeline %q not found in config; run `cerberus pipeline list` to see available pipelines", id)
	case detail.ValidationError != "":
		hint = errors.New(detail.ValidationError)
	}
	result, err := client.RunPipeline(ctx, id, body)
	if err != nil {
		return withHint(pendingHint(err, body.ApprovalID), hint)
	}
	if !result.Success {
		return withHint(errors.New(result.Error), hint)
	}
	name, defID := id, id
	if detail != nil {
		name, defID = detail.Definition.Name, detail.Definition.ID
	}
	_, _ = fmt.Fprintf(out, "Pipeline: %s (%s)\n", name, defID)
	var execution pipeline.RunResult
	if err := json.Unmarshal(result.Raw, &execution); err != nil {
		return fmt.Errorf("decode pipeline result: %w", err)
	}
	return printPipelineExecution(out, id, &execution)
}

func printPipelineExecution(out io.Writer, id string, result *pipeline.RunResult) error {
	_, _ = fmt.Fprintln(out)
	for _, sr := range result.Stages {
		var status string
		switch sr.Status {
		case domain.StateFailed:
			status = "FAILED"
		case domain.StateStopped:
			status = "skipped"
		default:
			status = "ok"
		}
		_, _ = fmt.Fprintf(out, "  %-20s %s (%s)\n", sr.Name, status, sr.Duration)
		if sr.Error != "" {
			_, _ = fmt.Fprintf(out, "    error: %s\n", sr.Error)
		}
	}
	_, _ = fmt.Fprintf(out, "\nPipeline %s: %s (%s)\n", id, result.Status, result.Duration)
	if result.Status == domain.StateFailed {
		return fmt.Errorf("pipeline failed: %s", result.Error)
	}
	return nil
}

// withHint appends what the CLI's lookup found to a refusal, as main's did.
func withHint(err, hint error) error {
	if err == nil || hint == nil {
		return err
	}
	return fmt.Errorf("%w\nhint: %s", err, hint.Error())
}
