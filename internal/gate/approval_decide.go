package gate

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// ApprovalDecisionArgs is a decision on a pending approval, as a surface
// sends it: approve or deny, and a reason. The old build also carried a
// passkey assertion here; an approve now counts by who decided it (a
// principal holding ApproveScope, sealed with its identity), which no
// request body can claim.
type ApprovalDecisionArgs struct {
	Approve bool   `json:"approve"`
	Reason  string `json:"reason,omitempty"`
}

// ApprovalRevokeArgs withdraws an approved approval before it is used.
type ApprovalRevokeArgs struct {
	Reason string `json:"reason,omitempty"`
}

// The refusals of a decision, as Guidance: every word is Cerberus's own.
var (
	errNoApproveScope = redact.Guidance("approving needs the %s scope, which this caller does not hold; a principal holding it approves (`cerberus approvals approve <id>`, the console's approvals page, or the MCP tool), or the operator grants it", ApproveScope)
	errSelfApproval   = redact.Guidance("self-approval is off (cerberus.approvals.allow_self_approval: false), and this approval was asked for by the same identity; another principal holding %s approves it", ApproveScope)
)

// checkDecider is who may approve: a principal holding ApproveScope, on any
// surface, whatever its kind label. With self-approval off
// (cerberus.approvals.allow_self_approval: false) it is also not the
// identity that asked (the same user or the same API key). A deny is always
// allowed — refusing is never the dangerous direction. For an out-of-band
// approval the decision also carries the grant proof and seal the broker
// verifies (GrantVerifier).
func (b *Broker) checkDecider(a approval.Approval, d approval.Decision) error {
	if !d.Approve {
		return nil
	}
	if !CanApprove(d.By) {
		return errNoApproveScope
	}
	if !b.AllowsSelfApproval() && requestedBy(a.Principal, d.By) {
		return errSelfApproval
	}
	return nil
}

// requestedBy reports whether decider is the identity that asked for an approval: the
// requester itself, or the caller automation asked for it on behalf of (a pipeline run's
// starter, Principal.OnBehalfOfSubject). An approval asked for before callers carried their
// identity has none: its recorded session (a key's id, or a console session) stands in, as
// approval.SameRequester lets that session use it, so its requester is not another approver.
func requestedBy(requester, decider audit.Principal) bool {
	if SameIdentity(requester, decider) {
		return true
	}
	if starter := strings.TrimSpace(requester.OnBehalfOfSubject); starter != "" && starter == identityOf(decider) {
		return true
	}
	if identityOf(requester) == "" && requester.OnBehalfOfSubject == "" && requester.Issuer == "" {
		if session := strings.TrimSpace(requester.Session); session != "" {
			return session == decider.Session || session == strings.TrimSpace(decider.Subject)
		}
	}
	return false
}

// DecideAs records a decision made by the caller behind ctx: its principal
// is the decider (with its identity and scopes, as the HTTP layer
// authenticated them), checked by checkDecider before the store's own
// checks (pending, not expired, and for out of band the grant
// verification). An approve carries the grant proof of the decider's
// identity and its seal.
func (b *Broker) DecideAs(ctx context.Context, id string, args ApprovalDecisionArgs) (approval.Approval, error) {
	a, ok := b.store.Get(id)
	if !ok {
		return approval.Approval{}, approval.ErrNotFound
	}
	d := approval.Decision{Approve: args.Approve, By: principalFor(ctx, Spec{}), Reason: args.Reason}
	d.Surface = d.By.Via
	if err := b.checkDecider(a, d); err != nil {
		return a, err
	}
	if d.Approve {
		d.KeyFingerprint = GrantProof(identityOf(d.By))
		if v, ok := b.verifier.(GrantVerifier); ok {
			d.Assertion = v.Seal(a, d, time.Now())
		}
	}
	d.SameSurface = d.Approve && d.By.Via == a.Principal.Via
	return b.Decide(ctx, id, d)
}

// RevokeAs withdraws an approved approval for the caller behind ctx. Anyone
// may revoke: withdrawing an approval is never the dangerous direction.
func (b *Broker) RevokeAs(ctx context.Context, id string, args ApprovalRevokeArgs) (approval.Approval, error) {
	by := approval.Decision{By: principalFor(ctx, Spec{}), Reason: args.Reason}
	by.Surface = by.By.Via
	return b.Revoke(ctx, id, by)
}

// ApprovalErrorStatus maps a decision's refusal (DecideAs, RevokeAs,
// AckBreakGlassAs) to the status a surface answers with, and its text,
// which says what to do.
func ApprovalErrorStatus(err error, id string) (int, string) {
	switch {
	case errors.Is(err, approval.ErrNotFound):
		return http.StatusNotFound, redact.Guidance("no approval %q; `cerberus approvals list` shows them", id).Error()
	case errors.Is(err, approval.ErrExpired):
		return http.StatusConflict, redact.Guidance("approval %s has expired; retry the operation to ask again", id).Error()
	case errors.Is(err, approval.ErrNotPending):
		return http.StatusConflict, redact.Guidance("approval %s is no longer pending; `cerberus approvals show %s` shows what happened to it", id, id).Error()
	case errors.Is(err, approval.ErrNotApproved):
		return http.StatusConflict, redact.Guidance("approval %s is not approved, so there is nothing to revoke", id).Error()
	case errors.Is(err, approval.ErrNotBreakGlass):
		return http.StatusConflict, redact.Guidance("approval %s is not a break-glass use with an open follow-up; `cerberus status` lists the ones that are", id).Error()
	case errors.Is(err, approval.ErrAlreadyApproved):
		return http.StatusConflict, redact.Guidance("you have already approved %s, and an identity counts once: it stays pending until enough other principals holding %s approve it; `cerberus approvals show %s` shows how many have", id, ApproveScope, id).Error()
	case errors.Is(err, approval.ErrNoPresence):
		return http.StatusForbidden, redact.Guidance("approval %s must be approved out of band, by a principal holding %s, whose decision is sealed with its identity; this decision carries no such proof", id, ApproveScope).Error()
	case errors.Is(err, errNoApproveScope), errors.Is(err, errSelfApproval):
		return http.StatusForbidden, err.Error()
	}
	return http.StatusInternalServerError, redact.Text(err.Error())
}
