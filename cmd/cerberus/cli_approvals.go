package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// The approvals verbs on the CLI: the old `approvals list|show|approve|deny|revoke|ack-break-glass`
// (cmd/cerberus cmd_approvals.go and cmd_approvals_decide.go on main), with the old flags, over
// GET /api/approvals[/{id}] and POST /api/approvals/{id}/decide|revoke|ack-break-glass with the
// CLI's key.
//
// Deciding is a grant, not a surface: any principal holding cerberus.approve decides an approval,
// here, on the console or over MCP, and the server checks the scope (and, when
// cerberus.approvals.allow_self_approval is off, that the decider did not ask for it). A key
// without the scope is refused 403 and told so. With --browser, approve opens the console's page
// for the approval instead of deciding it here.

// upgradeNote is main's cerbapi.UpgradeNote: an approval met with the older passkey proof,
// expired by the old build and carried over by the import.
const upgradeNote = "re-approval required: approved with the older passkey proof, which this Cerberus no longer accepts; ask again"

// approvalsSource is what the list and show name as where they read from (old: "the daemon").
const approvalsSource = "the serving Cerberus"

// approvalsCommand is `approvals` with list, show, approve and deny, against the server client
// returns.
func approvalsCommand(client func() (*apiClient, error)) *cobra.Command {
	var output, status, reason string
	var browser bool
	group := &cobra.Command{
		Use:   "approvals",
		Short: "List, show, approve and deny approval requests",
		Long: `Operations that policy says need approval wait here as approval requests. An
approval moves from pending to approved or denied, and an approved one is used
once (consumed), expires, or is revoked. Every transition is in the audit log.

The serving Cerberus holds the requests; these commands read and decide them
with the CLI's key.

A request is decided by any principal holding the cerberus.approve scope: a
key that holds it, here ('approve', 'deny'), or a signed-in user that holds
it, on the console's approvals page. Whether a principal may approve a request
it asked for itself is the operator's setting
(cerberus.approvals.allow_self_approval).`,
	}
	group.PersistentFlags().StringVarP(&output, "output", "o", outputText, "output format: text|json")

	list := &cobra.Command{
		Use:   "list",
		Short: "List approval requests, newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client()
			if err != nil {
				return err
			}
			var l gate.ApprovalList
			if err = cl.get(cmd.Context(), "/approvals", &l); err != nil {
				return err
			}
			if status != "" {
				var kept []approval.Approval
				for _, a := range l.Approvals {
					if strings.EqualFold(string(a.Status), status) {
						kept = append(kept, a)
					}
				}
				l.Approvals = kept
			}
			if output == outputJSON {
				return printJSON(cmd.OutOrStdout(), l)
			}
			return writeApprovalList(cmd.OutOrStdout(), l, approvalsSource)
		},
	}
	list.Flags().StringVar(&status, "status", "", "only approvals in this status (pending, approved, denied, expired, consumed, revoked)")

	show := &cobra.Command{
		Use:   "show <approval-id>",
		Short: "Show one approval request and what happened to it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := getApproval(cmd, client, args[0])
			if err != nil {
				return err
			}
			if output == outputJSON {
				return printJSON(cmd.OutOrStdout(), a)
			}
			return writeApproval(cmd.OutOrStdout(), a, approvalsSource)
		},
	}

	decide := func(approve bool) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			cl, err := client()
			if err != nil {
				return err
			}
			id := args[0]
			if approve && browser {
				return openConsoleApproval(cmd.OutOrStdout(), cl, id)
			}
			var decided approval.Approval
			err = cl.post(cmd.Context(), "/approvals/"+url.PathEscape(id)+"/decide", gate.ApprovalDecisionArgs{Approve: approve, Reason: reason}, &decided)
			if err != nil {
				return decideRefusal(err, cl, id)
			}
			if approve && decided.Status == approval.Pending {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Approved %s: %s. It stays pending until %d distinct principals holding %s approve it.\n",
					decided.ID, approvalProgress(decided), decided.RequiredApprovers(), api.ScopeApprove)
				return err
			}
			if approve {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Approved %s. The requester retries the operation with the approval id.\n", decided.ID)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Denied %s. The operation it was asked for will not run under it.\n", decided.ID)
			return err
		}
	}
	approve := &cobra.Command{
		Use:   "approve <approval-id>",
		Short: "Approve a pending request (needs cerberus.approve)",
		Long: `Approve a pending approval request with the CLI's key, which must hold the
cerberus.approve scope; read it first with 'cerberus approvals show <id>'. The
requester then retries the operation with the approval id.

With --browser, this decides nothing: it prints the console's page for the
request, and opens it, so it can be approved there by a signed-in user holding
cerberus.approve.`,
		Args: cobra.ExactArgs(1),
		RunE: decide(true),
	}
	approve.Flags().BoolVar(&browser, "browser", false, "open the console's page for the request instead of approving it here")
	approve.Flags().StringVar(&reason, "reason", "", "why, for the record")
	deny := &cobra.Command{
		Use:   "deny <approval-id>",
		Short: "Deny a pending request (needs cerberus.approve)",
		Long:  "Deny a pending approval request with the CLI's key, which must hold the cerberus.approve scope.",
		Args:  cobra.ExactArgs(1),
		RunE:  decide(false),
	}
	deny.Flags().StringVar(&reason, "reason", "", "why, for the record")

	// revoke and ack-break-glass are main's too, over their routes, which need the same scope.
	var note string
	act := func(path string, body func() any, done string) func(cmd *cobra.Command, args []string) error {
		return func(cmd *cobra.Command, args []string) error {
			cl, err := client()
			if err != nil {
				return err
			}
			var got approval.Approval
			if err = cl.post(cmd.Context(), "/approvals/"+url.PathEscape(args[0])+"/"+path, body(), &got); err != nil {
				return decideRefusal(err, cl, args[0])
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), done+"\n", got.ID)
			return err
		}
	}
	revoke := &cobra.Command{
		Use:   "revoke <approval-id>",
		Short: "Withdraw an approval before it is used (needs cerberus.approve)",
		Args:  cobra.ExactArgs(1),
		RunE: act("revoke", func() any { return gate.ApprovalRevokeArgs{Reason: reason} },
			"Revoked %s; it can no longer be used."),
	}
	revoke.Flags().StringVar(&reason, "reason", "", "why, for the record")
	ackBreakGlass := &cobra.Command{
		Use:   "ack-break-glass <approval-id>",
		Short: "Acknowledge a break-glass use, closing its follow-up (needs cerberus.approve)",
		Long: `A break-glass use stays in ` + "`cerberus status`" + ` until a principal holding
cerberus.approve acknowledges it, here or on the console, so one is not slept
through. This records who acknowledged it, with an optional --note.`,
		Args: cobra.ExactArgs(1),
		RunE: act("ack-break-glass", func() any { return map[string]string{"note": note} },
			"Acknowledged the break glass %s; it leaves `cerberus status`."),
	}
	ackBreakGlass.Flags().StringVar(&note, "note", "", "a note for the record")

	group.AddCommand(list, show, approve, deny, revoke, ackBreakGlass)
	return group
}

