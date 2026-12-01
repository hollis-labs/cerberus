package main

import (
	"fmt"
	"io"
	"net/url"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
)

// `portfolio health` on the CLI: main's cmd_portfolio.go, with main's flags and output, over
// slice 8b's GET /api/portfolio/health with the CLI's key. Main built the projection in process
// when no daemon answered; here the serving Cerberus builds it, and records the read.

func portfolioCommand(client func() (*apiClient, error)) *cobra.Command {
	group := &cobra.Command{
		Use:   "portfolio",
		Short: "Combined portfolio health and cross-fleet observation",
		Long: `Read-only portfolio views across hosts, projects, deployments, shared
Docker containers, and connectors.

Subcommands:
  health   combined portfolio health projection (cerberus.portfolio.health.v1)`,
	}
	var jsonFlag, includeUnsupervised bool
	var output, mode, project, host, kind, rollupStatus string
	health := &cobra.Command{
		Use:   "health",
		Short: "Combined portfolio health projection across hosts, projects, and deployments",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			for k, v := range map[string]string{"mode": mode, "project": project, "host": host, "kind": kind, "rollup_status": rollupStatus} {
				if v != "" {
					q.Set(k, v)
				}
			}
			q.Set("include_unsupervised", strconv.FormatBool(includeUnsupervised))
			var proj *api.PortfolioHealthProjection
			if err := getWith(cmd, client, "/portfolio/health?"+q.Encode(), &proj); err != nil {
				return err
			}
			if jsonFlag || output == outputJSON {
				return printJSON(cmd.OutOrStdout(), proj)
			}
			return writePortfolioHealth(cmd.OutOrStdout(), proj)
		},
	}
	f := health.Flags()
	f.StringVarP(&output, "output", "o", outputText, "output format: text|json")
	f.BoolVar(&jsonFlag, "json", false, "output JSON")
	f.StringVar(&mode, "mode", api.PortfolioModeCached, "observation mode: cached or live_bounded")
	f.StringVar(&project, "project", "", "filter to one project ID")
	f.StringVar(&host, "host", "", "filter to one host name")
	f.StringVar(&kind, "kind", "", "filter by deployment kind (local_service, remote_service, shared_infra, connector_handle)")
	f.StringVar(&rollupStatus, "rollup-status", "", "filter by rollup status")
	f.BoolVar(&includeUnsupervised, "include-unsupervised", true, "include unsupervised connector handles")
	group.AddCommand(health)
	return group
}

// writePortfolioHealth is main's text projection.
func writePortfolioHealth(w io.Writer, p *api.PortfolioHealthProjection) error {
	if p == nil {
		return nil
	}
	_, _ = fmt.Fprintf(w, "Portfolio Health (%s) — controller=%s overall=%s generated=%s\n",
		p.Contract, p.ControllerID, p.Summary.OverallStatus, p.GeneratedAt)
	_, _ = fmt.Fprintf(w, "Hosts: %d | Projects: %d | Deployments: %d (healthy=%d degraded=%d down=%d expected_stopped=%d unsupervised=%d unknown=%d)\n\n",
		len(p.Hosts),
		len(p.Projects),
		len(p.Deployments),
		p.Summary.ByStatus[api.RollupHealthy],
		p.Summary.ByStatus[api.RollupDegraded],
		p.Summary.ByStatus[api.RollupDown],
		p.Summary.ByStatus[api.RollupExpectedStopped],
		p.Summary.ByStatus[api.RollupUnsupervised],
		p.Summary.ByStatus[api.RollupUnknown],
	)

	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if len(p.Hosts) > 0 {
		_, _ = fmt.Fprintln(tw, "HOST\tLIFECYCLE\tREACHABILITY\tREADINESS\tROLLUP\tTRANSPORT")
		for _, h := range p.Hosts {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s (%s)\t%s\t%s\n",
				h.Name, h.Lifecycle, h.Reachability, h.Readiness, h.ReadinessSource, h.RollupStatus, valueOrDash(h.Transport))
		}
		_, _ = fmt.Fprintln(tw)
	}
	if len(p.Projects) > 0 {
		_, _ = fmt.Fprintln(tw, "PROJECT\tROLLUP\tHEALTHY\tDEGRADED\tDOWN\tEXP_STOPPED\tUNSUPERVISED")
		for _, pr := range p.Projects {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%d\n",
				pr.ID,
				pr.RollupStatus,
				pr.ResourceCounts[api.RollupHealthy],
				pr.ResourceCounts[api.RollupDegraded],
				pr.ResourceCounts[api.RollupDown],
				pr.ResourceCounts[api.RollupExpectedStopped],
				pr.ResourceCounts[api.RollupUnsupervised],
			)
		}
		_, _ = fmt.Fprintln(tw)
	}
	if len(p.Deployments) > 0 {
		_, _ = fmt.Fprintln(tw, "DEPLOYMENT\tPROJECT\tHOST\tKIND\tDESIRED\tOBSERVED\tREADINESS\tROLLUP")
		for _, d := range p.Deployments {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				d.ID, valueOrDash(d.ProjectID), d.Host, d.Kind, d.DesiredState, d.ObservedState, d.Readiness, d.RollupStatus)
		}
	}
	return tw.Flush()
}
