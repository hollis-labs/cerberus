package gate

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/policy"
)

// oobTwoApprovers asks for an out-of-band approval by two people: nothing a
// single person can meet except by breaking glass.
func oobTwoApprovers(t *testing.T) (*Broker, *audit.Memory) {
	t.Helper()
	withPDP(t, constantPDP{decision: policy.Approve, approval: &policy.Approval{Channel: approval.ChannelOutOfBand, Approvers: 2}})
	sink := audit.NewMemory()
	broker, err := NewBroker(sink, filepath.Join(t.TempDir(), "approvals"))
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, broker)
	return broker, sink
}

type notes struct {
	mu   sync.Mutex
	sent []string
}

func (n *notes) install(t *testing.T) {
	setNotifier(func(title, message string) { n.mu.Lock(); n.sent = append(n.sent, title+": "+message); n.mu.Unlock() })
	t.Cleanup(func() { setNotifier(nil) })
}

func breakGlass(args laneArgs, reason, typed string) laneArgs {
	args.BreakGlass = &BreakGlassRequest{Reason: reason, Typed: typed}
	return args
}

// cliHuman is the caller that breaks glass: a key at the CLI holding
// cerberus.approve (whatever its kind label: break glass is a grant).
var cliHuman = Principal{Kind: PrincipalAgent, Via: ViaCLI, Client: "cerberus-cli", Session: "key:k_cli",
	Subject: "key:k_cli", TokenID: "k_cli", AuthMethod: "api_key", Scopes: []string{"cerberus.operate", ApproveScope}}

// On a dev target a principal holding cerberus.approve breaks glass past an
// approve that asks for two out-of-band approvers: it runs, the break_glass record comes before the
// intent and links to it, the operator is notified, and a follow-up opens.
func TestBreakGlassGetsPastAnApprove(t *testing.T) {
	broker, sink := oobTwoApprovers(t)
	var n notes
	n.install(t)
	svc, backend := dockerLane(t, sink)
	ctx := as(cliHuman)
	if _, err := svc.Execute(ctx, breakGlass(devStop(), "the incident needs it now", "dev-box")); err != nil || backend.stopped != "web" {
		t.Fatalf("break glass: %v", err)
	}
	recs := sink.Records()
	var bgAt, intentAt = -1, -1
	for i, r := range recs {
		if r.Kind == audit.KindBreakGlass && bgAt < 0 {
			bgAt = i
		}
		if r.Kind == audit.KindIntent && intentAt < 0 {
			intentAt = i
		}
	}
	if bgAt < 0 || intentAt < 0 || bgAt > intentAt || recs[bgAt].OperationID != recs[intentAt].OperationID || recs[bgAt].BreakGlass.Reason != "the incident needs it now" {
		t.Fatalf("break_glass at %d, intent at %d: %+v", bgAt, intentAt, recs[bgAt])
	}
	open := broker.UnackedBreakGlass()
	if len(open) != 1 || open[0].Channel != approval.ChannelBreakGlass || open[0].Status != approval.Consumed {
		t.Fatalf("follow-ups %+v", open)
	}
	// A break-glass record shows what ran, like any approval (H3).
	if shown := open[0].Shown; shown == nil || len(shown.Plan) == 0 || !strings.Contains(string(shown.Arguments), `"web"`) {
		t.Fatalf("break glass shows %+v", open[0].Shown)
	}
	if o := outcome(recs); o.ApprovalID != open[0].ID {
		t.Fatalf("outcome %+v", o)
	}
	if len(n.sent) != 1 || !strings.Contains(n.sent[0], "break glass used") {
		t.Fatalf("notifications %v", n.sent)
	}
	// Acknowledging needs cerberus.approve (its route); any surface, MCP included.
	mcpApprover := Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Session: "key:k_mcp", Subject: "key:k_mcp", Scopes: []string{ApproveScope}}
	if _, err := broker.AckBreakGlassAs(callerAs(mcpApprover, SurfaceSocket), open[0].ID, "reviewed"); err != nil || len(broker.UnackedBreakGlass()) != 0 {
		t.Fatalf("ack: %v", err)
	}
	if kinds := kinds(sink.Records(), "break_glass"); strings.Join(kinds, ",") != "break_glass,break_glass_acked" {
		t.Fatalf("break-glass records %v", kinds)
	}
}

