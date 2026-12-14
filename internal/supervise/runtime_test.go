package supervise_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/libs/core/store/migrate"
	"gopkg.in/yaml.v3"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/brake"
	"github.com/hollis-labs/cerberus/internal/config"
	localconn "github.com/hollis-labs/cerberus/internal/connector/local"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	"github.com/hollis-labs/cerberus/internal/service"
	"github.com/hollis-labs/cerberus/internal/settings"
	"github.com/hollis-labs/cerberus/internal/storage"
	"github.com/hollis-labs/cerberus/internal/supervise"
	"github.com/hollis-labs/cerberus/internal/supervise/approvertest"
)

// systemctlFake is a user manager: `show` answers from a table, `restart` and `start` mark a
// unit running, `stop` marks it dead, and every command is recorded.
type systemctlFake struct {
	mu    sync.Mutex
	units map[string]string // unit -> "active/running"
	calls []string
}

func (f *systemctlFake) CombinedOutput(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, filepath.Base(name)+" "+strings.Join(args, " "))
	if filepath.Base(name) != "systemctl" || len(args) < 2 || args[0] != "--user" {
		return nil, nil
	}
	switch args[1] {
	case "show":
		state, ok := f.units[args[2]]
		if !ok {
			return []byte("Id=" + args[2] + "\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nUnitFileState=\nNeedDaemonReload=no\n"), nil
		}
		active, sub, _ := strings.Cut(state, "/")
		return []byte(fmt.Sprintf("Id=%s\nLoadState=loaded\nActiveState=%s\nSubState=%s\nUnitFileState=enabled\nNeedDaemonReload=no\nMainPID=4242\nNRestarts=0\n", args[2], active, sub)), nil
	case "restart", "start":
		f.units[args[2]] = "active/running"
	case "stop":
		f.units[args[2]] = "inactive/dead"
	}
	return nil, nil
}

// mutating are the recorded commands that change a unit.
func (f *systemctlFake) mutating() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		for _, verb := range []string{" restart ", " start ", " stop ", " enable ", " disable ", " daemon-reload", " kill "} {
			if strings.Contains(c+" ", verb) {
				out = append(out, c)
			}
		}
	}
	return out
}

type lane struct {
	home, data string
	cfg        *config.ConfigV2
	st         *store.Store
	manager    *systemctlFake
	digester   audit.Digester
	gate       *gatetest.World
	svc        *supervise.Service
}

func openStore(t *testing.T, path string) *store.Store {
	t.Helper()
	ctx := context.Background()
	cfg := store.Config{Driver: store.DriverSQLite, SQLite: store.SQLiteConfig{Path: path, CreateParentDir: true}}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fsys, root := storage.Migrations()
	if err := migrate.Ensure(ctx, cfg, st, migrate.Source{FS: fsys, Root: root}); err != nil {
		t.Fatal(err)
	}
	return st
}

// newLane is a supervise-mode lane over a scratch home and data dir, a fake user manager and
// a migrated class A store. Dev-session pid and lock files go to the data dir.
func newLane(t *testing.T, resources ...config.ResourceDef) *lane {
	t.Helper()
	return newLaneAs(t, "cerberus-substrate", resources...)
}

// newLaneAs is newLane for a process that runs as the resource self.
func newLaneAs(t *testing.T, self string, resources ...config.ResourceDef) *lane {
	t.Helper()
	return newLaneWith(t, self, nil, resources...)
}

