package gate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/policy"
)

// twoApprovers is policy asking for an out-of-band approval by two distinct principals.
func twoApprovers(t *testing.T) (*Broker, *audit.Memory, string) {
	t.Helper()
	withPDP(t, constantPDP{decision: policy.Approve, approval: &policy.Approval{Channel: approval.ChannelOutOfBand, Approvers: 2}})
	sink := audit.NewMemory()
	dir := filepath.Join(t.TempDir(), "approvals")
	broker, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, broker)
	return broker, sink, dir
}

func askFor(ctx context.Context, t *testing.T, svc *dockerService, args laneArgs) *ApprovalRef {
	t.Helper()
	_, err := svc.Execute(ctx, args)
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || coded.Approval == nil {
		t.Fatalf("asking: %v", err)
	}
	return coded.Approval
}

// approvers: 2 is enforced: the approval stays pending after one principal holding
// cerberus.approve approves it ("1 of 2"), the same one approving again is refused 409, the
// retry naming it is still approval_pending, and a second distinct principal approves it; then
// the call runs, and both sealed decisions verify.
func TestTwoApproversAreEnforced(t *testing.T) {
	broker, sink, dir := twoApprovers(t)
	svc, backend := dockerLane(t, sink)
	agent := as(Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Client: "claude-code/2", Session: "s1"})
	args := laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true}
	ref := askFor(agent, t, svc, args)
	if ref.Channel != approval.ChannelOutOfBand || ref.Progress != "0 of 2 approved" || !strings.Contains(ref.ApproveWith, "2 distinct principals") {
		t.Fatalf("approval ref %+v", ref)
	}
	a, err := broker.DecideAs(asKey("k_a", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true})
	if err != nil || a.Status != approval.Pending || a.Progress != "1 of 2 approved" {
		t.Fatalf("the first approve: %+v %v", a, err)
	}
	_, err = broker.DecideAs(asKey("k_a", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true})
	if !errors.Is(err, approval.ErrAlreadyApproved) {
		t.Fatalf("the same approver twice: %v", err)
	}
	if status, msg := ApprovalErrorStatus(err, ref.ID); status != http.StatusConflict || !strings.Contains(msg, "already approved") {
		t.Fatalf("refusal %d %q", status, msg)
	}
	args.ApprovalID = ref.ID
	_, err = svc.Execute(agent, args)
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || backend.stopped != "" {
		t.Fatalf("the retry with one of two: %v", err)
	}
	if a, err = broker.DecideAs(asOwner(), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil || a.Status != approval.Approved || len(a.Approvals) != 2 {
		t.Fatalf("the second approve: %+v %v", a, err)
	}
	if _, err = svc.Execute(agent, args); err != nil || backend.stopped != "web" {
		t.Fatalf("the approved call: %v", err)
	}
	var partial, decided int
	for _, rec := range sink.Records() {
		switch rec.Kind {
		case audit.KindApprovalApproveRecorded:
			partial++
			if rec.Approval.Approved != 1 || rec.Approval.Approvers != 2 || rec.Approval.DecidedBy == nil || rec.Approval.DecidedBy.Subject != "key:k_a" {
				t.Fatalf("the partial record %+v", rec.Approval)
			}
		case audit.KindApprovalDecided:
			decided++
		}
	}
	if partial != 1 || decided != 1 {
		t.Fatalf("records: %d partial, %d decided", partial, decided)
	}
	report, err := VerifyApprovals(dir, sink)
	if err != nil || report.Err() != nil || strings.Join(report.Verified, ",") != ref.ID+"#1,"+ref.ID+"#2" {
		t.Fatalf("report %+v %v", report, err)
	}
}

// A deny after one approve decides it denied.
func TestADenyAfterOneOfTwoApprovesDenies(t *testing.T) {
	broker, sink, _ := twoApprovers(t)
	svc, _ := dockerLane(t, sink)
	ref := askFor(as(agentCLI), t, svc, laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true})
	if _, err := broker.DecideAs(asKey("k_a", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatal(err)
	}
	if a, err := broker.DecideAs(asKey("k_b"), ref.ID, ApprovalDecisionArgs{Approve: false}); err != nil || a.Status != approval.Denied {
		t.Fatalf("deny: %+v %v", a, err)
	}
}

