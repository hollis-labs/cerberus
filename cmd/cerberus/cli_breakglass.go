package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/gate"
)

// Break glass on the CLI (P3-5b): main's --break-glass and --reason on the resource verbs,
// `resource ensure-fresh`, `connectors exec` and `pipeline run`. The CLI asks the serving
// Cerberus for the call's plan, shows it under a BREAK GLASS banner, takes the target typed, and
// sends the call on its …/break-glass route with break_glass {reason, typed}. The gate decides:
// a caller holding cerberus.approve gets past an approve (never a deny), limited per target by
// policy's break_glass; on a protected target, or with self-approval off, it asks for an
// out-of-band approval first (then the same command with --approval <id>). Every use stays in
// `cerberus status` until a holder of cerberus.approve runs `cerberus approvals ack-break-glass`.
//
// On a terminal the target is typed, as on main. Main refused anywhere else; since authority is
// the cerberus.approve grant, not a person at a terminal, a caller with no terminal (an agent,
// a script) breaks glass with the target the plan names, shown on stderr. --break-glass and
// --reason are the deliberate act there.

// breakGlassFlags are --break-glass and --reason.
type breakGlassFlags struct {
	on     bool
	reason string
}

func (f *breakGlassFlags) register(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&f.on, "break-glass", false, "get past an approve decision yourself, loudly: needs cerberus.approve, --reason and the target typed (on a terminal); never gets past a deny")
	cmd.Flags().StringVar(&f.reason, "reason", "", "why you are breaking glass (required with --break-glass; it goes on the record)")
}

// check refuses a break glass with no reason before anything is sent.
func (f breakGlassFlags) check() error {
	if f.on && strings.TrimSpace(f.reason) == "" {
		return errors.New("break glass needs --reason \"…\", which goes on its record; nothing ran")
	}
	return nil
}

// breakGlassIsTerminal is whether the target can be typed. Tests swap it.
var breakGlassIsTerminal = stdIsTerminal

// breakGlassTyped shows the plan under the BREAK GLASS banner on out and returns the target:
// typed on a terminal (refused when it does not match), else the one the plan names.
func breakGlassTyped(in io.Reader, out io.Writer, shown *gate.ConnectorPlan, f breakGlassFlags) (string, error) {
	if shown == nil || shown.PlanHash == "" {
		return "", errors.New("the serving Cerberus returned no plan to break glass on; nothing ran")
	}
	p := shown.Plan
	name := gate.TypedTargetName(p.Target)
	_, _ = fmt.Fprintln(out, "BREAK GLASS: this gets past an approval policy asks for. It is recorded, the operator is notified,")
	_, _ = fmt.Fprintln(out, "and it stays in `cerberus status` until acknowledged. It never gets past a deny.")
	_, _ = fmt.Fprintf(out, "Reason:    %s\nOperation: %s %s (%s)\nTarget:    %s\nPlan hash: %s\n", f.reason, p.Connector, p.Operation, p.Effect,
		breakGlassTargetLine(p.Target), shown.PlanHash)
	if !breakGlassIsTerminal() {
		_, _ = fmt.Fprintf(out, "No terminal to type the target on: breaking glass on %s, as the plan names it.\n", name)
		return name, nil
	}
	_, _ = fmt.Fprintf(out, "\nType the target (%s) to BREAK GLASS, or anything else to cancel: ", name)
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	typed := strings.TrimSpace(line)
	if typed != name {
		return "", errors.New("the confirmation did not match the target; nothing ran")
	}
	return typed, nil
}

// breakGlassTargetLine is a target with its labels.
func breakGlassTargetLine(t audit.Target) string {
	labels := []string{"env " + orUnknown(t.Env), "owner " + orUnknown(t.Owner), "admin " + orUnknown(t.Admin)}
	return strings.TrimSpace(t.Kind+" "+gate.TypedTargetName(t)) + " (" + strings.Join(labels, ", ") + ")"
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