// newLaneWith is newLaneAs with the lane's options adjusted by opt before the lane is built.
func newLaneWith(t *testing.T, self string, opt func(*supervise.Options), resources ...config.ResourceDef) *lane {
	t.Helper()
	base := t.TempDir()
	l := &lane{home: filepath.Join(base, "home"), data: filepath.Join(base, "data"), manager: &systemctlFake{units: map[string]string{}}}
	t.Setenv("HOME", l.home)
	for _, d := range []string{l.home, l.data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	service.SetStateRoot(l.data)
	t.Cleanup(func() { service.SetStateRoot("") })
	l.cfg = &config.ConfigV2{Resources: resources}
	l.st = openStore(t, filepath.Join(l.data, "cerberus.db"))
	var err error
	if l.digester, err = audit.OpenDigester(filepath.Join(l.data, "audit")); err != nil {
		t.Fatal(err)
	}
	l.gate = gatetest.New(t, gatetest.Options{})
	o := supervise.Options{
		Mode: settings.ModeSupervise, Home: l.home, StateDir: l.data, Runner: l.manager, SelfID: self,
		Config:   func() (*config.ConfigV2, error) { return l.cfg, nil },
		Store:    l.st,
		Digester: l.digester,
		Gate:     l.gate.Gate,
		Systemd: localconn.SystemdOptions{
			Runner:   l.manager,
			Env:      localconn.RenderEnv{Home: l.home, Path: l.home + "/.local/bin:/usr/local/bin:/usr/bin:/bin", Cerberus: l.home + "/.local/bin/cerberus"},
			LookPath: func(name string) (string, error) { return name, nil },
		},
	}
	if opt != nil {
		opt(&o)
	}
	l.svc, err = supervise.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *lane) do(t *testing.T, verb, id string) *supervise.OpResult {
	t.Helper()
	out, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: verb, ID: id, Acknowledged: true})
	if err != nil {
		t.Fatalf("%s %s: %v", verb, id, err)
	}
	return out
}

func devSession(id string) config.ResourceDef {
	return config.ResourceDef{ID: id, Type: "process", Project: "web", Connector: "local",
		Config: map[string]any{"mode": "dev_session", "command": []any{"/bin/sleep", "300"}}}
}