// Break glass never gets past a deny, and asks for the target typed, a
// reason and cerberus.approve; nothing runs when it is refused.
func TestBreakGlassRefusals(t *testing.T) {
	_, sink := oobTwoApprovers(t)
	svc, backend := dockerLane(t, sink)
	for name, c := range map[string]struct {
		ctx  context.Context
		args laneArgs
		says string
	}{
		"no reason":               {as(cliHuman), breakGlass(devStop(), "  ", "dev-box"), "needs a reason"},
		"wrong typed":             {as(cliHuman), breakGlass(devStop(), "why", "dev"), "target typed exactly (dev-box)"},
		"a key without approve":   {callerAs(keyPrincipal("k_op", "cerberus.operate"), SurfaceSocket), breakGlass(devStop(), "why", "dev-box"), "needs " + ApproveScope},
		"a person without grants": {callerAs(Principal{Kind: PrincipalHuman, Via: ViaCLI}, SurfaceSocket), breakGlass(devStop(), "why", "dev-box"), "needs " + ApproveScope},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := svc.Execute(c.ctx, c.args)
			if connectorErrorCode(err) != CodeApprovalRequired || !strings.Contains(err.Error(), c.says) || backend.stopped != "" {
				t.Fatalf("err = %v", err)
			}
		})
	}
	withPDP(t, constantPDP{decision: policy.Deny})
	if _, err := svc.Execute(as(cliHuman), breakGlass(devStop(), "why", "dev-box")); connectorErrorCode(err) != CodePolicyDenied || !strings.Contains(err.Error(), "never a deny") {
		t.Fatalf("a deny: %v", err)
	}
	withPDP(t, constantPDP{decision: policy.Approve})
	withEnforcement(t, nil)
	if _, err := svc.Execute(as(cliHuman), breakGlass(devStop(), "why", "dev-box")); connectorErrorCode(err) != CodeApprovalRequired || !strings.Contains(err.Error(), "needs the daemon") {
		t.Fatalf("no daemon: %v", err)
	}
}

// Break glass on a target is limited per rolling window by the snapshot.
func TestBreakGlassIsRateLimited(t *testing.T) {
	_, sink := oobTwoApprovers(t)
	svc, backend := dockerLane(t, sink)
	ctx := as(cliHuman)
	for i := 0; i < policy.DefaultBreakGlassPerTarget; i++ {
		if _, err := svc.Execute(ctx, breakGlass(devStop(), "why", "dev-box")); err != nil {
			t.Fatalf("use %d: %v", i, err)
		}
	}
	backend.stopped = ""
	_, err := svc.Execute(ctx, breakGlass(devStop(), "why", "dev-box"))
	if connectorErrorCode(err) != CodeApprovalRequired || !strings.Contains(err.Error(), "limited to 3 per target per 24h0m0s") || !strings.Contains(err.Error(), "next is possible at") || backend.stopped != "" {
		t.Fatalf("the fourth: %v", err)
	}
}

// On a protected target break glass is completed out of band (D2): the call
// asks, a principal holding cerberus.approve approves, and the retry naming
// the approval runs. (A passkey in the old build.)
func TestBreakGlassOnAProtectedTargetIsCompletedOutOfBand(t *testing.T) {
	broker, sink := oobTwoApprovers(t)
	svc, backend := dockerLane(t, sink)
	ctx := as(cliHuman)
	unlabeled := laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true}
	_, err := svc.Execute(ctx, breakGlass(unlabeled, "prod is down", "web"))
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || !strings.Contains(err.Error(), "BREAK GLASS") || backend.stopped != "" {
		t.Fatalf("asking: %v", err)
	}
	a, _ := broker.Get(coded.Approval.ID)
	if a.BreakGlass == nil || a.BreakGlass.Reason != "prod is down" || a.Channel != approval.ChannelOutOfBand {
		t.Fatalf("pending break glass %+v", a)
	}
	if _, err := broker.DecideAs(callerAs(WebSessionPrincipal("s1"), SurfaceWeb), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errNoApproveScope) {
		t.Fatalf("an approve without the scope: %v", err)
	}
	if _, err := broker.DecideAs(asOwner(), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatalf("the owner's approve: %v", err)
	}
	retry := breakGlass(unlabeled, "prod is down", "web")
	retry.ApprovalID = a.ID
	if _, err := svc.Execute(ctx, retry); err != nil || backend.stopped != "web" {
		t.Fatalf("retry: %v", err)
	}
	if open := broker.UnackedBreakGlass(); len(open) != 1 || open[0].ID != a.ID {
		t.Fatalf("follow-ups %+v", open)
	}
}

// With self-approval off, breaking glass (which approves the caller's own
// call) is completed out of band on every target, by another principal
// holding cerberus.approve.
func TestBreakGlassWithSelfApprovalOffIsCompletedByAnother(t *testing.T) {
	broker, sink := oobTwoApprovers(t)
	broker.SetAllowSelfApproval(false)
	svc, backend := dockerLane(t, sink)
	ctx := as(cliHuman)
	_, err := svc.Execute(ctx, breakGlass(devStop(), "the incident needs it now", "dev-box"))
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || backend.stopped != "" {
		t.Fatalf("asking: %v", err)
	}
	if _, err := broker.DecideAs(ctx, coded.Approval.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
		t.Fatalf("the caller approved its own break glass: %v", err)
	}
	if _, err := broker.DecideAs(asOwner(), coded.Approval.ID, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatalf("another approver: %v", err)
	}
	retry := breakGlass(devStop(), "the incident needs it now", "dev-box")
	retry.ApprovalID = coded.Approval.ID
	if _, err := svc.Execute(ctx, retry); err != nil || backend.stopped != "web" {
		t.Fatalf("retry: %v", err)
	}
}
