package gate

import (
	"context"
	"errors"
	"testing"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
)

// ownKey is an API key the owner (user:u_owner) created: the HTTP layer names its creator as
// Parent, so it is the owner's identity, not one of its own.
func ownKey(id string, scopes ...string) Principal {
	p := keyPrincipal(id, scopes...)
	p.Parent = "user:u_owner"
	return p
}

// A person and the key they created are one identity: with self-approval off, a request made
// with the owner's own key is not approved by the owner's console session (nor the other way
// round), while a key minted offline (no creator) is its own identity and another person
// approves either.
func TestAPersonAndTheirOwnKeyAreOneIdentityForSelfApproval(t *testing.T) {
	keyRequester := principalFor(as(ownKey("k_own", "cerberus.operate", ApproveScope)), Spec{})
	if keyRequester.Parent != "user:u_owner" || IdentityOf(keyRequester) != "user:u_owner" {
		t.Fatalf("the key's principal %+v", keyRequester)
	}
	broker, a, _ := pendingApproval(t, keyRequester, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if _, err := broker.DecideAs(asOwner(), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the owner approved what their own key asked for: %v", err)
	}
	sessionRequester := principalFor(asOwner(), Spec{})
	broker, a, _ = pendingApproval(t, sessionRequester, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if _, err := broker.DecideAs(as(ownKey("k_own", ApproveScope)), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the owner's own key approved the owner's request: %v", err)
	}
	// A key minted offline, with no creator, is its own identity: the owner approves its request.
	offline := principalFor(asKey("k_offline", "cerberus.operate", ApproveScope), Spec{})
	broker, a, _ = pendingApproval(t, offline, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if got, err := broker.DecideAs(asOwner(), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("the owner approving an offline key's request: %+v %v", got, err)
	}
	// The decision is sealed under the resolved identity, and verifies.
	broker, a, _ = pendingApproval(t, agentMCP, approval.ChannelOutOfBand)
	got, err := broker.DecideAs(as(ownKey("k_own", ApproveScope)), a.ID, ApprovalDecisionArgs{Approve: true})
	if err != nil || got.Decision.KeyFingerprint != GrantProof("user:u_owner") || got.Decision.By.Subject != "key:k_own" {
		t.Fatalf("decision %+v %v", got.Decision, err)
	}
	if err := (GrantVerifier{Key: broker.sink.(*audit.Memory)}).Verify(got, *got.Decision); err != nil {
		t.Fatalf("the decision does not verify: %v", err)
	}
	edited := *got.Decision
	edited.By.Parent = "user:u_other"
	if err := (GrantVerifier{Key: broker.sink.(*audit.Memory)}).Verify(got, edited); err == nil {
		t.Fatal("a decision with its creator edited still verifies")
	}
}

// approvers: 2 counts a person and their own key as one approver: the owner's console session
// and the owner's key do not make two.
func TestAPersonAndTheirOwnKeyAreOneApprover(t *testing.T) {
	broker, sink, _ := twoApprovers(t)
	svc, _ := dockerLane(t, sink)
	agent := as(Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Client: "claude-code/2", Session: "s1"})
	ref := askFor(agent, t, svc, laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true})
	if _, err := broker.DecideAs(asOwner(), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := broker.DecideAs(as(ownKey("k_own", ApproveScope)), ref.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, approval.ErrAlreadyApproved) {
		t.Fatalf("the owner's own key counted as a second approver: %v", err)
	}
	if a, err := broker.DecideAs(asKey("k_offline", ApproveScope), ref.ID, ApprovalDecisionArgs{Approve: true}); err != nil || a.Status != approval.Approved {
		t.Fatalf("an offline key as the second approver: %+v %v", a, err)
	}
}

// An approval asked for before callers carried their identity has only its session: with
// self-approval off, the caller behind that session does not approve it.
func TestAPreUpgradeRequesterDoesNotApproveItsOwnRequest(t *testing.T) {
	old := audit.Principal{Kind: "agent", Surface: "socket", Via: "api", Client: "key:k1", Session: "key:k1"}
	broker, a, _ := pendingApproval(t, old, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if _, err := broker.DecideAs(asKey("k1", ApproveScope), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the old requester approved its own request: %v", err)
	}
	if got, err := broker.DecideAs(asKey("k2", ApproveScope), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("another key: %+v %v", got, err)
	}
}

// A pipeline run started with the owner's own key acts for the owner.
func TestAPipelineActsForTheKeysCreator(t *testing.T) {
	p := PipelinePrincipal(as(ownKey("k_own", "cerberus.operate")), "deploy")
	if p.OnBehalfOfSubject != "user:u_owner" {
		t.Fatalf("pipeline principal %+v", p)
	}
}

// With self-approval off, whoever broke glass does not acknowledge their own follow-up; another
// principal holding approve does.
func TestBreakGlassFollowUpIsNotAckedBySelf(t *testing.T) {
	broker, sink := oobTwoApprovers(t)
	svc, _ := dockerLane(t, sink)
	ctx := as(cliHuman)
	if _, err := svc.Execute(ctx, breakGlass(devStop(), "the incident needs it now", "dev-box")); err != nil {
		t.Fatalf("break glass: %v", err)
	}
	open := broker.UnackedBreakGlass()
	if len(open) != 1 {
		t.Fatalf("follow-ups %+v", open)
	}
	broker.SetAllowSelfApproval(false)
	if _, err := broker.AckBreakGlassAs(ctx, open[0].ID, "mine"); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the breaker acknowledged their own follow-up: %v", err)
	}
	if _, err := broker.AckBreakGlassAs(asOwner(), open[0].ID, "reviewed"); err != nil || len(broker.UnackedBreakGlass()) != 0 {
		t.Fatalf("another approver's ack: %v", err)
	}
}

// A person without cerberus.approve (a member-role console session, which holds operate through
// cerberus.use) does not confirm their own call; the approval goes to a principal holding approve.
func TestAMemberSessionDoesNotConfirmOnTheCall(t *testing.T) {
	sink := audit.NewMemory()
	enforcedBroker(t, sink)
	svc, backend := dockerLane(t, sink)
	member := WebSessionPrincipal("sess-member")
	member.Subject, member.AuthMethod, member.Scopes = "user:u_member", "session", []string{"cerberus.use", "cerberus.operate", "cerberus.read"}
	ctx := WithPrincipal(BeginRequest(context.Background(), SurfaceWeb), member)
	_, err := svc.Execute(ctx, devStop())
	var coded *Error
	if !errors.As(err, &coded) || coded.Approval == nil {
		t.Fatalf("asking: %v", err)
	}
	args := devStop()
	args.ApprovalID, args.ConfirmedPlanHash = coded.Approval.ID, shownHash(ctx, t, svc, devStop())
	if _, err = svc.Execute(ctx, args); connectorErrorCode(err) != CodeApprovalRequired || backend.stopped != "" {
		t.Fatalf("a member session confirmed on the call: %v", err)
	}
}