func paused(t *testing.T, l *lane, id string) bool {
	t.Helper()
	p, err := storage.Paused(context.Background(), l.st, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func pidOf(t *testing.T, l *lane, id string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(l.data, "pids", id+".pid")) //nolint:gosec // the test's own tree
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// A dev session under supervise mode: apply starts a real process and records its definition
// digest; stop pauses it in the class A store and ends the process; apply resumes; remove
// pauses and destroys. Its pid file is in the data dir, and the old tree's pids/ is untouched.
func TestSuperviseDevSessionLifecycle(t *testing.T) {
	l := newLane(t, devSession("web-dev"))
	oldPids := filepath.Join(l.home, ".cerberus", "pids")

	out := l.do(t, "apply", "web-dev")
	if !out.Success || out.ServiceID != "web-dev" {
		t.Fatalf("apply: %+v", out)
	}
	pid := pidOf(t, l, "web-dev")
	t.Cleanup(func() {
		if pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if !alive(pid) {
		t.Fatalf("apply started nothing (pid %d)", pid)
	}
	digest, ok, err := storage.Applied(context.Background(), l.st, "web-dev")
	if err != nil || !ok || digest != l.digester.Digest(l.cfg.Resources[0]) {
		t.Fatalf("applied digest = %q %v %v, want the keyed digest of the definition", digest, ok, err)
	}

	if out = l.do(t, "stop", "web-dev"); !out.Success || !strings.Contains(out.Message, "stopped successfully") {
		t.Fatalf("stop: %+v", out)
	}
	if !paused(t, l, "web-dev") {
		t.Fatal("stop did not record the pause")
	}
	deadline := time.Now().Add(5 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatal("stop left the process running")
	}

	if out = l.do(t, "apply", "web-dev"); !out.Success {
		t.Fatalf("apply after stop: %+v", out)
	}
	pid = pidOf(t, l, "web-dev")
	if paused(t, l, "web-dev") || !alive(pid) {
		t.Fatalf("apply did not resume (paused %v, pid %d)", paused(t, l, "web-dev"), pid)
	}

	if out = l.do(t, "remove", "web-dev"); !out.Success || !strings.Contains(out.Message, "removed successfully") {
		t.Fatalf("remove: %+v", out)
	}
	if !paused(t, l, "web-dev") {
		t.Fatal("remove did not record the pause")
	}
	if _, ok, err := storage.Applied(context.Background(), l.st, "web-dev"); err != nil || ok {
		t.Fatalf("remove left applied digest: ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(oldPids); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the old tree's pids/ was touched: %v", err)
	}
}

// Before the resource is looked up, a verb without an acknowledgment is refused with the old
// build's 409 acknowledgment_required, an unknown id included.
func TestSuperviseNeedsTheAcknowledgment(t *testing.T) {
	l := newLane(t, devSession("web-dev"))
	for _, verb := range supervise.Verbs {
		for _, id := range []string{"web-dev", "nope"} {
			out, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: verb, ID: id})
			var r *supervise.Refusal
			if out != nil || !errors.As(err, &r) || r.Status != 409 || r.Code != "acknowledgment_required" {
				t.Fatalf("%s %s without ack: %+v %v", verb, id, out, err)
			}
		}
	}
}

// After the gate, a failure is a result, not an error: the old build's 200 {success: false}.
func TestSuperviseFailuresAfterTheGateAreResults(t *testing.T) {
	l := newLane(t, devSession("web-dev"), config.ResourceDef{ID: "box", Type: "server", Connector: "ssh"},
		config.ResourceDef{ID: "a", Type: "process", Connector: "local", Config: map[string]any{"mode": "dev_session", "command": []any{"/bin/true"}, "port": 18080}},
		config.ResourceDef{ID: "b", Type: "process", Connector: "local", Config: map[string]any{"mode": "dev_session", "command": []any{"/bin/true"}, "port": 18080}},
	)
	for _, c := range []struct{ verb, id, want string }{
		{"apply", "nope", `resource "nope" not found`},
		{"remove", "nope", `resource "nope" not found`},
		{"reload", "box", `resource "box" is server/ssh; operation currently supports local process resources only`},
		{"apply", "a", "port 18080"},
		{"deploy", "b", "port 18080"},
	} {
		out := l.do(t, c.verb, c.id)
		if out.Success || out.ServiceID != c.id || !strings.Contains(out.Error, c.want) {
			t.Errorf("%s %s = %+v, want success false naming %q", c.verb, c.id, out, c.want)
		}
	}
}

// The self-guard: every verb on the resource this process runs as is refused as a result, and
// nothing reaches the user manager.
func TestSuperviseRefusesEveryVerbOnItself(t *testing.T) {
	self := config.ResourceDef{ID: "cerberus-substrate", Type: "process", Project: "cerberus", Connector: "local",
		Config: map[string]any{"mode": "os_service", "supervisor": "systemd_user", "command": []any{"/u/op/.local/bin/cerberus", "serve"}}}
	l := newLane(t, self)
	for _, verb := range supervise.Verbs {
		out := l.do(t, verb, "cerberus-substrate")
		if out.Success || !strings.Contains(out.Error, "the resource this Cerberus runs as") || !strings.Contains(out.Error, "fleet-install") {
			t.Errorf("%s on itself = %+v", verb, out)
		}
	}
	if m := l.manager.mutating(); len(m) != 0 {
		t.Fatalf("a refused verb reached the user manager: %v", m)
	}
}

// The old build's routing table against the real, gate-backed lane: each case is answered with
// the old build's code, for the owner's console session and for an API key. The lane runs as
// the resource itself (SelfID), so a case that passes the gate fails at the self-guard and
// nothing is started.
func TestGateRoutesWhatOldRoutesAway(t *testing.T) {
	approvertest.RunGate(t, func(t *testing.T, ctx context.Context, c approvertest.Case) approvertest.Answer {
		l := newLaneAs(t, "web", approvertest.Resource())
		l.gate.Engage(t, c.Brakes)
		out, err := l.svc.Mutate(ctx, c.Req)
		if err == nil && out.Plan == nil && (out.Success || !strings.Contains(out.Error, "the resource this Cerberus runs as")) {
			t.Fatalf("a case that passed the gate was not stopped by the self-guard: %+v", out)
		}
		return approvertest.Answer{Out: out, Err: err}
	})
}

// Through the lane, a braked request is refused before anything runs, and the refusal is
// recorded: an intent and a refused outcome coded lockdown.
func TestSuperviseRefusesBrakedRequestsBeforeRunning(t *testing.T) {
	l := newLane(t, devSession("web-dev"))
	l.gate.Engage(t, brake.State{Lockdown: &brake.Lockdown{ID: "lk"}})
	_, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: "apply", ID: "web-dev", Acknowledged: true})
	if status, code, _, _, ok := gate.HTTPError(err); !ok || status != 423 || code != gate.CodeLockdown {
		t.Fatalf("under a lockdown: %v", err)
	}
	if pidOf(t, l, "web-dev") != 0 {
		t.Fatal("a refused apply started the session")
	}
	outcomes := l.gate.Records(audit.KindOutcome)
	if len(l.gate.Records(audit.KindIntent)) != 1 || len(outcomes) != 1 || outcomes[0].OutcomeCode != string(gate.CodeLockdown) || outcomes[0].Decision != audit.DecisionRefused {
		t.Fatalf("records: %+v", l.gate.Sink.Records())
	}
}

