package gate

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/policy"
)

// An out-of-band approval decided by any principal holding cerberus.approve
// (the owner on the console, a second owner, an API key, an MCP client) is
// approved, carries the grant proof (a digest of the decider's identity, never
// the identity) and its identity, and the retry naming it runs: consume checks
// the recorded decision and asks for no fresh proof.
func TestAGrantHolderApprovesOutOfBandAndItIsConsumable(t *testing.T) {
	secondOwner := ownerPrincipal()
	secondOwner.Session, secondOwner.Subject = "sess_second", "user:u_second"
	for name, decider := range map[string]context.Context{
		"the owner on the console":   asOwner(),
		"a second owner":             WithPrincipal(BeginRequest(context.Background(), SurfaceWeb), secondOwner),
		"an API key holding approve": asKey("k_approver", ApproveScope),
		"an MCP client holding approve": as(Principal{Kind: PrincipalAgent, Via: ViaMCPHTTP, Client: "claude-code", Session: "key:k_mcp",
			Subject: "key:k_mcp", AuthMethod: "api_key", Scopes: []string{"cerberus.read", ApproveScope}}),
	} {
		t.Run(name, func(t *testing.T) {
			withPDP(t, constantPDP{decision: policy.Approve})
			sink := audit.NewMemory()
			broker, err := NewBroker(sink, filepath.Join(t.TempDir(), "approvals"))
			if err != nil {
				t.Fatal(err)
			}
			withEnforcement(t, broker)
			svc, backend := dockerLane(t, sink)
			agent := as(Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Client: "claude-code/2", Session: "s1"})
			// No resource: an unlabeled target, which is protected, so out of band.
			args := laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true}
			_, err = svc.Execute(agent, args)
			var coded *Error
			if !errors.As(err, &coded) || coded.Code != CodeApprovalPending || coded.Approval == nil || coded.Approval.Channel != approval.ChannelOutOfBand {
				t.Fatalf("asking: %v", err)
			}
			if strings.Contains(coded.Approval.ApproveWith, "owner") || !strings.Contains(coded.Approval.ApproveWith, ApproveScope) {
				t.Fatalf("approve_with %q", coded.Approval.ApproveWith)
			}
			a, err := broker.DecideAs(decider, coded.Approval.ID, ApprovalDecisionArgs{Approve: true, Reason: "checked"})
			if err != nil || a.Status != approval.Approved {
				t.Fatalf("the approve: %+v %v", a, err)
			}
			who, _ := PrincipalFrom(decider)
			if a.Decision.By.Subject != who.Subject || a.Decision.KeyFingerprint != GrantProof(who.Subject) || strings.Contains(a.Decision.KeyFingerprint, who.Subject) {
				t.Fatalf("decision %+v", a.Decision)
			}
			args.ApprovalID = a.ID
			if _, err := svc.Execute(agent, args); err != nil || backend.stopped != "web" {
				t.Fatalf("the approved call: %v", err)
			}
			if got, _ := broker.Get(a.ID); got.Status != approval.Consumed {
				t.Fatalf("status %s", got.Status)
			}
			var decided audit.Record
			for _, rec := range sink.Records() {
				if rec.Kind == audit.KindApprovalDecided {
					decided = rec
				}
			}
			if decided.Approval == nil || decided.Approval.KeyFingerprint != a.Decision.KeyFingerprint {
				t.Fatalf("the decided record does not carry the verification: %+v", decided.Approval)
			}
		})
	}
}

// An out-of-band approve by a caller without cerberus.approve is refused,
// whatever its kind label says: a human at the CLI, the console label with no
// grants, an admin key.
func TestOutOfBandApproveWithoutTheScopeIsRefused(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"a human at the CLI with no grants": as(humanCLI),
		"a console session with no grants":  WithPrincipal(BeginRequest(context.Background(), SurfaceWeb), WebSessionPrincipal("sess_x")),
		"an admin key":                      asKey("k_admin", "cerberus.read", "cerberus.operate", "cerberus.admin"),
	} {
		t.Run(name, func(t *testing.T) {
			broker, a, _ := pendingApproval(t, agentMCP, approval.ChannelOutOfBand)
			_, err := broker.DecideAs(ctx, a.ID, ApprovalDecisionArgs{Approve: true})
			if !errors.Is(err, errNoApproveScope) {
				t.Fatalf("err = %v", err)
			}
			if got, _ := broker.Get(a.ID); got.Status != approval.Pending {
				t.Fatalf("status %s", got.Status)
			}
		})
	}
}