// The requester is one of the approvers when self-approval is allowed (the default), and is
// refused when it is off, so two others approve.
func TestTheRequesterCountsOnlyWithSelfApproval(t *testing.T) {
	for _, allow := range []bool{true, false} {
		broker, sink, _ := twoApprovers(t)
		broker.SetAllowSelfApproval(allow)
		svc, _ := dockerLane(t, sink)
		requester := asKey("k_req", "cerberus.operate", ApproveScope)
		ref := askFor(requester, t, svc, laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true})
		_, err := broker.DecideAs(requester, ref.ID, ApprovalDecisionArgs{Approve: true})
		if allow != (err == nil) {
			t.Fatalf("allow %v: the requester's approve: %v", allow, err)
		}
		if !allow && !errors.Is(err, errSelfApproval) {
			t.Fatalf("refused for another reason: %v", err)
		}
		a, err := broker.DecideAs(asKey("k_b", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true})
		if err != nil {
			t.Fatal(err)
		}
		want := map[bool]approval.Status{true: approval.Approved, false: approval.Pending}[allow]
		if a.Status != want {
			t.Fatalf("allow %v: after a second approve, %s", allow, a.Status)
		}
		if !allow {
			if a, err = broker.DecideAs(asKey("k_c", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil || a.Status != approval.Approved {
				t.Fatalf("a third: %+v %v", a, err)
			}
		}
	}
}

// One genuine approve and a forged second one (written to the store by something that cannot
// read the digest key): the approval cannot be used, and verification fails on the forged one.
func TestAForgedSecondSealRefusesConsume(t *testing.T) {
	broker, sink, dir := twoApprovers(t)
	svc, _ := dockerLane(t, sink)
	agent := as(Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Client: "claude-code/2", Session: "s1"})
	args := laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true}
	ref := askFor(agent, t, svc, args)
	if _, err := broker.DecideAs(asOwner(), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatal(err)
	}
	store, err := approval.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	keyBy := principalFor(asKey("k_forger", ApproveScope), Spec{})
	forgedV2, _ := json.Marshal(map[string]any{"v": 2, "t": time.Now().UnixNano(), "scope": ApproveScope, "mac": "hmac-sha256:" + strings.Repeat("0", 64)})
	if a, ferr := store.Decide(ref.ID, approval.Decision{Approve: true, By: keyBy, KeyFingerprint: GrantProof("key:k_forger"), Assertion: forgedV2}, trustingVerifier{}); ferr != nil || a.Status != approval.Approved {
		t.Fatalf("the forger's write: %+v %v", a, ferr)
	}
	reopened, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, reopened)
	svc2, backend := dockerLane(t, sink)
	args.ApprovalID = ref.ID
	if _, err = svc2.Execute(agent, args); err == nil || backend.stopped != "" {
		t.Fatalf("the forged approval ran: %v", err)
	}
	report, err := VerifyApprovals(dir, sink)
	if err != nil || strings.Join(report.Verified, ",") != ref.ID+"#1" || strings.Join(report.Failed, ",") != ref.ID+"#2" {
		t.Fatalf("report %+v %v", report, err)
	}
}

// Lowering N in an edited store breaks the seals: they cover it.
func TestASealCoversTheApproverCount(t *testing.T) {
	key := audit.NewMemory()
	v := GrantVerifier{Key: key}
	a := approval.Approval{ID: "apr_x", ArgsDigest: "d", PlanHash: "p", Channel: approval.ChannelOutOfBand, Approvers: 2}
	by := principalFor(asKey("k_a", ApproveScope), Spec{})
	d := approval.Decision{Approve: true, By: by, KeyFingerprint: GrantProof("key:k_a"), At: time.Now()}
	d.Assertion = v.Seal(a, d, d.At)
	if err := v.Verify(a, d); err != nil {
		t.Fatal(err)
	}
	a.Approvers = 0
	if err := v.Verify(a, d); !errors.Is(err, approval.ErrNoPresence) {
		t.Fatalf("a seal for two verified for one: %v", err)
	}
}

