package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/libs/core/store/migrate"
	libauth "github.com/hollis-labs/libs/security/auth"
	"github.com/spf13/cobra"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/policy"
	"github.com/hollis-labs/cerberus/internal/service"
	"github.com/hollis-labs/cerberus/internal/settings"
	"github.com/hollis-labs/cerberus/internal/storage"
	"github.com/hollis-labs/cerberus/internal/supervise"
	"github.com/hollis-labs/cerberus/internal/target"
)

// approvingPDP asks for an approval of every call, or denies every call.
type approvingPDP struct{ decision policy.Decision }

func (approvingPDP) GlobalPosture() string { return policy.PostureSecure }

func (c approvingPDP) Authorize(policy.Request) policy.Result {
	return policy.Result{Decision: c.decision, WouldBlock: true, Snapshot: "test",
		Matched: []policy.Match{{Rule: "test.rule", Decision: c.decision, Reason: "because the test says so"}}}
}

type enforceEverything struct{}

func (enforceEverything) Enforced(policy.Request) bool { return true }

// approveKey is an API key holding cerberus.approve beside the CLI key's scopes.
var approveKey = libauth.Principal{Verified: true, ID: "key:k_appr", Kind: libauth.KindService, TokenID: "k_appr",
	Scopes: []string{api.ScopeRead, api.ScopeOperate, api.ScopeAdmin, api.ScopeApprove}}

// breakGlassServer is the API over a real gate deciding decision for every call and a real
// supervise-mode lane over a dev-session resource "web", served to the CLI as *as.
func breakGlassServer(t *testing.T, decision policy.Decision) *brakeServer {
	t.Helper()
	s := &brakeServer{as: &libauth.Principal{}, w: gatetest.New(t, gatetest.Options{Policy: approvingPDP{decision}, Enforcement: enforceEverything{}})}
	*s.as = approveKey
	web := config.ResourceDef{ID: "web", Type: "process", Project: "shop", Connector: "local",
		Env: target.EnvDev, Owner: target.OwnerSelf, Admin: target.Admin{Default: target.AdminSelf},
		Config: map[string]any{"mode": "dev_session", "command": []any{"/bin/sleep", "300"}}}
	resources := []config.ResourceDef{web}
	base := t.TempDir()
	ctx := context.Background()
	cfg := store.Config{Driver: store.DriverSQLite, SQLite: store.SQLiteConfig{Path: filepath.Join(base, "cerberus.db"), CreateParentDir: true}}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fsys, root := storage.Migrations()
	if err = migrate.Ensure(ctx, cfg, st, migrate.Source{FS: fsys, Root: root}); err != nil {
		t.Fatal(err)
	}
	key, err := audit.OpenDigester(filepath.Join(base, "audit"))
	if err != nil {
		t.Fatal(err)
	}
	service.SetStateRoot(base)
	t.Cleanup(func() { service.SetStateRoot("") })
	lane, err := supervise.New(supervise.Options{Mode: settings.ModeSupervise, Home: base, StateDir: base, Store: st, Digester: key, Gate: s.w.Gate,
		Config: func() (*config.ConfigV2, error) { return &config.ConfigV2{Resources: resources}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	a, err := api.New(api.Options{Resources: func() ([]config.ResourceDef, error) { return resources, nil }, Home: t.TempDir(), Gate: s.w.Gate, Mutator: lane})
	if err != nil {
		t.Fatal(err)
	}
	mux := a.Mux()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(w, r.WithContext(libauth.WithPrincipal(r.Context(), *s.as)))
	}))
	t.Cleanup(srv.Close)
	s.c = &apiClient{base: srv.URL + "/api", key: "test", keyFile: "/keys/cli.key", http: srv.Client()}
	return s
}

func (s *brakeServer) breakGlassCmds() []*cobra.Command {
	client := func() (*apiClient, error) { return s.c, nil }
	r := &cobra.Command{Use: "resource"}
	r.AddCommand(resourceMutationCommands(client)...)
	r.AddCommand(resourceReadCommands(client, nil)...)
	return []*cobra.Command{r, approvalsCommand(client)}
}

func onTerminal(t *testing.T, terminal bool) {
	t.Helper()
	prev := breakGlassIsTerminal
	breakGlassIsTerminal = func() bool { return terminal }
	t.Cleanup(func() { breakGlassIsTerminal = prev })
}

