package gate

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/policy"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// pendingApproval asks a fresh broker for an approval on behalf of
// requester, through channel.
func pendingApproval(t *testing.T, requester audit.Principal, channel string) (*Broker, approval.Approval, *audit.Memory) {
	t.Helper()
	sink := audit.NewMemory()
	broker, err := NewBroker(sink, filepath.Join(t.TempDir(), "approvals"))
	if err != nil {
		t.Fatal(err)
	}
	intent := audit.Record{Kind: audit.KindIntent, OperationID: audit.NewID(), Principal: requester, Connector: "docker", Operation: "stop",
		Effect: "lifecycle", Target: audit.Target{Kind: "docker.container", Resource: "web", Env: "dev", Owner: "self"}, ArgsDigest: "digest"}
	a, err := broker.Request(context.Background(), intent, policy.Result{Decision: policy.Approve}, channel, approval.ScopeOnce, time.Hour, PlanSnapshot{Hash: "sha256:plan"})
	if err != nil {
		t.Fatal(err)
	}
	return broker, a, sink
}

func as(p Principal) context.Context {
	return WithPrincipal(BeginRequest(context.Background(), SurfaceSocket), p)
}

var (
	agentMCP  = audit.Principal{Kind: "agent", Surface: "socket", Via: ViaMCPStdio, Client: "claude-code"}
	humanCLI  = Principal{Kind: PrincipalHuman, Via: ViaCLI, Client: "cerberus-cli", UID: 501}
	humanWeb  = Principal{Kind: PrincipalHuman, Via: ViaWeb, Session: "s1"}
	agentCLI  = Principal{Kind: PrincipalAgent, Via: ViaCLI, Client: "cerberus-cli"}
	mcpCaller = Principal{Kind: PrincipalAgent, Via: ViaMCPHTTP, Client: "some-agent"}
)

// withScopes is p authenticated as identity, holding scopes.
func withScopes(p Principal, identity string, scopes ...string) Principal {
	p.Subject, p.AuthMethod, p.Scopes = identity, "api_key", scopes
	return p
}

// Who approves is a grant, not a kind or a surface: any principal holding
// cerberus.approve approves (a key at the CLI, an MCP client, a person on the
// console, an agent over the web); one without it is refused, whatever its
// kind label says, and so is one with no identity or one that only claims its
// scopes. A deny is always allowed.
func TestApprovingIsTheApproveScope(t *testing.T) {
	for _, c := range []struct {
		name    string
		by      Principal
		approve bool
		want    error
	}{
		{"a key at the CLI holding approve", withScopes(agentCLI, "key:k_cli", ApproveScope), true, nil},
		{"an MCP client holding approve", withScopes(mcpCaller, "key:k_mcp", ApproveScope), true, nil},
		{"a person on the console holding *", withScopes(humanWeb, "user:u1", "*"), true, nil},
		{"an agent holding cerberus.*", withScopes(agentCLI, "key:k_all", "cerberus.*"), true, nil},
		{"a human without approve", withScopes(humanCLI, "user:u2", "cerberus.admin", "cerberus.operate"), true, errNoApproveScope},
		{"an admin key without approve", withScopes(agentCLI, "key:k_admin", "cerberus.admin"), true, errNoApproveScope},
		{"approve with no identity", withScopes(humanWeb, "", ApproveScope), true, errNoApproveScope},
		{"approve only claimed", func() Principal { p := withScopes(mcpCaller, "key:k", ApproveScope); p.SelfReported = true; return p }(), true, errNoApproveScope},
		{"no scopes may deny", mcpCaller, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			broker, a, _ := pendingApproval(t, agentMCP, approval.ChannelTTYConfirm)
			got, err := broker.DecideAs(as(c.by), a.ID, ApprovalDecisionArgs{Approve: c.approve})
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if c.want == nil && got.Status != map[bool]approval.Status{true: approval.Approved, false: approval.Denied}[c.approve] {
				t.Fatalf("status = %s", got.Status)
			}
			if c.want != nil {
				if got.Status != approval.Pending {
					t.Fatalf("a refused decision changed the approval: %s", got.Status)
				}
				if status, msg := ApprovalErrorStatus(err, a.ID); status != http.StatusForbidden || !strings.Contains(msg, ApproveScope) {
					t.Fatalf("refusal %d %q", status, msg)
				}
			}
			if err != nil && redact.Text(err.Error()) != err.Error() {
				t.Fatalf("redaction rewrote the refusal: %q", redact.Text(err.Error()))
			}
			if c.want == nil && c.approve && (got.Decision.By.Subject != c.by.Subject || got.Decision.KeyFingerprint != GrantProof(c.by.Subject)) {
				t.Fatalf("the decision does not record its decider: %+v", got.Decision)
			}
		})
	}
}