// decideRefusal is the CLI's answer to a refused decision (or revoke, or acknowledgment): a key
// without cerberus.approve is told that is what it lacks and where else it can be done; an unknown id is old's answer;
// anything else (not pending, expired, a self-approval the operator's setting refuses) is the
// server's text.
func decideRefusal(err error, cl *apiClient, id string) error {
	var refused *apiError
	if !errors.As(err, &refused) {
		return err
	}
	switch {
	case refused.Status == http.StatusForbidden && refused.Code == "scope_required":
		return redact.GuidanceWrap(err, "the API key in %s needs the %s scope to decide approvals: create a key with --scope %s, "+
			"or decide %s on the console, signed in as a user holding it", cl.keyFile, api.ScopeApprove, api.ScopeApprove, id)
	case refused.Code == "not_found":
		return redact.Guidance("no approval %q; `cerberus approvals list` shows them", id)
	}
	return err
}

// openURL opens u in the operator's browser. Tests swap it.
var openURL = func(u string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, u).Start() //nolint:gosec // the console's own address and a fixed path
}

// openConsoleApproval prints, and opens, the serving Cerberus's console page for approval id.
func openConsoleApproval(out io.Writer, cl *apiClient, id string) error {
	link := strings.TrimSuffix(cl.base, "/api") + gate.ConsoleApprovalLink(id)
	_, _ = fmt.Fprintf(out, "Approve %s on the console, signed in as a user holding %s:\n  %s\n", id, api.ScopeApprove, link)
	if err := openURL(link); err != nil {
		_, _ = fmt.Fprintf(out, "Open it in your browser (%v)\n", err)
	}
	return nil
}

