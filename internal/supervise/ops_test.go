package supervise_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/eventexport"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/gitenv"
	"github.com/hollis-labs/cerberus/internal/opsref"
	"github.com/hollis-labs/cerberus/internal/opssink"
	"github.com/hollis-labs/cerberus/internal/settings"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// opsServer is a fake Ops MCP endpoint: it records each post as "kind|ops_id|workstream_id|task".
type opsServer struct {
	mu    sync.Mutex
	posts []string
}

func (o *opsServer) serve(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Params struct {
			Arguments opssink.Post `json:"arguments"`
		} `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	a := body.Params.Arguments
	o.mu.Lock()
	o.posts = append(o.posts, strings.Join([]string{a.Kind, a.OpsID, a.WorkstreamID, a.Task}, "|"))
	o.mu.Unlock()
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
}

func (o *opsServer) got() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.posts...)
}

// opsLane is a supervise-mode lane whose gate's sink posts deploy outcomes to a fake Ops, with
// the mapping given.
func opsLane(t *testing.T, mapping opsref.Mapping, resources ...config.ResourceDef) (*lane, *gatetest.World, *opssink.Sink, *opsServer) {
	t.Helper()
	fake := &opsServer{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(srv.Close)
	tok := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tok, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	zero := 0
	ops := opssink.New(opsref.Settings{Enabled: true, Endpoint: srv.URL, TokenFile: tok, Retries: &zero}, nil)
	world := gatetest.New(t, gatetest.Options{WrapSink: func(s audit.Sink) audit.Sink { return opssink.Wrap(s, ops) }})
	l := newLaneWith(t, "cerberus-substrate", func(o *supervise.Options) {
		o.Gate = world.Gate
		o.OpsMapping = func() opsref.Mapping { return mapping }
	}, resources...)
	return l, world, ops, fake
}

// A deploy carries the Ops identifiers on its intent and outcome (the caller's, completed from
// the mapping), the checkout's revision and its health, and posts exactly one outcome: the
// intent and the intermediate work post nothing. The same record is what deploy.state_changed
// carries.
func TestDeployRecordsOpsIdentifiersAndPostsOneOutcome(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte("build:\n\t@exit 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := gitenv.Command(context.Background(), dir, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("config", "user.email", "test@example.com")
	git("config", "user.name", "test")
	git("add", ".")
	git("commit", "-q", "-m", "init")

	res := config.ResourceDef{ID: "app", Type: "process", Project: "proj", Connector: "local", Config: map[string]any{
		"command": []any{"/bin/sleep", "300"}, "dir": dir, "build_strategy": map[string]any{"kind": "make_standard"},
		"health_check": map[string]any{"url": "http://127.0.0.1:9/healthz"}}}
	l, world, ops, fake := opsLane(t, opsref.Mapping{Projects: map[string]opsref.Entry{"proj": {OpsID: "mapped-ops"}}}, res)

	out, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: "deploy", ID: "app", Acknowledged: true, Refs: opsref.Refs{Task: "CW-7"}})
	if err != nil || out.Success {
		t.Fatalf("want a failed deploy, got %+v %v", out, err)
	}
	ops.Wait(context.Background())

	var outcome audit.Record
	for _, rec := range world.Records(audit.KindOutcome) {
		if rec.Operation == "deploy" {
			outcome = rec
		}
	}
	if outcome.OpsID != "mapped-ops" || outcome.Task != "CW-7" || outcome.Health != "http://127.0.0.1:9/healthz failed" || len(outcome.Revision) != 12 {
		t.Fatalf("outcome record: ops=%q task=%q health=%q revision=%q", outcome.OpsID, outcome.Task, outcome.Health, outcome.Revision)
	}
	// The intent carries them too, so a deploy that never finishes is still linked.
	for _, rec := range world.Records(audit.KindIntent) {
		if rec.Operation == "deploy" && (rec.OpsID != "mapped-ops" || rec.Task != "CW-7") {
			t.Errorf("intent without ids: %+v", rec)
		}
	}
	if got := fake.got(); len(got) != 1 || got[0] != "deploy_failed|mapped-ops||CW-7" {
		t.Fatalf("Ops posts: %v, want exactly one deploy_failed", got)
	}
	found := false
	for _, m := range eventexport.MapLifecycle(outcome) {
		p := string(m.Envelope.Payload)
		if m.Envelope.Kind == "deploy.state_changed" && strings.Contains(p, `"ops_id":"mapped-ops"`) && strings.Contains(p, `"task":"CW-7"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("the deploy event does not carry the identifiers")
	}
}

