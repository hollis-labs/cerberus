package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/policy"
)

// tokens is a verifier over fixed bearer tokens, standing in for the identity module.
type tokens map[string]libauth.Principal

func (v tokens) Verify(_ context.Context, token string) (libauth.Principal, error) {
	p, ok := v[token]
	if !ok {
		return libauth.Principal{}, libauth.ErrInvalidToken
	}
	return p, nil
}

// The callers of the grant tests, by bearer token. Keys carry their own id as token id, as the
// identity module verifies them.
// keyCreators is who created which key, as the identity module's table says: k_own and
// k_owntok's key by the owner, the rest offline.
// k_kid is a key the offline approve key minted, k_ownkid one the owner's key minted: each counts
// as the top of its chain of creators (resolveKeyCreator).
func keyCreators(_ context.Context, keyID string) (string, error) {
	switch keyID {
	case "k_own", "k_ownkid":
		return "user:u1", nil
	case "k_kid":
		return "key:k_appr", nil
	}
	return "", nil
}

var grantCallers = tokens{
	// The owner's own key (the identity module names its creator as Parent), and a token minted
	// from it (which names only the key).
	"own-key":     {Verified: true, ID: "key:k_own", Kind: libauth.KindService, TokenID: "k_own", Parent: "user:u1", Display: "mine", Scopes: []string{ScopeRead, ScopeOperate, ScopeApprove}},
	"own-token":   {Verified: true, ID: "key:k_own", Kind: libauth.KindService, TokenID: "jti_own", Parent: "k_own", Scopes: []string{ScopeRead, ScopeApprove}},
	"owner":       {Verified: true, ID: "user:u1", Kind: "user", SessionID: "s1", Scopes: []string{"*"}},
	"owner2":      {Verified: true, ID: "user:u2", Kind: "user", SessionID: "s2", Scopes: []string{"*"}},
	"admin-user":  {Verified: true, ID: "user:u3", Kind: "user", SessionID: "s3", Scopes: []string{"cerberus.admin", ScopeUse, ScopeRead}},
	"member-user": {Verified: true, ID: "user:u4", Kind: "user", SessionID: "s4", Scopes: []string{ScopeUse, ScopeRead}},
	"guest-user":  {Verified: true, ID: "user:u5", Kind: "user", SessionID: "s5", Scopes: []string{ScopeRead}},
	"admin-key":   {Verified: true, ID: "key:k_admin", Kind: libauth.KindService, TokenID: "k_admin", Display: "ops", Scopes: []string{ScopeRead, ScopeOperate, ScopeAdmin}},
	"approve-key": {Verified: true, ID: "key:k_appr", Kind: libauth.KindService, TokenID: "k_appr", Display: "approver", Scopes: []string{ScopeRead, ScopeOperate, ScopeAdmin, ScopeApprove}},
	"approve-tok": {Verified: true, ID: "key:k_appr", Kind: libauth.KindService, TokenID: "jti_1", Parent: "k_appr", Scopes: []string{ScopeRead, ScopeApprove}},
	"approve-kid": {Verified: true, ID: "key:k_kid", Kind: libauth.KindService, TokenID: "k_kid", Display: "minted by approver", Scopes: []string{ScopeRead, ScopeOperate, ScopeApprove}},
	"own-kid":     {Verified: true, ID: "key:k_ownkid", Kind: libauth.KindService, TokenID: "k_ownkid", Display: "minted by mine", Scopes: []string{ScopeRead, ScopeApprove}},
	"mcp-key":     {Verified: true, ID: "key:k_mcp", Kind: libauth.KindService, TokenID: "k_mcp", Display: MCPKeyName, Scopes: []string{ScopeRead, ScopeOperate, ScopeApprove}},
}

// guardedAPI is a gated API behind the real auth guard, in enforce mode, over grantCallers,
// with cerberus.use read as cerberus.operate (UseImpliesOperate) as the serving process does.
type guardedAPI struct {
	h http.Handler
	w *gatetest.World
}

func newGuardedAPI(t *testing.T, o gatetest.Options) *guardedAPI {
	t.Helper()
	w := gatetest.New(t, o)
	resources := []config.ResourceDef{devResource}
	a, err := New(Options{Resources: func() ([]config.ResourceDef, error) { return resources, nil }, Observer: fixedObserver{}, KeyCreator: keyCreators,
		Home: t.TempDir(), Gate: w.Gate, Mutator: laneOver(t, w, resources)})
	if err != nil {
		t.Fatal(err)
	}
	table := libauth.NewScopeTable()
	a.RegisterScopes(table)
	guard, err := libauth.New(libauth.Config{Mode: libauth.ModeEnforce, Scopes: table, Verifier: UseImpliesOperate(grantCallers)})
	if err != nil {
		t.Fatal(err)
	}
	return &guardedAPI{h: guard.Middleware(a.Mux()), w: w}
}