// approvers: 2 is never met on a terminal: the channel is out of band, even on a dev target.
func TestTwoApproversAreOutOfBand(t *testing.T) {
	res := policy.Result{Decision: policy.Approve, Matched: []policy.Match{{Decision: policy.Approve, Approval: &policy.Approval{Channel: approval.ChannelTTYConfirm, Approvers: 2}}}}
	if channel, n := ApprovalChannel(tgt("dev", "self", "self"), res); channel != approval.ChannelOutOfBand || n != 2 {
		t.Fatalf("channel %s, approvers %d", channel, n)
	}
}

// An owner operation whose approval asks for two approvers: a caller holding cerberus.approve
// meeting it directly counts as one approve, and the step answers approval_pending until another
// principal holding it approves; the retry naming the approval then meets it.
func TestAnOwnerOperationWithTwoApproversNeedsOneMoreAfterADirectMeet(t *testing.T) {
	store := withBrakes(t)
	broker := withLiftBroker(t)
	sink := audit.NewMemory()
	g := brakeGate(sink, store)
	r := OwnerApprovalRequest{Connector: "brake", Operation: "lift_lockdown", Target: audit.Target{Kind: "brake.lockdown"}, ArgsDigest: "lockdown",
		What: "lifting the lockdown", Rule: "brake.lift_lockdown", Reason: "two people lift it", Approvers: 2}
	owner := asOwner()
	_, err := g.OwnerApproval(owner, r)
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || coded.Approval == nil || coded.Approval.Progress != "1 of 2 approved" {
		t.Fatalf("a direct meet of two: %v", err)
	}
	id := coded.Approval.ID
	if a, _ := broker.Get(id); a.Status != approval.Pending || len(a.Approvals) != 1 || a.Approvals[0].By.Subject != "user:u_owner" {
		t.Fatalf("the approval %+v", a)
	}
	r.ApprovalID = id
	if _, err = g.OwnerApproval(owner, r); err == nil {
		t.Fatal("met with one of two")
	}
	if _, err = broker.DecideAs(owner, id, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, approval.ErrAlreadyApproved) {
		t.Fatalf("the owner again: %v", err)
	}
	if _, err = broker.DecideAs(asKey("k_second", ApproveScope), id, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatal(err)
	}
	proof, err := g.OwnerApproval(owner, r)
	if err != nil || proof != "approval:"+id {
		t.Fatalf("with both: %q %v", proof, err)
	}

	// One approver is unchanged: met directly, no approval.
	r.Approvers, r.ApprovalID = 0, ""
	if proof, err = g.OwnerApproval(owner, r); err != nil || proof != GrantProof("user:u_owner") {
		t.Fatalf("one approver: %q %v", proof, err)
	}

	// On a call, policy's approvers carry into the step.
	res := policy.Result{Decision: policy.Approve, Matched: []policy.Match{{Rule: "two-person", Decision: policy.Approve, Approval: &policy.Approval{Approvers: 2}}}}
	call := &Call{g: g, policyApprove: &res}
	if _, err = call.OwnerApproval(owner, r); !errors.As(err, &coded) || coded.Code != CodeApprovalPending || coded.Approval.Progress != "1 of 2 approved" {
		t.Fatalf("an OwnerAuthorized call policy asks two approvers for: %v", err)
	}
}

// A pipeline run's approval is asked for by automation acting for whoever started it: with
// self-approval off, that starter does not approve it; another principal does.
func TestAPipelinesStarterDoesNotSelfApprove(t *testing.T) {
	starter := keyPrincipal("k_starter", "cerberus.operate", ApproveScope)
	run := PipelinePrincipal(WithPrincipal(context.Background(), starter), "release")
	if run.OnBehalfOfSubject != "key:k_starter" || run.Subject != "" || len(run.Scopes) != 0 {
		t.Fatalf("pipeline principal %+v", run)
	}
	requester := principalFor(WithPrincipal(context.Background(), run), Spec{})
	if requester.OnBehalfOfSubject != "key:k_starter" {
		t.Fatalf("recorded requester %+v", requester)
	}
	broker, a, _ := pendingApproval(t, requester, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if _, err := broker.DecideAs(as(starter), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the starter approved its run's approval: %v", err)
	}
	if got, err := broker.DecideAs(asKey("k_other", ApproveScope), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("another principal: %+v %v", got, err)
	}

	broker, a, _ = pendingApproval(t, requester, approval.ChannelOutOfBand)
	if got, err := broker.DecideAs(as(starter), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("self-approval on: %+v %v", got, err)
	}
}
