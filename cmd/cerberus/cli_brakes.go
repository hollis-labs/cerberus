package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/brake"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/policy"
)

// The emergency brake (§12) and the circuit breaker on the CLI: the old `lockdown`, `freeze` and
// `breaker` verbs (cmd/cerberus cmd_lockdown.go and cmd_breaker.go on main), with the old
// flags and output, over the serving Cerberus's /api/brakes routes with the CLI's key.
//
// Who may do what is the server's: engaging needs a key holding cerberus.admin. Lifting a brake
// and resetting a suspension also need cerberus.approve or an approval decided by a holder of it
// (grant-based authority): a caller whose key holds cerberus.approve does it directly; otherwise
// the first lift or reset is answered 409 approval_pending naming an out-of-band approval, a
// holder of cerberus.approve approves it (`cerberus approvals approve <id>`, or on the console),
// and the same command with --approval <id> goes through.
//
// Asking for the approval is still the old interactive act: a terminal and the typed phrase.
// Naming an approval with --approval needs neither, since the decided approval is the proof, so a
// script can carry it out once approved.

// stdIsTerminal reports whether stdin and stdout are a terminal: asking to lift or reset is
// typed by a person, as the old CLI required.
func stdIsTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) //nolint:gosec // a file descriptor fits an int
}