func (g *guardedAPI) send(t *testing.T, token, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	g.h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// pending asks for an out-of-band approval on behalf of requester, as the gate records one.
func (g *guardedAPI) pending(t *testing.T, requester audit.Principal) string {
	t.Helper()
	intent := audit.Record{Kind: audit.KindIntent, OperationID: audit.NewID(), Principal: requester, Connector: "docker", Operation: "stop",
		Effect: "lifecycle", Target: audit.Target{Kind: "docker.container", Resource: "web"}, ArgsDigest: "digest"}
	a, err := g.w.Broker.Request(context.Background(), intent, policy.Result{Decision: policy.Approve}, approval.ChannelOutOfBand, approval.ScopeOnce, time.Hour, gate.PlanSnapshot{Hash: "sha256:plan"})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// requesterFor is the principal the gate records for a caller's own request.
func requesterFor(token string) audit.Principal {
	p := grantCallers[token]
	_, who := GatePrincipal(p, true)
	return audit.Principal{Kind: string(who.Kind), Surface: "socket", Via: who.Via, Client: who.Client, Session: who.Session, Subject: who.Subject,
		TokenID: who.TokenID, AuthMethod: who.AuthMethod, Scopes: who.Scopes}
}

// Deciding an approval is cerberus.approve, from any principal on any surface: an API key, a
// token minted from it, an MCP client's key, the owner's console session and a second owner
// each decide one, and the decision records who decided it (identity, token, scopes) and carries
// the grant proof. A key without approve is refused by the guard (403 scope_required), on decide,
// revoke and ack-break-glass alike.
func TestAnyPrincipalHoldingApproveDecides(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	agent := audit.Principal{Kind: "agent", Surface: "socket", Via: gate.ViaMCPStdio, Client: "claude-code", Session: "key:k_agent", Subject: "key:k_agent"}
	for _, c := range []struct {
		token, subject, via string
	}{
		{"approve-key", "key:k_appr", ViaAPI},
		{"approve-tok", "key:k_appr", ViaAPI},
		{"mcp-key", "key:k_mcp", gate.ViaMCPStdio},
		{"owner", "user:u1", gate.ViaWeb},
		{"owner2", "user:u2", gate.ViaWeb},
	} {
		id := g.pending(t, agent)
		code, body := g.send(t, c.token, "POST", "/api/approvals/"+id+"/decide", `{"approve":true,"reason":"checked"}`)
		if code != http.StatusOK || !strings.Contains(body, `"status":"approved"`) {
			t.Fatalf("%s deciding: %d %s", c.token, code, body)
		}
		a, _ := g.w.Broker.Get(id)
		d := a.Decision
		if d == nil || d.By.Subject != c.subject || d.By.Via != c.via || d.KeyFingerprint != gate.GrantProof(c.subject) || len(d.Assertion) == 0 ||
			!gate.HoldsScope(d.By, ScopeApprove) || d.By.AuthMethod == "" {
			t.Fatalf("%s: decision %+v", c.token, d)
		}
		if err := (gate.GrantVerifier{Key: g.w.Sink}).Verify(a, *d); err != nil {
			t.Fatalf("%s: the decision does not verify: %v", c.token, err)
		}
	}
	id := g.pending(t, agent)
	for _, action := range []string{"decide", "revoke", "ack-break-glass"} {
		code, body := g.send(t, "admin-key", "POST", "/api/approvals/"+id+"/"+action, `{"approve":true}`)
		if code != http.StatusForbidden || !strings.Contains(body, "scope_required") {
			t.Fatalf("a key without approve on %s: %d %s", action, code, body)
		}
	}
	if code, body := g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("decide: %d %s", code, body)
	}
	if code, body := g.send(t, "mcp-key", "POST", "/api/approvals/"+id+"/revoke", `{"reason":"changed my mind"}`); code != http.StatusOK || !strings.Contains(body, `"status":"revoked"`) {
		t.Fatalf("an MCP client revoking: %d %s", code, body)
	}
}

// Self-approval is cerberus.approvals.allow_self_approval: on by default, a key holding approve
// approves the approval it asked for; off, the same key (over any surface) is refused 403, a
// deny is still allowed, and another principal holding approve approves.
func TestSelfApprovalOverHTTP(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	id := g.pending(t, requesterFor("approve-key"))
	if code, body := g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("self-approval by default: %d %s", code, body)
	}
	g.w.Broker.SetAllowSelfApproval(false)
	id = g.pending(t, requesterFor("approve-key"))
	for _, token := range []string{"approve-key", "approve-tok"} {
		code, body := g.send(t, token, "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
		wantCode(t, token+" approving its own request with self-approval off", code, body, http.StatusForbidden, "approver_refused")
		if !strings.Contains(body, "allow_self_approval") {
			t.Fatalf("the refusal does not name the setting: %s", body)
		}
	}
	if code, body := g.send(t, "owner", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("another principal approving: %d %s", code, body)
	}
	id = g.pending(t, requesterFor("approve-key"))
	if code, body := g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":false,"reason":"no"}`); code != http.StatusOK || !strings.Contains(body, `"status":"denied"`) {
		t.Fatalf("denying its own request: %d %s", code, body)
	}
}