// parityCase is a parity fixture with the fixed home /u/op moved to the lane's home.
func parityCase(t *testing.T, dir, home string) (config.ResourceDef, []byte, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "resource.yaml")) //nolint:gosec // test fixtures
	if err != nil {
		t.Fatal(err)
	}
	var r config.ResourceDef
	if err = yaml.Unmarshal([]byte(strings.ReplaceAll(string(raw), "/u/op", home)), &r); err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile(filepath.Join(dir, "unit.golden")) //nolint:gosec // test fixtures
	if err != nil {
		t.Fatal(err)
	}
	golden = bytes.ReplaceAll(golden, []byte("/u/op"), []byte(home))
	first, _, _ := strings.Cut(string(golden), "\n")
	return r, golden, strings.TrimPrefix(first, "# unit: ")
}

// Renderer parity through a real apply: with the old build's unit on disk and the unit
// running, apply leaves the file byte-identical and restarts nothing. An artifact-mode
// resource installs its artifact on the first apply; the second is the unchanged one.
func TestSuperviseApplyOnAnUnchangedUnitRestartsNothing(t *testing.T) {
	cases, err := filepath.Glob(filepath.Join("..", "connector", "local", "testdata", "parity", "*", "resource.yaml"))
	if err != nil || len(cases) == 0 {
		t.Fatalf("no parity fixtures: %v", err)
	}
	for _, p := range cases {
		dir := filepath.Dir(p)
		t.Run(filepath.Base(dir), func(t *testing.T) {
			l := newLane(t)
			res, golden, unitName := parityCase(t, dir, l.home)
			l.cfg.Resources = []config.ResourceDef{res}
			spec, err := localconn.SpecFromResourceConfig(res.Config)
			if err != nil {
				t.Fatal(err)
			}
			unitPath := filepath.Join(l.home, ".config", "systemd", "user", unitName)
			if err := os.MkdirAll(filepath.Dir(unitPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitPath, golden[bytes.IndexByte(golden, '\n')+1:], 0o600); err != nil {
				t.Fatal(err)
			}
			l.manager.units[unitName] = "active/running"
			if spec.RunFrom == localconn.ProcessRunFromArtifact {
				src, err := localconn.ResolveArtifactSourcePath(spec)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(src), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(src, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // a test artifact
					t.Fatal(err)
				}
				if out := l.do(t, "apply", res.ID); !out.Success {
					t.Fatalf("first apply: %+v", out)
				}
				l.manager.calls = nil
			}
			before, _ := os.ReadFile(unitPath) //nolint:gosec // the test's own tree
			out := l.do(t, "apply", res.ID)
			if !out.Success {
				t.Fatalf("apply: %+v", out)
			}
			after, _ := os.ReadFile(unitPath) //nolint:gosec // the test's own tree
			if !bytes.Equal(before, after) {
				t.Fatalf("apply rewrote the unit:\n--- before\n%s\n--- after\n%s", before, after)
			}
			if m := l.manager.mutating(); len(m) != 0 {
				t.Fatalf("apply on an unchanged unit ran %v", m)
			}
		})
	}
}

// The global install-after-build default is cerberus.build.install_after_build (Options), not the
// registry's assembled config; unset, it is the old build's true. The resource's own key and the
// caller's override still win over it. Each deploy builds with make; the install step leaves a
// marker in the checkout when it ran.
func TestDeployInstallAfterBuildDefault(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	no, yes := false, true
	for _, c := range []struct {
		name     string
		global   *bool
		resource *bool
		override *bool
		want     bool
	}{
		{name: "unset is true", want: true},
		{name: "setting false", global: &no, want: false},
		{name: "setting true", global: &yes, want: true},
		{name: "resource key over the setting", global: &no, resource: &yes, want: true},
		{name: "override over both", global: &yes, resource: &yes, override: &no, want: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			makefile := "build:\n\ttouch built\ninstall:\n\ttouch installed\n"
			if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(makefile), 0o600); err != nil {
				t.Fatal(err)
			}
			res := config.ResourceDef{ID: "app", Type: "process", Project: "web", Connector: "local",
				Config: map[string]any{"command": []any{"/bin/sleep", "300"}, "dir": dir, "build_strategy": map[string]any{"kind": "make_standard"}}}
			if c.resource != nil {
				res.Config["install_after_build"] = *c.resource
			}
			l := newLaneWith(t, "cerberus-substrate", func(o *supervise.Options) { o.InstallAfterBuild = c.global }, res)
			// The registry's config says the opposite; it is not the global default's source.
			opposite := !c.want
			l.cfg.Build = &config.BuildConfig{InstallAfterBuild: &opposite}
			if _, err := l.svc.Mutate(context.Background(), supervise.Request{Verb: "deploy", ID: "app", Acknowledged: true, InstallAfterBuildOverride: c.override}); err != nil {
				t.Fatalf("deploy: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "built")); err != nil {
				t.Fatalf("the build did not run: %v", err)
			}
			_, err := os.Stat(filepath.Join(dir, "installed"))
			if got := err == nil; got != c.want {
				t.Fatalf("install ran: %v, want %v", got, c.want)
			}
		})
	}
}

