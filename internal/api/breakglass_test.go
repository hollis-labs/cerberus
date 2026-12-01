package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/policy"
	"github.com/hollis-labs/cerberus/internal/settings"
)

// approveEverything is a policy that asks for an approval of every call, enforced.
var approveEverything = gatetest.Options{Policy: constantPDP{decision: policy.Approve}, Enforcement: enforceAll{}}

// stopBreakGlass is the body of a break-glass stop of devResource.
func stopBreakGlass(reason, typed, approvalID string) string {
	b, _ := json.Marshal(map[string]any{"acknowledged": true, "approval_id": approvalID,
		"break_glass": map[string]string{"reason": reason, "typed": typed}})
	return string(b)
}

// resourcePlanTarget is the name the plan of a stop of devResource gives its target: what a
// caller types to break glass.
func resourcePlanTarget(t *testing.T, g *guardedAPI) string {
	t.Helper()
	code, body := g.send(t, "approve-key", "POST", "/api/resources/web/stop", `{"acknowledged":true,"plan":true}`)
	var res OpResult
	var shown gate.ConnectorPlan
	if code != http.StatusOK || json.Unmarshal([]byte(body), &res) != nil || json.Unmarshal(res.Plan, &shown) != nil {
		t.Fatalf("plan: %d %s", code, body)
	}
	return gate.TypedTargetName(shown.Plan.Target)
}

// ranStop reports whether a stop ran under approval id.
func ranStop(w *gatetest.World, id string) bool {
	for _, r := range w.Records(audit.KindOutcome) {
		if r.Operation == "stop" && r.ApprovalID == id && r.OutcomeCode == audit.OutcomeOK {
			return true
		}
	}
	return false
}

// An API key holding cerberus.approve breaks glass past an approve on the stop's break-glass
// route, behind the real guard: the stop runs, a break_glass record comes before its intent, and
// a follow-up is open (listed with its break glass) until a holder of cerberus.approve
// acknowledges it; a key without approve cannot acknowledge it. The base route ignores a
// break_glass in its body: the same call there asks for an approval.
func TestAnApproveHolderBreaksGlassOverTheAPI(t *testing.T) {
	g := newGuardedAPI(t, approveEverything)
	name := resourcePlanTarget(t, g)
	if name != devResource.ID {
		t.Fatalf("the plan names %q", name)
	}
	code, body := g.send(t, "approve-key", "POST", "/api/resources/web/stop", stopBreakGlass("the incident needs it now", name, ""))
	wantCode(t, "break_glass on the base route", code, body, http.StatusConflict, "approval_pending")
	if len(g.w.Records(audit.KindBreakGlass)) != 0 {
		t.Fatal("the base route broke glass")
	}

	code, body = g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("the incident needs it now", name, ""))
	if code != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Fatalf("break glass: %d %s", code, body)
	}
	open := g.w.Broker.UnackedBreakGlass()
	if len(open) != 1 || open[0].Channel != approval.ChannelBreakGlass || open[0].BreakGlass.Reason != "the incident needs it now" || open[0].BreakGlass.Typed != name {
		t.Fatalf("follow-ups %+v", open)
	}
	id := open[0].ID
	if !ranStop(g.w, id) {
		t.Fatalf("no outcome records the stop under the break glass: %+v", g.w.Records(audit.KindOutcome))
	}
	bg, intents := g.w.Records(audit.KindBreakGlass), g.w.Records(audit.KindIntent)
	if len(bg) != 1 || bg[0].Principal.Subject != "key:k_appr" || bg[0].OperationID != intents[len(intents)-1].OperationID {
		t.Fatalf("break_glass records %+v", bg)
	}
	// The follow-up is listed with its break glass, and pending acknowledgment.
	if code, body = g.send(t, "admin-key", "GET", "/api/approvals/"+id, ""); code != http.StatusOK || !strings.Contains(body, `"break_glass":{`) ||
		!strings.Contains(body, `"reason":"the incident needs it now"`) || strings.Contains(body, `"acked_at"`) {
		t.Fatalf("the follow-up: %d %s", code, body)
	}
	code, body = g.send(t, "admin-key", "POST", "/api/approvals/"+id+"/ack-break-glass", `{"note":"seen"}`)
	wantCode(t, "a key without approve acknowledging", code, body, http.StatusForbidden, "scope_required")
	if code, body = g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/ack-break-glass", `{"note":"reviewed"}`); code != http.StatusOK {
		t.Fatalf("ack: %d %s", code, body)
	}
	if len(g.w.Broker.UnackedBreakGlass()) != 0 || len(g.w.Records(audit.KindBreakGlassAcked)) != 1 {
		t.Fatalf("the follow-up is still open: %+v", g.w.Broker.UnackedBreakGlass())
	}
}