// `resource stop --break-glass --reason` with a key holding cerberus.approve, end to end over the
// real gate and lane: off a terminal it breaks glass on the target the plan names (shown on
// stderr) and the stop runs; `approvals show` lists its follow-up as open, and `approvals
// ack-break-glass` closes it. On a terminal the target is typed, and a wrong one sends nothing.
func TestResourceBreakGlassAtTheCLI(t *testing.T) {
	s := breakGlassServer(t, policy.Approve)
	onTerminal(t, false)
	out, errOut, err := runCLI(t, s.breakGlassCmds(), "", "resource", "stop", "web", "--ack", "--break-glass", "--reason", "the incident needs it now")
	if err != nil || !strings.Contains(out, `resource "web" stopped`) || !strings.Contains(errOut, "BREAK GLASS") || !strings.Contains(errOut, "breaking glass on web, as the plan names it") {
		t.Fatalf("break glass: %v\n%s\n%s", err, out, errOut)
	}
	open := s.w.Broker.UnackedBreakGlass()
	if len(open) != 1 || open[0].BreakGlass.Typed != "web" || open[0].BreakGlass.Reason != "the incident needs it now" || open[0].Principal.Subject != "key:k_appr" {
		t.Fatalf("follow-ups %+v", open)
	}
	id := open[0].ID
	if out, _, err = runCLI(t, s.breakGlassCmds(), "", "approvals", "show", id); err != nil || !strings.Contains(out, "BREAK GLASS:") ||
		!strings.Contains(out, "Follow-up:    open") || !strings.Contains(out, "cerberus approvals ack-break-glass "+id) {
		t.Fatalf("approvals show: %v\n%s", err, out)
	}
	if out, _, err = runCLI(t, s.breakGlassCmds(), "", "approvals", "ack-break-glass", id, "--note", "reviewed"); err != nil || !strings.Contains(out, "Acknowledged the break glass "+id) {
		t.Fatalf("ack: %v %s", err, out)
	}
	if len(s.w.Broker.UnackedBreakGlass()) != 0 {
		t.Fatal("the follow-up is still open")
	}

	onTerminal(t, true)
	n := len(s.w.Broker.List())
	if _, errOut, err = runCLI(t, s.breakGlassCmds(), "nope\n", "resource", "stop", "web", "--ack", "--break-glass", "--reason", "why"); err == nil ||
		!strings.Contains(err.Error(), "did not match the target") || !strings.Contains(errOut, "Type the target (web) to BREAK GLASS") || len(s.w.Broker.List()) != n {
		t.Fatalf("a wrong target typed: %v\n%s", err, errOut)
	}
	if _, _, err = runCLI(t, s.breakGlassCmds(), "web\n", "resource", "stop", "web", "--ack", "--break-glass", "--reason", "why"); err != nil || len(s.w.Broker.UnackedBreakGlass()) != 1 {
		t.Fatalf("the target typed: %v", err)
	}
}

// Break glass needs --reason (nothing is sent without one); a key without cerberus.approve is
// refused naming the scope, and nothing runs; a deny is not passed.
func TestResourceBreakGlassRefusalsAtTheCLI(t *testing.T) {
	onTerminal(t, false)
	s := breakGlassServer(t, policy.Approve)
	if _, _, err := runCLI(t, s.breakGlassCmds(), "", "resource", "stop", "web", "--ack", "--break-glass"); err == nil || !strings.Contains(err.Error(), "needs --reason") || len(s.w.Records(audit.KindIntent)) != 0 {
		t.Fatalf("no reason: %v", err)
	}
	*s.as = cliKey
	if _, _, err := runCLI(t, s.breakGlassCmds(), "", "resource", "stop", "web", "--ack", "--break-glass", "--reason", "why"); err == nil ||
		!strings.Contains(err.Error(), "break glass needs "+api.ScopeApprove) || len(s.w.Broker.UnackedBreakGlass()) != 0 {
		t.Fatalf("a key without approve: %v", err)
	}
	// Under a deny the plan the CLI asks for first is refused too, so nothing is sent to break
	// glass (the API's own test sends the break-glass route past that: "never a deny").
	denied := breakGlassServer(t, policy.Deny)
	if _, _, err := runCLI(t, denied.breakGlassCmds(), "", "resource", "stop", "web", "--ack", "--break-glass", "--reason", "why"); err == nil || !strings.Contains(err.Error(), "policy_denied") {
		t.Fatalf("a deny: %v", err)
	}
	for _, w := range []*gatetest.World{s.w, denied.w} {
		for _, r := range w.Records(audit.KindOutcome) {
			if r.Operation == "stop" && r.OutcomeCode == audit.OutcomeOK && !r.DryRun {
				t.Fatalf("a refused break glass ran: %+v", r)
			}
		}
	}
}