// cerberus.unit_path (serve sets Systemd.Env.Path from it): the PATH written into a unit whose
// resource sets none is the key's, not this process's. With the process PATH $NEW's directory
// first and the key set to the old daemon's PATH, an apply over the old build's unit rewrites
// nothing; unset, the process PATH reaches the unit and the apply rewrites and restarts it.
func TestUnitPathKeyKeepsUnitsWhateverTheProcessPath(t *testing.T) {
	dir := filepath.Join("..", "connector", "local", "testdata", "parity", "workspace")
	for _, c := range []struct {
		name    string
		key     bool
		rewrite bool
	}{{"key set", true, false}, {"key unset", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			var oldPath string
			l := newLaneWith(t, "cerberus-substrate", func(o *supervise.Options) {
				oldPath = o.Systemd.Env.Home + "/.local/bin:/usr/local/bin:/usr/bin:/bin"
				o.Systemd.Env.Path = ""
				if c.key {
					o.Systemd.Env.Path = oldPath
				}
			})
			t.Setenv("PATH", l.home+"/.local/libexec/cerberus-substrate:"+oldPath)
			res, golden, unitName := parityCase(t, dir, l.home)
			l.cfg.Resources = []config.ResourceDef{res}
			unitFile := filepath.Join(l.home, ".config", "systemd", "user", unitName)
			if err := os.MkdirAll(filepath.Dir(unitFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitFile, golden[bytes.IndexByte(golden, '\n')+1:], 0o600); err != nil {
				t.Fatal(err)
			}
			l.manager.units[unitName] = "active/running"
			if out := l.do(t, "apply", res.ID); !out.Success {
				t.Fatalf("apply: %+v", out)
			}
			after, _ := os.ReadFile(unitFile) //nolint:gosec // the test's own tree
			rewritten := !bytes.Equal(after, golden[bytes.IndexByte(golden, '\n')+1:])
			if rewritten != c.rewrite || (len(l.manager.mutating()) != 0) != c.rewrite {
				t.Fatalf("rewritten %v, ran %v; want rewrite %v:\n%s", rewritten, l.manager.mutating(), c.rewrite, after)
			}
		})
	}
}