// An owner operation (here a lockdown lift) is met directly by a key holding cerberus.approve.
// A key holding only admin asks (409 approval_pending), cannot decide it, and lifts once another
// principal holding approve approved it. With self-approval off the approve-holding key asks too
// and cannot decide its own request.
func TestOwnerOperationsByGrantOverHTTP(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	lock := func() {
		t.Helper()
		if code, body := g.send(t, "admin-key", "POST", "/api/brakes/lockdown", `{"reason":"drill"}`); code != http.StatusOK {
			t.Fatalf("engage: %d %s", code, body)
		}
	}
	lock()
	if code, body := g.send(t, "approve-key", "POST", "/api/brakes/lockdown/lift", `{}`); code != http.StatusOK || !strings.Contains(body, `"state":{}`) {
		t.Fatalf("an approve-holding key lifting directly: %d %s", code, body)
	}
	lifts := brakeRecordsOf(g.w, "lift_lockdown")
	if len(lifts) != 1 || lifts[0].Note != "LOCKDOWN lifted ("+gate.GrantProof("key:k_appr")+")" || lifts[0].Principal.Subject != "key:k_appr" {
		t.Fatalf("the direct lift: %+v", lifts)
	}

	lock()
	code, body := g.send(t, "admin-key", "POST", "/api/brakes/lockdown/lift", `{}`)
	wantCode(t, "an admin-only key lifting", code, body, http.StatusConflict, "approval_pending")
	id := approvalIDIn(t, body)
	code, body = g.send(t, "admin-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "an admin-only key deciding", code, body, http.StatusForbidden, "scope_required")
	if code, body = g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("another principal approving: %d %s", code, body)
	}
	if code, body = g.send(t, "admin-key", "POST", "/api/brakes/lockdown/lift", `{"approval_id":"`+id+`"}`); code != http.StatusOK || !strings.Contains(body, `"state":{}`) {
		t.Fatalf("the admin key's lift with the approval: %d %s", code, body)
	}

	g.w.Broker.SetAllowSelfApproval(false)
	lock()
	code, body = g.send(t, "approve-key", "POST", "/api/brakes/lockdown/lift", `{}`)
	wantCode(t, "an approve holder lifting with self-approval off", code, body, http.StatusConflict, "approval_pending")
	id = approvalIDIn(t, body)
	code, body = g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "the requester approving its own lift", code, body, http.StatusForbidden, "approver_refused")
	if code, body = g.send(t, "owner", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("the owner approving: %d %s", code, body)
	}
	if code, body = g.send(t, "approve-key", "POST", "/api/brakes/lockdown/lift", `{"approval_id":"`+id+`"}`); code != http.StatusOK {
		t.Fatalf("the lift with another's approval: %d %s", code, body)
	}
}

