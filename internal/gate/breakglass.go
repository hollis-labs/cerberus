package gate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/policy"
	"github.com/hollis-labs/cerberus/internal/redact"
	"github.com/hollis-labs/cerberus/internal/target"
)

// Break glass (P3-5b): a principal holding cerberus.approve gets past an
// approve decision, whatever channel or number of approvers it asks for,
// with a reason and the target typed. It never gets past a deny. It is loud: a
// break_glass record before the intent, a notification, and a follow-up in
// `cerberus status` until acknowledged, plus the console header for a day.
// It is rate-limited per target by the snapshot's break_glass. On a prod,
// shared, not-ours or unlabeled target it is completed out of band, approved
// by a principal holding cerberus.approve (D2; a passkey in the old build).
// Breaking glass is self-approval, so with
// cerberus.approvals.allow_self_approval false it is completed out of band on
// every target, by another principal.

// ConfirmSurface for a break-glass decision.
const breakGlassSurface = "break_glass"

// recordBreakGlass writes the break_glass record, before the intent it
// links to.
func (g *Gate) recordBreakGlass(ctx context.Context, spec Spec, resolved target.Target) error {
	tgt, _ := auditTarget(spec)
	rec := audit.Record{Kind: audit.KindBreakGlass, OperationID: spec.OperationID, Principal: principalFor(ctx, spec),
		Connector: spec.Connector, Operation: spec.Operation, Effect: string(spec.Op.Effect), Target: tgt,
		BreakGlass: &audit.BreakGlassRef{Reason: spec.BreakGlass.Reason, Protected: protectedTarget(resolved)}, Posture: audit.PostureSecure}
	_, err := g.sink.Write(rec)
	return err
}

// TypedTargetName is what a caller types to name a target when it breaks
// glass: the resource, else its first identifying field, else its kind.
func TypedTargetName(t audit.Target) string {
	if t.Resource != "" {
		return t.Resource
	}
	keys := make([]string, 0, len(t.Fields))
	for k := range t.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		return t.Fields[keys[0]]
	}
	return t.Kind
}