// getApproval reads one approval, with old's answer for an unknown id.
func getApproval(cmd *cobra.Command, client func() (*apiClient, error), id string) (approval.Approval, error) {
	cl, err := client()
	if err != nil {
		return approval.Approval{}, err
	}
	var a approval.Approval
	err = cl.get(cmd.Context(), "/approvals/"+url.PathEscape(id), &a)
	var refused *apiError
	if errors.As(err, &refused) && refused.Code == "not_found" {
		return a, fmt.Errorf("no approval %q; `cerberus approvals list` shows them", id)
	}
	return a, err
}

// writeApprovalList is old's table.
func writeApprovalList(w io.Writer, list gate.ApprovalList, source string) error {
	for _, p := range list.Problems {
		_, _ = fmt.Fprintf(w, "Warning: the approvals store: %s\n", p)
	}
	if len(list.Approvals) == 0 {
		_, err := fmt.Fprintf(w, "No approval requests (from %s).\n", source)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "ID\tSTATUS\tOPERATION\tTARGET\tREQUESTED BY\tCHANNEL\tEXPIRES")
	for _, a := range list.Approvals {
		status := string(a.Status)
		if a.ExpiredReason == upgradeNote {
			status += " (re-approval required)"
		}
		if a.Approvers > 1 {
			status += " (" + approvalProgress(a) + ")"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s.%s\t%s\t%s\t%s\t%s\n", a.ID, status, a.Connector, a.Operation, approvalTarget(a),
			who(a.Principal.Kind, a.Principal.Via, a.Principal.Client), a.Channel, expiry(a))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "(from %s)\n", source)
	return err
}

// writeApproval is old's record, line for line; "Decide with" is the server's approve_with.
func writeApproval(w io.Writer, a approval.Approval, source string) error {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	p("Approval %s: %s\n", a.ID, a.Status)
	if bg := a.BreakGlass; bg != nil {
		p("  BREAK GLASS:  %q (target typed: %s)\n", bg.Reason, bg.Typed)
		if bg.AckedAt.IsZero() {
			p("  Follow-up:    open; a principal holding %s closes it with `cerberus approvals ack-break-glass %s` or on the console: %s\n",
				api.ScopeApprove, a.ID, gate.ConsoleApprovalLink(a.ID))
		} else {
			p("  Follow-up:    acknowledged at %s\n", bg.AckedAt.UTC().Format(time.RFC3339))
		}
	}
	p("  Operation:    %s.%s [%s]\n", a.Connector, a.Operation, a.Effect)
	p("  Target:       %s\n", approvalTarget(a))
	p("  Requested by: %s at %s\n", who(a.Principal.Kind, a.Principal.Via, a.Principal.Client), a.CreatedAt.UTC().Format(time.RFC3339))
	p("  Why:          rule %s", a.Rule)
	if a.Reason != "" {
		p(": %s", a.Reason)
	}
	p("\n  How:          %s, scope %s, expires %s\n", a.Channel, a.Scope, expiry(a))
	if a.ExpiredReason != "" {
		p("  Expired:      %s\n", a.ExpiredReason)
	}
	if a.PlanHash != "" {
		p("  Plan:         %s\n", a.PlanHash)
	}
	writeShown(w, a.Shown)
	if a.Approvers > 1 {
		// Only an approval asking for more than one approver: one approver reads as it always did.
		p("  Approvers:    %s\n", approvalProgress(a))
		for i, d := range a.Approvals {
			p("    %d. %s at %s", i+1, who(d.By.Kind, d.By.Via, d.By.Client), d.At.UTC().Format(time.RFC3339))
			if d.KeyFingerprint != "" {
				p(" with key %s", d.KeyFingerprint)
			}
			p("\n")
		}
	}
	if d := a.Decision; d != nil {
		verb := "denied"
		if d.Approve {
			verb = "approved"
		}
		p("  Decision:     %s by %s at %s", verb, who(d.By.Kind, d.By.Via, d.By.Client), d.At.UTC().Format(time.RFC3339))
		if d.KeyFingerprint != "" {
			p(" with key %s", d.KeyFingerprint)
		}
		if d.SameSurface {
			p(" (passkey, same surface)")
		}
		p("\n")
	}
	if !a.ConsumedAt.IsZero() {
		p("  Used:         %s by operation %s\n", a.ConsumedAt.UTC().Format(time.RFC3339), a.ConsumedOperationID)
	}
	if !a.RevokedAt.IsZero() {
		p("  Revoked:      %s\n", a.RevokedAt.UTC().Format(time.RFC3339))
	}
	if a.Status == approval.Pending {
		p("  Decide with:  %s\n", gate.ApproveWith(a))
	}
	_, err := fmt.Fprintf(w, "(from %s)\n", source)
	return err
}