// operator_stopped (old's pause mark) comes from where the pause lives: in supervise mode the class
// A store's pause state, never old's marker files; in observe mode old's marks in the adopted
// root (the per-resource one or the global one), read without writing.
func TestOperatorStoppedReadsThePauseWhereItLives(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "adopted")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "paused.marked"), []byte("paused\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := newLaneWith(t, "cerberus-substrate", func(o *supervise.Options) { o.AdoptRoot = root })
	if err := storage.SetPaused(ctx, l.st, "stored", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !l.svc.OperatorStopped(ctx, "stored") || l.svc.OperatorStopped(ctx, "marked") {
		t.Fatal("supervise mode: the pause is the store's, not old's marks")
	}

	observe, err := supervise.New(supervise.Options{Mode: settings.ModeObserve, AdoptRoot: root,
		Resources: func() ([]config.ResourceDef, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if !observe.OperatorStopped(ctx, "marked") || observe.OperatorStopped(ctx, "stored") || observe.OperatorStopped(ctx, "other") {
		t.Fatal("observe mode: the pause is old's marks in the adopted root")
	}
	if err := os.WriteFile(filepath.Join(root, "paused"), []byte("paused\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !observe.OperatorStopped(ctx, "other") {
		t.Fatal("observe mode: the global mark pauses every resource")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 2 {
		t.Fatalf("the read wrote into the adopted root: %v", entries)
	}
}

func TestRoutesApplyRemoveUseSharedGatedRuntime(t *testing.T) {
	r := config.ResourceDef{ID: "routed", Type: "process", Project: "web", Connector: "local", Route: &config.HTTPRoute{Host: "demo.example.test", Port: 8080, TailnetOnly: true}, Config: map[string]any{"mode": "os_service", "supervisor": "systemd_user", "command": []any{"/bin/true"}}}
	l := newLane(t, r)
	d := t.TempDir()
	snippet := filepath.Join(d, "routes.caddy")
	cf := filepath.Join(d, "Caddyfile")
	for p, b := range map[string]string{snippet: "", cf: "*.example.test {\nimport " + snippet + "\n}\n"} {
		if err := os.WriteFile(p, []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	l.cfg.Routes = &config.RoutesConfig{Caddyfile: cf, Snippet: snippet, BackupDir: d, Site: "*.example.test {", Domain: "example.test", Guard: "tailnet_member", Validate: []string{"/usr/bin/true"}, Reload: []string{"/usr/bin/true"}}
	_, err := l.svc.Mutate(context.Background(), supervise.Request{ID: r.ID, Verb: "apply"})
	if err == nil {
		t.Fatal("unacknowledged route mutation accepted")
	}
	b, _ := os.ReadFile(snippet) //nolint:gosec // test-owned temporary path
	if len(b) != 0 {
		t.Fatal("ungated route write")
	}
	for _, verb := range []string{"apply", "remove"} {
		out := l.do(t, verb, r.ID)
		if !out.Success {
			t.Fatalf("%s: %+v", verb, out)
		}
		b, err = os.ReadFile(snippet) //nolint:gosec // test-owned temporary path
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "host demo.example.test") != (verb == "apply") {
			t.Fatalf("%s snippet: %s", verb, b)
		}
	}
}

func TestRouteFailureDoesNotApplyWorkload(t *testing.T) {
	r := devSession("routed")
	r.Route = &config.HTTPRoute{Host: "demo.example.test", Port: 8080, TailnetOnly: true}
	l := newLane(t, r)
	out := l.do(t, "apply", r.ID)
	if out.Success || !strings.Contains(out.Error, "operator routes configuration is missing") {
		t.Fatalf("%+v", out)
	}
	if pidOf(t, l, r.ID) != 0 {
		t.Fatal("workload started without route configuration")
	}
}

func TestSuperviseReloadRefusesStoppedAndPreservesPause(t *testing.T) {
	osSvc := config.ResourceDef{
		ID: "held-svc", Type: "process", Project: "ops", Connector: "local",
		Config: map[string]any{
			"mode": "os_service", "supervisor": "systemd_user", "auto_start": false,
			"command": []any{"/bin/true"},
		},
	}
	dev := devSession("held-dev")
	l := newLane(t, osSvc, dev)

	// Install, then stop the systemd service.
	if out := l.do(t, "apply", "held-svc"); !out.Success {
		t.Fatalf("apply held-svc: %+v", out)
	}
	if out := l.do(t, "stop", "held-svc"); !out.Success {
		t.Fatalf("stop held-svc: %+v", out)
	}
	l.manager.mu.Lock()
	l.manager.calls = nil
	l.manager.mu.Unlock()
	if out := l.do(t, "reload", "held-svc"); out.Success || !strings.Contains(out.Error, "reload only restarts a running service") {
		t.Fatalf("reload stopped os_service = %+v, want refusal", out)
	}
	if m := l.manager.mutating(); len(m) != 0 {
		t.Fatalf("reload of stopped os_service mutated systemd: %v", m)
	}

	// Start, then stop (pause) the dev session; reload must refuse and leave it paused.
	if out := l.do(t, "apply", "held-dev"); !out.Success {
		t.Fatalf("apply held-dev: %+v", out)
	}
	if out := l.do(t, "stop", "held-dev"); !out.Success {
		t.Fatalf("stop held-dev: %+v", out)
	}
	if !paused(t, l, "held-dev") {
		t.Fatal("stop did not pause held-dev")
	}
	if out := l.do(t, "reload", "held-dev"); out.Success || !strings.Contains(out.Error, "reload only restarts a running resource") {
		t.Fatalf("reload stopped dev_session = %+v, want refusal", out)
	}
	if !paused(t, l, "held-dev") {
		t.Fatal("refused reload cleared pause_state on held-dev")
	}
}

func TestSupervisePortConflictAllowsStoppedAutoStartFalsePeer(t *testing.T) {
	oldSvc := config.ResourceDef{
		ID: "old-svc", Type: "process", Project: "media", Connector: "local",
		Config: map[string]any{
			"mode": "os_service", "supervisor": "systemd_user", "auto_start": false,
			"command": []any{"/bin/true"}, "port": 18111,
		},
	}
	newSvc := config.ResourceDef{
		ID: "new-svc", Type: "process", Project: "media", Connector: "local",
		Config: map[string]any{
			"mode": "os_service", "supervisor": "systemd_user", "auto_start": true,
			"command": []any{"/bin/true"}, "port": 18111,
		},
	}
	l := newLane(t, oldSvc, newSvc)

	// Starting old-svc (auto_start: false) while new-svc (auto_start: true) is stopped is refused.
	if out := l.do(t, "apply", "old-svc"); out.Success || !strings.Contains(out.Error, "port 18111") {
		t.Fatalf("apply old-svc against auto_start:true peer = %+v, want port conflict", out)
	}

	// Simulate old-svc already running: new-svc must be refused until old-svc stops.
	l.manager.mu.Lock()
	l.manager.units["com.hollis-labs.cerberus.media.old-svc.service"] = "active/running"
	l.manager.mu.Unlock()
	if out := l.do(t, "apply", "new-svc"); out.Success || !strings.Contains(out.Error, "port 18111") {
		t.Fatalf("apply new-svc while old-svc is running = %+v, want port conflict", out)
	}

	// Stop old-svc: now old-svc is stopped and auto_start: false, so new-svc can activate cleanly.
	if out := l.do(t, "stop", "old-svc"); !out.Success {
		t.Fatalf("stop old-svc: %+v", out)
	}
	if out := l.do(t, "apply", "new-svc"); !out.Success {
		t.Fatalf("apply new-svc after old-svc stopped = %+v, want success", out)
	}
	// Remove new-svc: applied digest must be cleared.
	if out := l.do(t, "remove", "new-svc"); !out.Success {
		t.Fatalf("remove new-svc: %+v", out)
	}
	if _, ok, err := storage.Applied(context.Background(), l.st, "new-svc"); err != nil || ok {
		t.Fatalf("remove left applied digest for os_service: ok=%v err=%v", ok, err)
	}
}