// Break glass never gets past a deny; a caller without cerberus.approve is refused naming the
// scope; a break-glass route needs a reason; nothing runs, no break_glass is recorded and no
// follow-up opens for any of them.
func TestBreakGlassRefusalsOverTheAPI(t *testing.T) {
	g := newGuardedAPI(t, approveEverything)
	name := resourcePlanTarget(t, g)
	code, body := g.send(t, "admin-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("why", name, ""))
	wantCode(t, "a key without approve breaking glass", code, body, http.StatusPreconditionRequired, "approval_required")
	if !strings.Contains(body, "break glass needs "+ScopeApprove) {
		t.Fatalf("the refusal does not name the scope: %s", body)
	}
	code, body = g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", `{"acknowledged":true}`)
	wantCode(t, "no break_glass", code, body, http.StatusBadRequest, "invalid_args")
	code, body = g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass(" ", name, ""))
	wantCode(t, "no reason", code, body, http.StatusBadRequest, "invalid_args")
	if !strings.Contains(body, "break_glass.reason") {
		t.Fatalf("the refusal does not name the reason: %s", body)
	}

	denied := newGuardedAPI(t, gatetest.Options{Policy: constantPDP{decision: policy.Deny}, Enforcement: enforceAll{}})
	code, body = denied.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("why", name, ""))
	wantCode(t, "breaking glass past a deny", code, body, http.StatusForbidden, "policy_denied")
	if !strings.Contains(body, "never a deny") {
		t.Fatalf("the deny does not say break glass never passes one: %s", body)
	}
	for _, w := range []*gatetest.World{g.w, denied.w} {
		if len(w.Records(audit.KindBreakGlass)) != 0 || len(w.Broker.UnackedBreakGlass()) != 0 {
			t.Fatalf("a refused break glass left records: %+v", w.Records(audit.KindBreakGlass))
		}
		for _, r := range w.Records(audit.KindOutcome) {
			if r.Operation == "stop" && r.OutcomeCode == audit.OutcomeOK && !r.DryRun {
				t.Fatalf("a refused break glass ran: %+v", r)
			}
		}
	}
	// The target must be typed as the plan names it. (Its break_glass record is written, as on
	// main: the caller holds approve and there is an approve to get past.)
	code, body = g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("why", "not-it", ""))
	wantCode(t, "the wrong target typed", code, body, http.StatusPreconditionRequired, "approval_required")
	if !strings.Contains(body, "typed exactly ("+name+")") || len(g.w.Broker.UnackedBreakGlass()) != 0 {
		t.Fatalf("the wrong target typed: %s", body)
	}
}