// writeShown is old's: the plan the approval binds to and the call's arguments, as stored.
func writeShown(w io.Writer, shown *approval.Shown) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	if shown == nil {
		p("  What it runs: not recorded with this approval (it was asked for before approvals stored their plan); decide on the operation and target above, or deny and ask again\n")
		return
	}
	untrusted := map[string]bool{}
	for _, ptr := range shown.Untrusted {
		untrusted[ptr] = true
	}
	section := func(title string, data []byte, note string) {
		if len(data) == 0 {
			return
		}
		p("\n  %s", title)
		if note != "" {
			p("  (%s)", note)
		}
		p("\n")
		var pretty bytes.Buffer
		if json.Indent(&pretty, data, "    ", "  ") != nil {
			pretty.Reset()
			pretty.Write(data)
		}
		p("    %s\n", pretty.String())
	}
	const requester = "written by the requester, not Cerberus: check it, do not take its word"
	planNote := ""
	if untrusted["/plan/preview"] {
		planNote = "its preview echoes the arguments, " + requester
	}
	section("Plan it binds to:", shown.Plan, planNote)
	argsNote := ""
	if untrusted["/arguments"] {
		argsNote = requester
	}
	section("Arguments:", shown.Arguments, argsNote)
	if len(shown.Flagged) > 0 {
		p("\n  ! Look closely at %s: shown as it will run, though it looks like it carries a credential, a command substitution or a hidden character (a hidden character is shown escaped, a field named for a credential is hidden). Nothing the requester wrote was rewritten.\n", strings.Join(shown.Flagged, ", "))
	}
	if shown.Truncated {
		p("  (Part of this was too large to store with the approval; the approval still binds the whole plan by its hash.)\n")
	}
	p("\n")
}

// approvalProgress is "k of N approved" for an approval asking for more than one approver.
func approvalProgress(a approval.Approval) string {
	return fmt.Sprintf("%d of %d approved", a.ApprovedBy(), a.RequiredApprovers())
}

func approvalTarget(a approval.Approval) string {
	name := a.Target.Resource
	if name == "" {
		name = a.Target.Kind
	}
	return fmt.Sprintf("%s [%s/%s/%s]", name, valueOrDash(a.Target.Env), valueOrDash(a.Target.Owner), valueOrDash(a.Target.Admin))
}

func who(kind, via, client string) string {
	s := kind
	if via != "" {
		s += " via " + via
	}
	if client != "" {
		s += " (" + client + ")"
	}
	return s
}

func expiry(a approval.Approval) string {
	if a.ExpiresAt.IsZero() {
		return "-"
	}
	return a.ExpiresAt.UTC().Format(time.RFC3339)
}

// approvalsCommand is the approvals group against the serving Cerberus.
func (c *cerberus) approvalsCommand() *cobra.Command {
	return approvalsCommand(func() (*apiClient, error) { return newAPIClient(c.app, c.home) })
}