// The verifier accepts exactly the proofs DecideAs makes (a grant proof of the decider's
// identity, made with approve, with a version 2 seal), and the decision 0.1 owner-session
// proofs made before them (a human's approve over the web, version 1 seal). It refuses a
// passkey-era decision, a seal made with another key, over another approval or another
// decider, an unsealed marker, a stale seal, a version mismatch and a decider without approve.
func TestGrantVerifierAcceptsOnlyItsProofs(t *testing.T) {
	key, otherKey := audit.NewMemory(), audit.NewMemory()
	v := GrantVerifier{Key: key}
	a := approval.Approval{ID: "ap-1", Channel: approval.ChannelOutOfBand, ArgsDigest: "hmac-sha256:aa", PlanHash: "sha256:bb"}
	other := a
	other.ID = "ap-2"
	now := time.Now()

	decider := audit.Principal{Kind: "agent", Via: "api", Subject: "key:k1", Scopes: []string{ApproveScope}}
	grant := approval.Decision{Approve: true, By: decider, KeyFingerprint: GrantProof("key:k1")}
	sealed := v.Seal(a, grant, now)
	withGrant := func(mut func(*approval.Decision)) approval.Decision {
		d := grant
		d.Assertion = sealed
		mut(&d)
		return d
	}
	impostor := decider
	impostor.Subject = "key:k2"

	session := OwnerSessionProof("sess_owner")
	web := audit.Principal{Kind: "human", Via: ViaWeb}
	v1 := v.SealOwnerSession(a, session, now)
	v1d := func(mut func(*approval.Decision)) approval.Decision {
		d := approval.Decision{Approve: true, By: web, KeyFingerprint: session, Assertion: v1}
		mut(&d)
		return d
	}
	for name, c := range map[string]struct {
		d  approval.Decision
		v  GrantVerifier
		ok bool
	}{
		"a grant decision":                {withGrant(func(*approval.Decision) {}), v, true},
		"a grant decision by any kind":    {withGrant(func(d *approval.Decision) { d.By.Kind, d.By.Via = "human", ViaMCPHTTP }), v, true},
		"recorded at the seal's time":     {withGrant(func(d *approval.Decision) { d.At = now.Add(time.Second) }), v, true},
		"a deny":                          {withGrant(func(d *approval.Decision) { d.Approve = false }), v, false},
		"no proof":                        {approval.Decision{Approve: true, By: decider}, v, false},
		"the grant marker without a seal": {withGrant(func(d *approval.Decision) { d.Assertion = nil }), v, false},
		"a seal made with another key":    {withGrant(func(d *approval.Decision) { d.Assertion = GrantVerifier{Key: otherKey}.Seal(a, grant, now) }), v, false},
		"a seal for another approval":     {withGrant(func(d *approval.Decision) { d.Assertion = v.Seal(other, grant, now) }), v, false},
		"another decider written in":      {withGrant(func(d *approval.Decision) { d.By = impostor }), v, false},
		"another decider's proof":         {withGrant(func(d *approval.Decision) { d.By, d.KeyFingerprint = impostor, GrantProof("key:k2") }), v, false},
		"a decider without approve":       {withGrant(func(d *approval.Decision) { d.By.Scopes = []string{"cerberus.admin"} }), v, false},
		"a decider with no identity":      {withGrant(func(d *approval.Decision) { d.By.Subject = "" }), v, false},
		"recorded long after the seal":    {withGrant(func(d *approval.Decision) { d.At = now.Add(time.Hour) }), v, false},
		"a version 1 seal on a grant":     {withGrant(func(d *approval.Decision) { d.Assertion = v.SealOwnerSession(a, d.KeyFingerprint, now) }), v, false},
		"no key":                          {withGrant(func(*approval.Decision) {}), GrantVerifier{}, false},
		"an owner-session decision":       {v1d(func(*approval.Decision) {}), v, true},
		"an owner-session seal, other key": {v1d(func(d *approval.Decision) {
			d.Assertion = GrantVerifier{Key: otherKey}.SealOwnerSession(a, session, now)
		}), v, false},
		"a seal for another session":           {v1d(func(d *approval.Decision) { d.Assertion = v.SealOwnerSession(a, OwnerSessionProof("other"), now) }), v, false},
		"an owner-session marker by an agent":  {v1d(func(d *approval.Decision) { d.By.Kind = "agent" }), v, false},
		"an owner-session marker over the CLI": {v1d(func(d *approval.Decision) { d.By.Via = ViaCLI }), v, false},
		"a version 2 seal on owner-session":    {v1d(func(d *approval.Decision) { g := grant; g.KeyFingerprint = session; d.Assertion = v.Seal(a, g, now) }), v, false},
		"a passkey fingerprint":                {approval.Decision{Approve: true, By: web, KeyFingerprint: "sha256:abcdef", Assertion: []byte(`{"v":2}`)}, v, false},
		"the bare marker":                      {v1d(func(d *approval.Decision) { d.KeyFingerprint = ownerSessionPrefix }), v, false},
		"a raw session id":                     {v1d(func(d *approval.Decision) { d.KeyFingerprint = ownerSessionPrefix + "sess_owner" }), v, false},
	} {
		err := c.v.Verify(a, c.d)
		if (err == nil) != c.ok || (err != nil && !errors.Is(err, approval.ErrNoPresence)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An approval decided by the owner's console session before grant-based authority (an
// owner-session proof, a version 1 seal, a requester recorded without its identity) stays
// consumable by its requester after the upgrade, and verifies.
func TestAnOwnerSessionDecisionMadeBeforeTheUpgradeIsStillConsumable(t *testing.T) {
	withPDP(t, constantPDP{decision: policy.Approve})
	sink := audit.NewMemory()
	dir := filepath.Join(t.TempDir(), "approvals")
	broker, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, broker)
	svc, backend := dockerLane(t, sink)
	before := as(Principal{Kind: PrincipalAgent, Via: "api", Client: "key:k1", Session: "key:k1"})
	args := laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": "web"}, Acknowledged: true}
	_, err = svc.Execute(before, args)
	var coded *Error
	if !errors.As(err, &coded) || coded.Approval == nil {
		t.Fatalf("asking: %v", err)
	}
	a, _ := broker.Get(coded.Approval.ID)
	if a.Principal.Subject != "" {
		t.Fatalf("the old requester carries an identity: %+v", a.Principal)
	}
	v := GrantVerifier{Key: sink}
	proof := OwnerSessionProof("sess_owner")
	store, err := approval.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Decide(a.ID, approval.Decision{Approve: true, By: audit.Principal{Kind: "human", Surface: "web", Via: ViaWeb, Session: "sess_owner"},
		Surface: ViaWeb, KeyFingerprint: proof, Assertion: v.SealOwnerSession(a, proof, time.Now())}, v); err != nil {
		t.Fatalf("the owner-session decision: %v", err)
	}
	reopened, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, reopened)
	svc2, backend2 := dockerLane(t, sink)
	_ = backend
	after := asKey("k1", "cerberus.read", "cerberus.operate")
	args.ApprovalID = a.ID
	if _, err := svc2.Execute(after, args); err != nil || backend2.stopped != "web" {
		t.Fatalf("the approved call after the upgrade: %v", err)
	}
	if got, _ := reopened.Get(a.ID); got.Status != approval.Consumed {
		t.Fatalf("status %s", got.Status)
	}
	report, err := VerifyApprovals(dir, sink)
	if err != nil || strings.Join(report.Verified, ",") != a.ID || report.Err() != nil {
		t.Fatalf("report %+v %v", report, err)
	}
}

// A forged decision appended to the approvals store: a process that can write the store (here
// through the store's own API, so the store's hash chain is intact) but cannot read the digest
// key marks pending approvals approved with a grant proof (version 2) and with the owner-session
// marker (version 1). Neither approval can be used, and VerifyApprovals fails on both; the
// genuine grant approve beside them verifies, and a pre-cutover decision is listed as legacy,
// not failed.
func TestAForgedDecisionFailsVerification(t *testing.T) {
	withPDP(t, constantPDP{decision: policy.Approve})
	sink := audit.NewMemory()
	dir := filepath.Join(t.TempDir(), "approvals")
	broker, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, broker)
	svc, _ := dockerLane(t, sink)
	agent := as(Principal{Kind: PrincipalAgent, Via: ViaMCPStdio, Client: "claude-code/2", Session: "s1"})
	ask := func(container string) string {
		t.Helper()
		_, askErr := svc.Execute(agent, laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": container}, Acknowledged: true})
		var coded *Error
		if !errors.As(askErr, &coded) || coded.Approval == nil {
			t.Fatalf("asking: %v", askErr)
		}
		return coded.Approval.ID
	}
	genuine, forged, forgedGrant, legacy := ask("web"), ask("db"), ask("queue"), ask("cache")
	if _, err = broker.DecideAs(asOwner(), genuine, ApprovalDecisionArgs{Approve: true}); err != nil {
		t.Fatal(err)
	}

	store, err := approval.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var trustAll trustingVerifier
	web := audit.Principal{Kind: "human", Via: ViaWeb}
	forgedSeal, _ := json.Marshal(map[string]any{"v": 1, "t": time.Now().UnixNano(), "mac": "hmac-sha256:" + strings.Repeat("0", 64)})
	if _, err = store.Decide(forged, approval.Decision{Approve: true, By: web, Surface: ViaWeb, KeyFingerprint: OwnerSessionProof("sess_owner"), Assertion: forgedSeal}, trustAll); err != nil {
		t.Fatal(err)
	}
	keyBy := principalFor(asKey("k_forger", ApproveScope), Spec{})
	forgedV2, _ := json.Marshal(map[string]any{"v": 2, "t": time.Now().UnixNano(), "scope": ApproveScope, "mac": "hmac-sha256:" + strings.Repeat("0", 64)})
	if _, err = store.Decide(forgedGrant, approval.Decision{Approve: true, By: keyBy, Surface: "api", KeyFingerprint: GrantProof("key:k_forger"), Assertion: forgedV2}, trustAll); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Decide(legacy, approval.Decision{Approve: true, By: web, Surface: ViaWeb, KeyFingerprint: "sha256:passkey-fingerprint", Assertion: []byte(`{"v":2}`)}, trustAll); err != nil {
		t.Fatal(err)
	}

	// The retry naming the forged approval, through a broker reopened over the edited store,
	// does not run.
	reopened, err := NewBroker(sink, dir)
	if err != nil {
		t.Fatal(err)
	}
	withEnforcement(t, reopened)
	svc2, backend := dockerLane(t, sink)
	for container, id := range map[string]string{"db": forged, "queue": forgedGrant} {
		_, err = svc2.Execute(agent, laneArgs{Connector: "docker", Operation: "stop", Config: map[string]any{"container": container}, Acknowledged: true, ApprovalID: id})
		if err == nil || backend.stopped == container {
			t.Fatalf("the forged approval %s was usable: %v (stopped %q)", id, err, backend.stopped)
		}
		if !errors.Is(err, approval.ErrNoPresence) && !strings.Contains(err.Error(), "presence") && !strings.Contains(err.Error(), "verif") && !strings.Contains(err.Error(), "proof") {
			t.Fatalf("refused for another reason than its proof: %v", err)
		}
	}
	report, err := VerifyApprovals(dir, sink)
	if err != nil {
		t.Fatal(err)
	}
	failed := append([]string(nil), report.Failed...)
	sort.Strings(failed)
	wantFailed := []string{forged, forgedGrant}
	sort.Strings(wantFailed)
	if strings.Join(report.Verified, ",") != genuine || strings.Join(failed, ",") != strings.Join(wantFailed, ",") || strings.Join(report.Legacy, ",") != legacy {
		t.Fatalf("report %+v, want verified %s, failed %v, legacy %s", report, genuine, wantFailed, legacy)
	}
	if report.Err() == nil || !strings.Contains(report.Err().Error(), forged) || !strings.Contains(report.Err().Error(), forgedGrant) {
		t.Fatalf("verdict %v", report.Err())
	}
	if clean, _ := VerifyApprovals(dir, audit.NewMemory()); clean.Err() == nil {
		t.Fatal("verification under another key passed")
	}
}

// trustingVerifier accepts any decision: the forger's own store write.
type trustingVerifier struct{}

func (trustingVerifier) Verify(approval.Approval, approval.Decision) error { return nil }