// With cerberus.approvals.allow_self_approval off, breaking glass is completed out of band on
// every target: the call asks (409 approval_pending, BREAK GLASS), the caller cannot approve its
// own request, another principal holding approve does, and the same call with approval_id runs;
// its follow-up is then acknowledged like any other.
func TestBreakGlassWithSelfApprovalOff(t *testing.T) {
	g := newGuardedAPI(t, approveEverything)
	g.w.Broker.SetAllowSelfApproval(false)
	name := resourcePlanTarget(t, g)
	code, body := g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("why", name, ""))
	wantCode(t, "break glass with self-approval off", code, body, http.StatusConflict, "approval_pending")
	if !strings.Contains(body, "BREAK GLASS") || !strings.Contains(body, "self-approval is off") {
		t.Fatalf("the pending answer: %s", body)
	}
	id := approvalIDIn(t, body)
	if a, _ := g.w.Broker.Get(id); a.Channel != approval.ChannelOutOfBand || a.BreakGlass == nil {
		t.Fatalf("the request %+v", a)
	}
	code, body = g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "approving its own break glass", code, body, http.StatusForbidden, "approver_refused")
	if code, body = g.send(t, "owner", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("another principal approving: %d %s", code, body)
	}
	if code, body = g.send(t, "approve-key", "POST", "/api/resources/web/stop/break-glass", stopBreakGlass("why", name, id)); code != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Fatalf("the approved break glass: %d %s", code, body)
	}
	if !ranStop(g.w, id) {
		t.Fatal("the stop did not run under the approved break glass")
	}
	if open := g.w.Broker.UnackedBreakGlass(); len(open) != 1 || open[0].ID != id {
		t.Fatalf("follow-ups %+v", open)
	}
	if code, body = g.send(t, "owner", "POST", "/api/approvals/"+id+"/ack-break-glass", `{}`); code != http.StatusOK {
		t.Fatalf("ack: %d %s", code, body)
	}
}

// A pipeline run breaks glass on run/break-glass: the run happens under a break-glass approval.
func TestPipelineRunBreaksGlass(t *testing.T) {
	p := newPipelineWorld(t, approveEverything, settings.ModeSupervise)
	p.set([]config.ResourceDef{svcResource()}, shellPipeline(p.dir, "ran"))
	approver := grantCallers["approve-key"]
	code, body := p.call(t, approver, "POST", "/api/pipelines/ship/run", `{"acknowledged":true,"plan":true}`)
	var shown struct {
		Plan *gate.ConnectorPlan `json:"plan"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &shown) != nil || shown.Plan == nil {
		t.Fatalf("plan: %d %s", code, body)
	}
	typed := gate.TypedTargetName(shown.Plan.Plan.Target)
	req, _ := json.Marshal(map[string]any{"acknowledged": true, "break_glass": map[string]string{"reason": "release now", "typed": typed}})
	if code, body = p.call(t, approver, "POST", "/api/pipelines/ship/run/break-glass", string(req)); code != http.StatusOK || !strings.Contains(body, `"success":true`) || !p.ran("ran") {
		t.Fatalf("break glass: %d %s", code, body)
	}
	if open := p.w.Broker.UnackedBreakGlass(); len(open) != 1 || open[0].Operation != "run" {
		t.Fatalf("follow-ups %+v", open)
	}
}

// A connector operation's break-glass form reaches the gate: on the production host it is
// completed out of band (409 approval_pending, BREAK GLASS); a body with no reason is 400.
func TestConnectorOperationBreakGlassForm(t *testing.T) {
	g, _ := adminAPI(t)
	approver := grantCallers["approve-key"]
	if code, body := g.call(t, approver, "POST", "/api/connectors/ssh/operations/exec/break-glass", `{"config":{"id":"box","command":"uptime"},"acknowledged":true}`); code != http.StatusBadRequest {
		t.Fatalf("no reason: %d %s", code, body)
	}
	code, body := g.call(t, approver, "POST", "/api/connectors/ssh/operations/exec/break-glass",
		`{"config":{"id":"box","command":"uptime"},"acknowledged":true,"break_glass":{"reason":"outage","typed":"box"}}`)
	wantCode(t, "break glass on a production host", code, body, http.StatusConflict, "approval_pending")
	if !strings.Contains(body, "BREAK GLASS on box") {
		t.Fatalf("the pending answer: %s", body)
	}
}