// cerberus.use, which Substrate's admin and member roles grant, grants what cerberus.operate
// grants: an admin-role or member-role user reaches an operate route, a guest-role user (read
// only) is refused by the guard. Neither use nor operate decides an approval.
func TestCerberusUseGrantsOperate(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	for _, token := range []string{"admin-user", "member-user"} {
		if code, body := g.send(t, token, "POST", "/api/resources/dev-box/stop", `{"acknowledged":true}`); code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Fatalf("%s operating: %d %s", token, code, body)
		}
	}
	code, body := g.send(t, "guest-user", "POST", "/api/resources/dev-box/stop", `{"acknowledged":true}`)
	if code != http.StatusForbidden || !strings.Contains(body, "scope_required") {
		t.Fatalf("a guest operating: %d %s", code, body)
	}
	id := g.pending(t, audit.Principal{Kind: "agent", Via: ViaAPI, Session: "key:x", Subject: "key:x"})
	if code, body = g.send(t, "admin-user", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusForbidden {
		t.Fatalf("an admin-role user deciding: %d %s", code, body)
	}
	if p := WithUseScopes(libauth.Principal{Scopes: []string{ScopeOperate, ScopeUse}}); len(p.Scopes) != 2 {
		t.Fatalf("operate added twice: %v", p.Scopes)
	}
}

// brakeRecordsOf are the brake_changed records of operation op.
func brakeRecordsOf(w *gatetest.World, op string) []audit.Record {
	var out []audit.Record
	for _, r := range w.Records(audit.KindBrakeChanged) {
		if r.Operation == op {
			out = append(out, r)
		}
	}
	return out
}

// approvalIDIn is the approval a 409 approval_pending body names.
func approvalIDIn(t *testing.T, body string) string {
	t.Helper()
	const marker = `"approval":{"id":"`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("no approval in %s", body)
	}
	rest := body[i+len(marker):]
	return rest[:strings.Index(rest, `"`)]
}

// A person and the keys they created are one identity: with self-approval off, an approval the
// owner's own key asked for is refused to the owner's console session, and one the owner asked
// for is refused to the owner's key and to a token minted from it (whose creator is read from
// the identity table). With approvers: 2 they do not make two approvers.
func TestAPersonAndTheirOwnKeyAreOneIdentityOverHTTP(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	if _, who := GatePrincipal(grantCallers["own-key"], true); who.Parent != "user:u1" || who.Subject != "key:k_own" {
		t.Fatalf("the own key's principal: %+v", who)
	}
	if _, who := GatePrincipal(grantCallers["approve-key"], true); who.Parent != "" {
		t.Fatalf("an offline key has a creator: %+v", who)
	}
	g.w.Broker.SetAllowSelfApproval(false)
	keyAsked := requesterFor("own-key")
	keyAsked.Parent = "user:u1"
	id := g.pending(t, keyAsked)
	code, body := g.send(t, "owner", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "the owner approving their own key's request", code, body, http.StatusForbidden, "approver_refused")
	id = g.pending(t, requesterFor("owner"))
	for _, token := range []string{"own-key", "own-token"} {
		code, body = g.send(t, token, "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
		wantCode(t, token+" approving the owner's request", code, body, http.StatusForbidden, "approver_refused")
	}
	if code, body = g.send(t, "approve-key", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("an offline key approving the owner's request: %d %s", code, body)
	}
	if a, _ := g.w.Broker.Get(id); a.Decision == nil || a.Decision.By.Parent != "" {
		t.Fatalf("decision %+v", a.Decision)
	}
}

// A key minted by a key is its creator's identity, never a new one (review of #139, B1): with
// self-approval off, neither the approve key's own minted key nor a key minted by the owner's key
// may approve a request of the identity at the top of its chain; another identity still may.
func TestAKeyMintedByAKeyIsItsCreatorOverHTTP(t *testing.T) {
	g := newGuardedAPI(t, gatetest.Options{})
	g.w.Broker.SetAllowSelfApproval(false)
	id := g.pending(t, requesterFor("approve-key"))
	code, body := g.send(t, "approve-kid", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "a key the approve key minted approving the approve key's request", code, body, http.StatusForbidden, "approver_refused")
	id = g.pending(t, requesterFor("owner"))
	code, body = g.send(t, "own-kid", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`)
	wantCode(t, "a key minted by the owner's key approving the owner's request", code, body, http.StatusForbidden, "approver_refused")
	if code, body = g.send(t, "approve-kid", "POST", "/api/approvals/"+id+"/decide", `{"approve":true}`); code != http.StatusOK {
		t.Fatalf("a key of another identity approving the owner's request: %d %s", code, body)
	}
	if a, _ := g.w.Broker.Get(id); a.Decision == nil || a.Decision.By.Parent != "key:k_appr" {
		t.Fatalf("the decision counts as %+v; want the approve key's identity", a.Decision)
	}
}