// breakGlassOnCall is an approve decision met by breaking glass.
func (g *Gate) breakGlassOnCall(ctx context.Context, call *Call, spec Spec, req policy.Request, res policy.Result) error {
	args := opArgs{Connector: spec.Connector, Operation: spec.Operation}
	refuse := func(format string, a ...any) error {
		return codedError(args, CodeApprovalRequired, redact.Guidance(format, a...))
	}
	broker := g.broker
	if broker == nil {
		return refuse("break glass needs the daemon, which keeps its record, its rate limit and its follow-up; start it with `cerberus daemon`, then retry")
	}
	p := call.intent.Principal
	if !CanApprove(p) {
		return refuse("break glass needs %s, which this caller (%s over %s) does not hold; nothing ran. Ask for the approval instead, without --break-glass", ApproveScope, p.Kind, p.Via)
	}
	bg := spec.BreakGlass
	if strings.TrimSpace(bg.Reason) == "" {
		return refuse("break glass needs a reason (--reason \"…\"), which goes on its record; nothing ran")
	}
	name := TypedTargetName(call.intent.Target)
	if bg.Typed != name {
		return refuse("break glass needs the target typed exactly (%s); nothing ran", name)
	}
	if spec.ApprovalID != "" {
		// The retry after the out-of-band approval on a protected target
		// (or any target with self-approval off).
		a, ok := broker.Get(spec.ApprovalID)
		if !ok || a.BreakGlass == nil {
			return refuse("approval %s is not a break-glass request; run the command again with --break-glass to ask for one", spec.ApprovalID)
		}
		// On a protected target the retry must spend an out-of-band approval,
		// whatever channel the store says this one was met on (H4).
		if err := g.consumeApproval(ctx, call, spec, protectedTarget(req.Target) || !broker.AllowsSelfApproval(), 0); err != nil {
			return err
		}
		g.notify("Cerberus: break glass used", fmt.Sprintf("%s.%s on %s: %s", spec.Connector, spec.Operation, name, bg.Reason))
		return nil
	}
	limits := policy.BreakGlassLimitsOf(g.pdp)
	if uses := broker.BreakGlassSince(call.intent.Target, g.now().Add(-limits.Window)); len(uses) >= limits.PerTarget {
		next := uses[0].CreatedAt.Add(limits.Window)
		return refuse("break glass on %s is limited to %s, and it has been used %d times; the next is possible at %s. The limit is break_glass in policy, changed with `cerberus policy apply`",
			name, limits, len(uses), next.Local().Format(time.RFC3339))
	}
	snap, err := specPlanSnapshot(ctx, spec)
	if err != nil {
		return codedError(args, CodeApprovalRequired,
			redact.GuidanceWrap(err, "break glass binds to a plan, which could not be computed; nothing ran"))
	}
	record := &approval.BreakGlass{Reason: bg.Reason, Typed: bg.Typed}
	_, _, ttl := approvalTerms(req.Target, res)
	if protectedTarget(req.Target) || !broker.AllowsSelfApproval() {
		// D2: on a protected target the break glass is completed out of
		// band, approved by a principal holding cerberus.approve; with
		// self-approval off, by another one, on every target.
		a, reqErr := broker.request(ctx, call.intent, res, approval.ChannelOutOfBand, approval.ScopeOnce, ttl, snap, record)
		if reqErr != nil {
			return codedError(args, CodeAuditUnavailable, reqErr)
		}
		g.notify("Cerberus: break glass requested", fmt.Sprintf("%s.%s on %s: %s", spec.Connector, spec.Operation, name, bg.Reason))
		pending := codedError(args, CodeApprovalPending,
			redact.Guidance("BREAK GLASS on %s is completed out of band (a prod, shared or not-ours target, or self-approval is off): %s, then run this again with --break-glass and --approval %s",
				name, ApproveWith(a), a.ID))
		var coded *Error
		if errors.As(pending, &coded) {
			coded.Approval = approvalReference(a)
		}
		return pending
	}
	a, err := broker.request(ctx, call.intent, res, approval.ChannelBreakGlass, approval.ScopeOnce, ttl, snap, record)
	if err != nil {
		return codedError(args, CodeAuditUnavailable, err)
	}
	if _, err := broker.Decide(ctx, a.ID, approval.Decision{Approve: true, By: p, Surface: breakGlassSurface, Reason: bg.Reason}); err != nil {
		return consumeRefusal(args, a.ID, a, err)
	}
	spec.ApprovalID = a.ID
	if err := g.consumeApproval(ctx, call, spec, false, 0); err != nil {
		return err
	}
	g.notify("Cerberus: break glass used", fmt.Sprintf("%s.%s on %s: %s", spec.Connector, spec.Operation, name, bg.Reason))
	return nil
}

// BreakGlassSince are the break-glass uses on a target since since.
func (b *Broker) BreakGlassSince(t audit.Target, since time.Time) []approval.Approval {
	return b.store.BreakGlassSince(t, since)
}

// UnackedBreakGlass are the break-glass uses whose follow-up is open.
func (b *Broker) UnackedBreakGlass() []approval.Approval { return b.store.UnackedBreakGlass() }

// AckBreakGlassAs closes a break-glass use's follow-up for the caller behind
// ctx, recorded as break_glass_acked. Its route needs cerberus.approve; the
// caller's kind and surface do not matter.
func (b *Broker) AckBreakGlassAs(ctx context.Context, id, note string) (approval.Approval, error) {
	by := principalFor(ctx, Spec{})
	if cur, ok := b.store.Get(id); ok && !b.AllowsSelfApproval() && requestedBy(cur.Principal, by) {
		// Closing one's own break glass's follow-up is self-approval.
		return cur, errSelfApproval
	}
	a, err := b.store.AckBreakGlass(id, approval.Decision{By: by, Reason: note})
	if err != nil {
		return a, err
	}
	rec := audit.Record{Kind: audit.KindBreakGlassAcked, OperationID: a.ConsumedOperationID, Principal: by, Connector: a.Connector,
		Operation: a.Operation, Effect: a.Effect, Target: a.Target, Posture: audit.PostureSecure,
		BreakGlass: &audit.BreakGlassRef{Reason: a.BreakGlass.Reason, Protected: ProtectedTarget(a.Target), ApprovalID: a.ID}}
	if _, werr := b.sink.Write(rec); werr != nil {
		b.logger.Error("audit.write_failed", "kind", rec.Kind, "approval", a.ID, "error", redact.Text(werr.Error()))
	}
	return a, nil
}