// Another verb records the identifiers and posts nothing: only a deploy outcome is posted.
func TestOtherVerbsRecordOpsIdentifiersAndPostNothing(t *testing.T) {
	l, world, ops, fake := opsLane(t, opsref.Mapping{Resources: map[string]opsref.Entry{"web-dev": {OpsID: "res-ops", WorkstreamID: "workstream:W"}}}, devSession("web-dev"))
	out, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: "stop", ID: "web-dev", Acknowledged: true, Refs: opsref.Refs{OpsID: "flag-ops"}})
	if err != nil || out == nil {
		t.Fatalf("stop: %+v %v", out, err)
	}
	ops.Wait(context.Background())
	recs := world.Records(audit.KindOutcome)
	if len(recs) == 0 {
		t.Fatal("no outcome")
	}
	if last := recs[len(recs)-1]; last.OpsID != "flag-ops" || last.WorkstreamID != "workstream:W" || last.Health != "" || last.Revision != "" {
		t.Fatalf("outcome: ops=%q workstream=%q health=%q revision=%q", last.OpsID, last.WorkstreamID, last.Health, last.Revision)
	}
	if got := fake.got(); len(got) != 0 {
		t.Fatalf("Ops posts for a stop: %v", got)
	}
}

// deploy record writes one outcome record, its identifiers completed from the mapping, which
// posts once and maps to one terminal deploy.state_changed. Bad input and observe mode are
// refused before anything is written.
func TestRecordDeploy(t *testing.T) {
	res := config.ResourceDef{ID: "tether-hub", Type: "process", Project: "tether", Connector: "local",
		Config: map[string]any{"command": []any{"/bin/true"}}}
	l, world, ops, fake := opsLane(t, opsref.Mapping{Projects: map[string]opsref.Entry{"tether": {OpsID: "tether-ops", WorkstreamID: "workstream:T"}}}, res)

	for _, bad := range []supervise.DeployRecord{{Outcome: "deployed"}, {Resource: "x", Outcome: "started"}} {
		if _, err := l.svc.RecordDeploy(context.Background(), bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	rec, err := l.svc.RecordDeploy(context.Background(), supervise.DeployRecord{
		Resource: " tether-hub ", Revision: "v1.2.3", Outcome: "rolled_back", Health: "http://x/healthz 200", Refs: opsref.Refs{Task: "CW-9"}})
	if err != nil {
		t.Fatal(err)
	}
	ops.Wait(context.Background())
	if rec.Operation != "deploy_record" || rec.DeployOutcome != "rolled_back" || rec.Revision != "v1.2.3" || rec.Target.Resource != "tether-hub" || rec.OperationID == "" {
		t.Fatalf("record: %+v", rec)
	}
	if rec.Task != "CW-9" || rec.OpsID != "tether-ops" || rec.WorkstreamID != "workstream:T" {
		t.Fatalf("identifiers: %+v", rec)
	}
	if n := len(world.Sink.Records()); n != 1 {
		t.Fatalf("%d audit records, want 1", n)
	}
	if got := fake.got(); len(got) != 1 || got[0] != "rolled_back|tether-ops|workstream:T|CW-9" {
		t.Fatalf("Ops posts: %v", got)
	}
	if ev := eventexport.MapLifecycle(rec); len(ev) != 1 || !strings.Contains(string(ev[0].Envelope.Payload), `"to":"rolled_back"`) {
		t.Fatalf("event: %+v", ev)
	}

	observe, err := supervise.New(supervise.Options{Mode: settings.ModeObserve, Resources: func() ([]config.ResourceDef, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observe.RecordDeploy(context.Background(), supervise.DeployRecord{Resource: "x", Outcome: "deployed"}); !supervise.IsObserveRefusal(err) {
		t.Fatalf("observe mode: %v", err)
	}
}