// Self-approval is a setting (cerberus.approvals.allow_self_approval),
// compared by identity, never by surface: allowed by default, so the identity
// that asked approves its own request; off, the same user (even through
// another session or a minted token) or the same key is refused, another
// identity approves, and a deny or a revoke is never restricted.
func TestSelfApprovalIsASettingByIdentity(t *testing.T) {
	requester := audit.Principal{Kind: "agent", Surface: "socket", Via: "api", Client: "key:k1", Session: "key:k1", Subject: "key:k1", Scopes: []string{ApproveScope}}
	sameKey := withScopes(Principal{Kind: PrincipalAgent, Via: "api", Session: "key:k1"}, "key:k1", ApproveScope)
	sameKeyOverMCP := withScopes(mcpCaller, "key:k1", ApproveScope)
	otherKey := withScopes(Principal{Kind: PrincipalAgent, Via: "api", Session: "key:k2"}, "key:k2", ApproveScope)

	for _, ch := range []string{approval.ChannelTTYConfirm, approval.ChannelOutOfBand} {
		broker, a, _ := pendingApproval(t, requester, ch)
		if got, err := broker.DecideAs(as(sameKey), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
			t.Fatalf("%s: self-approval by default: %+v %v", ch, got, err)
		}
	}

	broker, a, _ := pendingApproval(t, requester, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	for name, by := range map[string]Principal{"the same key": sameKey, "the same key over MCP": sameKeyOverMCP} {
		_, err := broker.DecideAs(as(by), a.ID, ApprovalDecisionArgs{Approve: true})
		if !errors.Is(err, errSelfApproval) {
			t.Fatalf("%s approved its own request with self-approval off: %v", name, err)
		}
		if status, msg := ApprovalErrorStatus(err, a.ID); status != http.StatusForbidden || !strings.Contains(msg, "allow_self_approval") {
			t.Fatalf("%s: %d %q", name, status, msg)
		}
	}
	if got, err := broker.DecideAs(as(otherKey), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("another key: %+v %v", got, err)
	}
	if got, err := broker.RevokeAs(as(sameKey), a.ID, ApprovalRevokeArgs{}); err != nil || got.Status != approval.Revoked {
		t.Fatalf("revoking is never restricted: %+v %v", got, err)
	}

	// A person: the same user through another console session, or a token
	// minted from it, is the same identity.
	person := audit.Principal{Kind: "human", Surface: "web", Via: ViaWeb, Session: "sess_a", Subject: "user:u1", Scopes: []string{"*"}}
	broker, a, _ = pendingApproval(t, person, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	otherSession := withScopes(Principal{Kind: PrincipalHuman, Via: ViaWeb, Session: "sess_b"}, "user:u1", "*")
	minted := withScopes(Principal{Kind: PrincipalAgent, Via: "api", Session: "user:u1"}, "user:u1", "*")
	minted.TokenID = "jti_1"
	for name, by := range map[string]Principal{"another session": otherSession, "a minted token": minted} {
		if _, err := broker.DecideAs(as(by), a.ID, ApprovalDecisionArgs{Approve: true}); !errors.Is(err, errSelfApproval) {
			t.Fatalf("%s of the requester approved: %v", name, err)
		}
	}
	if got, err := broker.DecideAs(as(sameKey), a.ID, ApprovalDecisionArgs{Approve: false, Reason: "no"}); err != nil || got.Status != approval.Denied {
		t.Fatalf("a deny: %+v %v", got, err)
	}
	broker, a, _ = pendingApproval(t, person, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if got, err := broker.DecideAs(as(otherSession), a.ID, ApprovalDecisionArgs{Approve: false}); err != nil || got.Status != approval.Denied {
		t.Fatalf("the requester denies its own request: %+v %v", got, err)
	}
	// Unknown identities are not the same identity.
	broker, a, _ = pendingApproval(t, agentMCP, approval.ChannelOutOfBand)
	broker.SetAllowSelfApproval(false)
	if got, err := broker.DecideAs(as(otherKey), a.ID, ApprovalDecisionArgs{Approve: true}); err != nil || got.Status != approval.Approved {
		t.Fatalf("an approval asked with no identity: %+v %v", got, err)
	}
}

// Out of band, a decision is made by the approve scope and carries its sealed
// grant proof; a decision without it (written around DecideAs) fails closed.
func TestOutOfBandApproveFailsClosedWithoutTheGrantProof(t *testing.T) {
	broker, a, _ := pendingApproval(t, agentMCP, approval.ChannelOutOfBand)
	by := principalFor(as(withScopes(humanCLI, "user:u1", "*")), Spec{})
	_, err := broker.Decide(context.Background(), a.ID, approval.Decision{Approve: true, By: by})
	if !errors.Is(err, approval.ErrNoPresence) {
		t.Fatalf("an out-of-band approve without the proof: %v", err)
	}
	if status, msg := ApprovalErrorStatus(err, a.ID); status != http.StatusForbidden || !strings.Contains(msg, ApproveScope) || strings.Contains(msg, "console") || redact.Text(msg) != msg {
		t.Fatalf("status %d, message %q", status, msg)
	}
	if got, _ := broker.Get(a.ID); got.Status != approval.Pending {
		t.Fatalf("status = %s", got.Status)
	}
	if _, err := broker.DecideAs(as(humanCLI), a.ID, ApprovalDecisionArgs{Approve: false, Reason: "not now"}); err != nil {
		t.Fatalf("an out-of-band deny needs no proof: %v", err)
	}
}

// Deciding and revoking decide as the caller, and a refusal maps to a coded
// status with what to do (the old build's socket routes, without the
// socket).
func TestDecideAndRevokeAsTheCaller(t *testing.T) {
	broker, a, _ := pendingApproval(t, agentMCP, approval.ChannelTTYConfirm)
	if _, err := broker.DecideAs(as(mcpCaller), a.ID, ApprovalDecisionArgs{Approve: true}); err == nil {
		t.Fatal("a caller without approve approved")
	} else if status, msg := ApprovalErrorStatus(err, a.ID); status != http.StatusForbidden || !strings.Contains(msg, ApproveScope) {
		t.Fatalf("approve without the scope: %d %s", status, msg)
	}
	approver := withScopes(mcpCaller, "key:k_mcp", ApproveScope)
	got, err := broker.DecideAs(as(approver), a.ID, ApprovalDecisionArgs{Approve: true, Reason: "looked at the plan"})
	if err != nil || got.Status != approval.Approved || got.Decision.By.Via != ViaMCPHTTP || got.Decision.By.Subject != "key:k_mcp" {
		t.Fatalf("MCP approve: %+v %v", got, err)
	}
	if _, err := broker.DecideAs(as(approver), a.ID, ApprovalDecisionArgs{Approve: false}); err == nil {
		t.Fatal("decided twice")
	} else if status, _ := ApprovalErrorStatus(err, a.ID); status != http.StatusConflict {
		t.Fatalf("deciding twice: %d", status)
	}
	if got, err := broker.RevokeAs(as(mcpCaller), a.ID, ApprovalRevokeArgs{}); err != nil || got.Status != approval.Revoked {
		t.Fatalf("revoke: %+v %v", got, err)
	}
	if _, err := broker.DecideAs(as(humanCLI), "nope", ApprovalDecisionArgs{Approve: false}); err == nil {
		t.Fatal("an unknown id was decided")
	} else if status, _ := ApprovalErrorStatus(err, "nope"); status != http.StatusNotFound {
		t.Fatalf("unknown id: %d", status)
	}
}