// brakeCommands are `lockdown`, `freeze` and `breaker`, against the server client returns.
func brakeCommands(client func() (*apiClient, error), isTerminal func() bool) []*cobra.Command {
	var reason, approvalID string
	var off bool
	var scope []string

	lockdown := &cobra.Command{
		Use:   "lockdown",
		Short: "Put Cerberus in lockdown: only plain reads run (--off lifts it)",
		Long: `Lockdown is the emergency brake: every operation but a plain read is refused,
in every enforcement mode, until it is lifted. It survives a restart.
Engaging it takes one command and no confirmation, from here (a key holding
cerberus.admin) or the console.

Lifting it (--off) needs cerberus.approve, or an approval decided by a holder
of it: on the console, or here. The first --off (on a terminal, with the typed
phrase) asks for that approval; a holder of cerberus.approve approves it
('cerberus approvals approve <id>', or on the console), and --off --approval
<id> then lifts it, with no terminal or phrase needed.

Resource auto-restarts keep running under a lockdown, to keep declared services
up.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if off {
				return liftBrake(cmd, client, isTerminal, "", "lift lockdown", approvalID)
			}
			return engageBrake(cmd, client, gate.BrakeEngageArgs{Reason: reason})
		},
	}

	freeze := &cobra.Command{
		Use:   "freeze --scope key=value... | --off <freeze-id> | list",
		Short: "Freeze the targets a scope selects: only plain reads run on them",
		Long: `A freeze is a lockdown for the targets it matches: every operation but a plain
read on them is refused and their auto-restarts pause. --scope takes id,
connector, kind, env, owner, admin or tag, as key=value, repeatable. Engaging is
one command; lifting (--off <id>) is like lifting a lockdown.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case len(args) == 1 && args[0] == "list":
				return listBrakes(cmd, client)
			case off:
				if len(args) != 1 {
					return errors.New("name the freeze to lift: cerberus freeze --off <freeze-id> (cerberus freeze list shows them)")
				}
				return liftBrake(cmd, client, isTerminal, args[0], "lift "+args[0], approvalID)
			}
			match, err := parseScope(scope)
			if err != nil {
				return err
			}
			if match == nil {
				return errors.New("name what to freeze with --scope key=value, for example --scope env=prod or --scope id=payments-db")
			}
			return engageBrake(cmd, client, gate.BrakeEngageArgs{Reason: reason, Match: match})
		},
	}
	for _, c := range []*cobra.Command{lockdown, freeze} {
		c.Flags().StringVar(&reason, "reason", "", "why, for the record and the banner")
		c.Flags().BoolVar(&off, "off", false, "lift it (needs cerberus.approve or an approval decided by a holder of it)")
		c.Flags().StringVar(&approvalID, "approval", "", "the approval, decided by a holder of cerberus.approve, that lifts it")
	}
	freeze.Flags().StringArrayVar(&scope, "scope", nil, "what to freeze, as key=value (repeatable)")

	breaker := &cobra.Command{
		Use:   "breaker",
		Short: "List and reset the agent sessions the circuit breaker suspended",
		Long: `The circuit breaker suspends an agent session after repeated real policy
denials (policy's circuit_breaker: {denials, window}). An API key is an agent,
named by its key. A suspended session's every call but a plain read is refused
as session_suspended, in every enforcement mode, until it is reset.
There is no automatic reset.`,
	}
	breakerList := &cobra.Command{
		Use:   "list",
		Short: "List suspended sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := client()
			if err != nil {
				return err
			}
			var view gate.BrakesView
			if err = cl.get(cmd.Context(), "/brakes", &view); err != nil {
				return err
			}
			return writeSuspensions(cmd.OutOrStdout(), view.State)
		},
	}
	var resetApproval string
	breakerReset := &cobra.Command{
		Use:   "reset <suspension-id>",
		Short: "Reset a suspended session (needs cerberus.approve or an approval decided by a holder of it)",
		Long: `Resetting a suspended session needs cerberus.approve, or an approval decided
by a holder of it: on the console, or here. The first reset (on a terminal, with
the typed phrase) asks for that approval; a holder of cerberus.approve approves
it ('cerberus approvals approve <id>', or on the console), and reset <id>
--approval <approval-id> then resets it, with no terminal or phrase needed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			body := gate.BrakeResetArgs{ApprovalID: resetApproval}
			if resetApproval == "" {
				typed, err := confirmPhrase(cmd, isTerminal, "reset "+id, "resetting a suspended session", "reset", "reset")
				if err != nil {
					return err
				}
				body.Typed = typed
			}
			cl, err := client()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			var view gate.BrakesView
			err = cl.post(cmd.Context(), "/brakes/suspensions/"+url.PathEscape(id)+"/reset", body, &view)
			var refused *apiError
			if errors.As(err, &refused) && refused.Code == "not_engaged" {
				return fmt.Errorf("no suspension %s; `cerberus breaker list` shows them", id)
			}
			if pending, perr := approvalPending(out, err, resetApproval); pending {
				return perr
			}
			if err != nil {
				return approveGrantHint(err, cl, "resetting a suspended session")
			}
			_, _ = fmt.Fprintln(out, "Reset.")
			return writeSuspensions(out, view.State)
		},
	}
	breakerReset.Flags().StringVar(&resetApproval, "approval", "", "the approval, decided by a holder of cerberus.approve, that resets it")
	breaker.AddCommand(breakerList, breakerReset)
	return []*cobra.Command{lockdown, freeze, breaker}
}

// askPhrase prints prompt and reads one line.
func askPhrase(cmd *cobra.Command, prompt string) (string, error) {
	_, _ = fmt.Fprint(cmd.OutOrStdout(), prompt)
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// confirmPhrase is the old interactive ask before a lift or a reset: a terminal and the typed
// phrase. It is asked only when no --approval is named.
func confirmPhrase(cmd *cobra.Command, isTerminal func() bool, phrase, what, verb, done string) (string, error) {
	if !isTerminal() {
		return "", fmt.Errorf("%s needs %s or an approval decided by a holder of it: asking for that approval is done from an interactive terminal, with a typed phrase; with an approval already decided, run it with --approval <id>", what, api.ScopeApprove)
	}
	typed, err := askPhrase(cmd, fmt.Sprintf("Type %q to %s it: ", phrase, verb))
	if err != nil {
		return "", err
	}
	if typed != phrase {
		return "", fmt.Errorf("the confirmation did not match; nothing was %s", done)
	}
	return typed, nil
}

// approvalPending handles the server's 409 approval_pending naming an approval. Asked without
// one (named empty), it prints who approves it and how to run it again, and that is the
// command's answer. Run with --approval naming one not decided yet, it is an error, so a script
// does not take it for done. It reports whether err was that answer.
func approvalPending(out io.Writer, err error, named string) (bool, error) {
	var refused *apiError
	if !errors.As(err, &refused) || refused.Code != string(gate.CodeApprovalPending) || refused.Approval == nil {
		return false, nil
	}
	if named != "" {
		return true, fmt.Errorf("%w\napproval %s is not approved yet: %s; then run this again", err, named, whoApproves(named))
	}
	_, _ = fmt.Fprintln(out, refused.Message)
	_, _ = fmt.Fprintf(out, "Approve %s (%s), then run this again with --approval %s\n", refused.Approval.ID, whoApproves(refused.Approval.ID), refused.Approval.ID)
	return true, nil
}

// whoApproves is who decides approval id: any principal holding cerberus.approve, on any surface.
func whoApproves(id string) string {
	return fmt.Sprintf("any principal holding %s approves it: `cerberus approvals approve %s` with a key holding it, or on the console", api.ScopeApprove, id)
}

// approveGrantHint adds, to the server's 428 refusal of an operation that needs cerberus.approve
// or an approval decided by a holder of it (a lift, a reset, a secret, policy, an audit write, a
// plugin review), the two ways to meet it.
func approveGrantHint(err error, cl *apiClient, what string) error {
	var refused *apiError
	if errors.As(err, &refused) && refused.Status == http.StatusPreconditionRequired && refused.Code == string(gate.CodeApprovalRequired) {
		return fmt.Errorf("%w\n%s needs %s or an approval decided by a holder of it: a caller holding %s does it directly; "+
			"or from this CLI (the API key in %s) with --approval <id> once a holder of %s has approved that request "+
			"(`cerberus approvals approve <id>`, or on the console; run it without --approval to ask)",
			err, what, api.ScopeApprove, api.ScopeApprove, cl.keyFile, api.ScopeApprove)
	}
	return err
}

func engageBrake(cmd *cobra.Command, client func() (*apiClient, error), args gate.BrakeEngageArgs) error {
	cl, err := client()
	if err != nil {
		return err
	}
	path := "/brakes/lockdown"
	if args.Match != nil {
		path = "/brakes/freeze"
	}
	var view gate.BrakesView
	if err = cl.post(cmd.Context(), path, args, &view); err != nil {
		return err
	}
	return writeBrakes(cmd.OutOrStdout(), view.State)
}

func liftBrake(cmd *cobra.Command, client func() (*apiClient, error), isTerminal func() bool, freezeID, phrase, approvalID string) error {
	if approvalID == "" {
		if _, err := confirmPhrase(cmd, isTerminal, phrase, "lifting a brake", "lift", "lifted"); err != nil {
			return err
		}
	}
	cl, err := client()
	if err != nil {
		return err
	}
	path := "/brakes/lockdown/lift"
	if freezeID != "" {
		path = "/brakes/freeze/" + url.PathEscape(freezeID) + "/lift"
	}
	out := cmd.OutOrStdout()
	var view gate.BrakesView
	err = cl.post(cmd.Context(), path, gate.BrakeLiftArgs{ApprovalID: approvalID}, &view)
	if pending, perr := approvalPending(out, err, approvalID); pending {
		return perr
	}
	if err != nil {
		return approveGrantHint(err, cl, "lifting a brake")
	}
	_, _ = fmt.Fprintln(out, "Lifted.")
	return writeBrakes(out, view.State)
}

func listBrakes(cmd *cobra.Command, client func() (*apiClient, error)) error {
	cl, err := client()
	if err != nil {
		return err
	}
	var view gate.BrakesView
	if err = cl.get(cmd.Context(), "/brakes", &view); err != nil {
		return err
	}
	for _, p := range view.Problems {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Warning: %s\n", p)
	}
	return writeBrakes(cmd.OutOrStdout(), view.State)
}

// writeBrakes is the old output.
func writeBrakes(w io.Writer, st brake.State) error {
	if !st.Engaged() {
		_, err := fmt.Fprintln(w, "No brake is engaged.")
		return err
	}
	if l := st.Lockdown; l != nil {
		_, _ = fmt.Fprintf(w, "LOCKDOWN %s since %s, by %s over %s%s\n  lift: cerberus lockdown --off\n", l.ID, l.EngagedAt.Local().Format(time.RFC3339), l.By.Kind, l.By.Via, brakeReason(l.Reason))
	}
	for _, f := range st.Freezes {
		_, _ = fmt.Fprintf(w, "FREEZE %s on %s since %s, by %s over %s%s\n  lift: cerberus freeze --off %s\n", f.ID, f.Match.String(), f.EngagedAt.Local().Format(time.RFC3339), f.By.Kind, f.By.Via, brakeReason(f.Reason), f.ID)
	}
	return nil
}

// writeSuspensions is the old output.
func writeSuspensions(w io.Writer, st brake.State) error {
	if len(st.Suspensions) == 0 {
		_, err := fmt.Fprintln(w, "No session is suspended.")
		return err
	}
	for _, x := range st.Suspensions {
		_, _ = fmt.Fprintf(w, "SUSPENDED %s: %s over %s (%s) since %s, after %d policy denials in %s\n  reset: cerberus breaker reset %s\n",
			x.ID, x.Principal.Kind, x.Principal.Via, x.Key, x.TrippedAt.Local().Format(time.RFC3339), x.Denials, x.Window, x.ID)
	}
	return nil
}

func brakeReason(r string) string {
	if r == "" {
		return ""
	}
	return ": " + r
}

// statusBanners are the lines `cerberus status` leads with, as the old status did: the
// lockdown, each freeze and the suspended sessions. None when the server cannot say (observe
// mode holds no brakes).
func statusBanners(ctx context.Context, c *apiClient) []string {
	var view gate.BrakesView
	if err := c.get(ctx, "/brakes", &view); err != nil {
		return nil
	}
	return brakeBanners(view.State)
}

func brakeBanners(st brake.State) []string {
	var out []string
	if l := st.Lockdown; l != nil {
		out = append(out, fmt.Sprintf("!!! LOCKDOWN since %s, by %s over %s%s: only plain reads run. Lift: cerberus lockdown --off",
			l.EngagedAt.Local().Format("Jan 2 15:04"), l.By.Kind, l.By.Via, brakeReason(l.Reason)))
	}
	for _, f := range st.Freezes {
		out = append(out, fmt.Sprintf("!!! FREEZE %s on %s since %s%s. Lift: cerberus freeze --off %s", f.ID, f.Match.String(), f.EngagedAt.Local().Format("Jan 2 15:04"), brakeReason(f.Reason), f.ID))
	}
	if n := len(st.Suspensions); n > 0 {
		out = append(out, fmt.Sprintf("!!! BREAKER: %d agent session(s) suspended by the circuit breaker. List: cerberus breaker list; reset: cerberus breaker reset <id>", n))
	}
	return out
}

// parseScope reads --scope key=value pairs into a match, or nil for none (the old parseScope).
func parseScope(pairs []string) (*policy.TargetMatch, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	var m policy.TargetMatch
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || value == "" {
			return nil, fmt.Errorf("--scope takes key=value, not %q", pair)
		}
		set := func(field *string) error {
			if *field != "" {
				return fmt.Errorf("--scope names %s twice", key)
			}
			*field = value
			return nil
		}
		var err error
		switch key {
		case "id":
			err = set(&m.ID)
		case "connector":
			err = set(&m.Connector)
		case "kind":
			err = set(&m.Kind)
		case "env":
			err = set(&m.Env)
		case "owner":
			err = set(&m.Owner)
		case "admin":
			err = set(&m.Admin)
		case "tag":
			m.Tags = append(m.Tags, value)
		default:
			err = fmt.Errorf("--scope key %q is not id, connector, kind, env, owner, admin or tag", key)
		}
		if err != nil {
			return nil, err
		}
	}
	return &m, nil
}

// brakeCommands are the brake verbs against the serving Cerberus.
func (c *cerberus) brakeCommands() []*cobra.Command {
	return brakeCommands(func() (*apiClient, error) { return newAPIClient(c.app, c.home) }, stdIsTerminal)
}