// With self-approval off the CLI's break glass is pending (out of band); once another principal
// approved it, the same command with --approval runs it.
func TestResourceBreakGlassWithSelfApprovalOffAtTheCLI(t *testing.T) {
	onTerminal(t, false)
	s := breakGlassServer(t, policy.Approve)
	s.w.Broker.SetAllowSelfApproval(false)
	stop := []string{"resource", "stop", "web", "--ack", "--break-glass", "--reason", "why"}
	_, _, err := runCLI(t, s.breakGlassCmds(), "", stop...)
	if err == nil || !strings.Contains(err.Error(), "BREAK GLASS on web") || !strings.Contains(err.Error(), "--approval") {
		t.Fatalf("pending: %v", err)
	}
	id := s.onlyApproval(t)
	if _, _, err = runCLI(t, s.breakGlassCmds(), "", "approvals", "approve", id); err == nil {
		t.Fatal("the requester approved its own break glass with self-approval off")
	}
	*s.as = theOwner
	if _, _, err = runCLI(t, s.breakGlassCmds(), "", "approvals", "approve", id); err != nil {
		t.Fatalf("another principal approving: %v", err)
	}
	*s.as = approveKey
	if out, _, err := runCLI(t, s.breakGlassCmds(), "", append(stop, "--approval", id)...); err != nil || !strings.Contains(out, `resource "web" stopped`) {
		t.Fatalf("the approved break glass: %v %q", err, out)
	}
	if open := s.w.Broker.UnackedBreakGlass(); len(open) != 1 || open[0].ID != id {
		t.Fatalf("follow-ups %+v", open)
	}
}

// connectors exec and pipeline run send --break-glass to their break-glass routes, after asking
// for the plan of the same call, with break_glass {reason, typed}; ensure-fresh sends it to the
// verb it chose.
func TestBreakGlassRoutesAtTheCLI(t *testing.T) {
	onTerminal(t, false)
	plan := `{"plan_hash":"sha256:p","plan":{"connector":"x","operation":"y","effect":"exec","target":{"kind":"k","resource":"box"}}}`
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(data))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/connectors":
			_, _ = io.WriteString(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/plan"):
			_, _ = io.WriteString(w, plan)
		case r.URL.Path == "/api/pipelines/ship":
			_, _ = io.WriteString(w, `{"definition":{"id":"ship","name":"Ship"}}`)
		case r.URL.Path == "/api/resources/web/status":
			_, _ = io.WriteString(w, `{"recommended_action":"apply"}`)
		case strings.Contains(string(data), `"plan":true`) && strings.HasPrefix(r.URL.Path, "/api/pipelines/"):
			_, _ = io.WriteString(w, `{"success":true,"plan":`+plan+`}`)
		case strings.Contains(string(data), `"plan":true`):
			_, _ = io.WriteString(w, `{"success":true,"plan":`+plan+`}`)
		case strings.HasPrefix(r.URL.Path, "/api/pipelines/"):
			_, _ = io.WriteString(w, `{"success":true,"raw":"eyJzdGF0dXMiOiJydW5uaW5nIn0="}`)
		case strings.HasPrefix(r.URL.Path, "/api/resources/"):
			_, _ = io.WriteString(w, `{"success":true}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(srv.Close)
	c := &apiClient{base: srv.URL + "/api", key: "k", keyFile: "/keys/cli.key", http: srv.Client()}
	client := func() (*apiClient, error) { return c, nil }
	// Fresh commands for each run: cobra keeps a flag's value between runs of one tree.
	cmds := func() []*cobra.Command {
		resource := &cobra.Command{Use: "resource"}
		resource.AddCommand(resourceReadCommands(client, nil)...)
		connectors := &cobra.Command{Use: "connectors"}
		connectors.AddCommand(connectorExecCommands(client)...)
		return []*cobra.Command{connectors, pipelineCommand(client), resource}
	}
	last := func() string { return sent[len(sent)-1] }

	if _, _, err := runCLI(t, cmds(), "", "connectors", "exec", "x", "y", "--ack", "--break-glass", "--reason", "outage"); err != nil ||
		!strings.HasPrefix(last(), "POST /api/connectors/x/operations/y/break-glass ") || !strings.Contains(last(), `"break_glass":{"reason":"outage","typed":"box"}`) ||
		!strings.HasPrefix(sent[len(sent)-2], "POST /api/connectors/x/operations/y/plan ") {
		t.Fatalf("connectors exec: %v %q", err, sent)
	}
	if _, _, err := runCLI(t, cmds(), "", "pipeline", "run", "ship", "--ack", "--break-glass", "--reason", "release"); err != nil ||
		!strings.HasPrefix(last(), "POST /api/pipelines/ship/run/break-glass ") || !strings.Contains(last(), `"break_glass":{"reason":"release","typed":"box"}`) {
		t.Fatalf("pipeline run: %v %q", err, sent)
	}
	if _, _, err := runCLI(t, cmds(), "", "resource", "ensure-fresh", "web", "--ack", "--break-glass", "--reason", "drift"); err != nil ||
		!strings.HasPrefix(last(), "POST /api/resources/web/apply/break-glass ") || !strings.Contains(last(), `"break_glass":{"reason":"drift","typed":"box"}`) {
		t.Fatalf("ensure-fresh: %v %q", err, sent)
	}
	n := len(sent)
	if _, _, err := runCLI(t, cmds(), "", "pipeline", "run", "ship", "--ack", "--break-glass"); err == nil || !strings.Contains(err.Error(), "needs --reason") || len(sent) != n {
		t.Fatalf("pipeline run without a reason: %v", err)
	}
}
