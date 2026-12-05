package routes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/config"
)

func resource(id, host string, port int) config.ResourceDef {
	return config.ResourceDef{ID: id, Type: "process", Connector: "local", Route: &config.HTTPRoute{Host: host, Port: port, TailnetOnly: true}}
}
func setup(t *testing.T) (config.RoutesConfig, []config.ResourceDef) {
	t.Helper()
	d := t.TempDir()
	c := config.RoutesConfig{Caddyfile: filepath.Join(d, "Caddyfile"), Snippet: filepath.Join(d, "routes.caddy"), BackupDir: d, Domain: "example.test", Site: "*.example.test {", Guard: "tailnet_member", Validate: []string{"validate"}, Reload: []string{"reload"}}
	for p, b := range map[string]string{c.Snippet: "", c.Caddyfile: c.Site + "\n\timport " + c.Snippet + "\n}\n"} {
		if err := os.WriteFile(p, []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return c, []config.ResourceDef{resource("a", "a.example.test", 8001), resource("b", "b.example.test", 8002)}
}
func read(t *testing.T, p string) string {
	t.Helper()
	b, e := os.ReadFile(p) //nolint:gosec // test-owned temporary path
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func TestRender(t *testing.T) {
	c, rs := setup(t)
	b, e := Render(c, rs, nil)
	if e != nil {
		t.Fatal(e)
	}
	s := string(b)
	for _, want := range []string{"host a.example.test", "host b.example.test", "127.0.0.1:8001", "127.0.0.1:8002"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s: %s", want, s)
		}
	}
	if strings.Count(s, "import tailnet_member") != 2 {
		t.Fatal(s)
	}
	rs[0], rs[1] = rs[1], rs[0]
	again, _ := Render(c, rs, nil)
	if string(again) != s {
		t.Fatal("render not deterministic")
	}
}
func TestInvalidRoutes(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*config.ResourceDef)
	}{
		{"injection", func(r *config.ResourceDef) { r.Route.Host = "x.example.test\nrespond 200" }},
		{"wildcard", func(r *config.ResourceDef) { r.Route.Host = "*.example.test" }},
		{"uppercase", func(r *config.ResourceDef) { r.Route.Host = "A.example.test" }},
		{"port zero", func(r *config.ResourceDef) { r.Route.Port = 0 }},
		{"port high", func(r *config.ResourceDef) { r.Route.Port = 65536 }},
		{"unguarded", func(r *config.ResourceDef) { r.Route.TailnetOnly = false }},
		{"remote", func(r *config.ResourceDef) { r.Host = "remote" }},
		{"domain", func(r *config.ResourceDef) { r.Route.Host = "a.other.test" }},
		{"nested", func(r *config.ResourceDef) { r.Route.Host = "a.b.example.test" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rs := setup(t)
			tc.edit(&rs[0])
			if _, e := Render(c, rs, nil); e == nil {
				t.Fatal("accepted invalid route")
			}
		})
	}
	c, rs := setup(t)
	rs[1].Route.Host = rs[0].Route.Host
	if _, e := Render(c, rs, nil); e == nil {
		t.Fatal("duplicate accepted")
	}
}
func TestRemovalStaysRemovedAndDeclarationDeletion(t *testing.T) {
	c, rs := setup(t)
	m := Manager{Run: func(context.Context, []string) error { return nil }}
	ok := func() error { return nil }
	for _, op := range []struct {
		id     string
		remove bool
	}{{"a", false}, {"a", true}, {"b", false}} {
		if e := m.Reconcile(context.Background(), c, rs, op.id, op.remove, ok); e != nil {
			t.Fatal(e)
		}
	}
	b := read(t, c.Snippet)
	if strings.Contains(b, "host a.example.test") || !strings.Contains(b, "host b.example.test") {
		t.Fatal(b)
	}
	if e := m.Reconcile(context.Background(), c, rs, "a", false, ok); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(read(t, c.Snippet), "host a.example.test") {
		t.Fatal("reapply failed")
	}
	rs[0].Route = nil
	if e := m.Reconcile(context.Background(), c, rs, "a", false, ok); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(read(t, c.Snippet), "host a.example.test") {
		t.Fatal("deleted declaration retained")
	}
}
func TestRollback(t *testing.T) {
	for _, stage := range []string{"validate", "reload", "action", "canceled"} {
		t.Run(stage, func(t *testing.T) {
			c, rs := setup(t)
			old := read(t, c.Snippet)
			original := read(t, c.Caddyfile)
			calls := []string{}
			actionRan := false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := Manager{Run: func(ctx context.Context, args []string) error {
				calls = append(calls, args[0])
				if stage == "canceled" && len(calls) == 2 {
					cancel()
					return ctx.Err()
				}
				if args[0] == stage && len(calls) <= 2 {
					return errors.New("injected failure")
				}
				return ctx.Err()
			}}
			err := m.Reconcile(ctx, c, rs, "a", false, func() error {
				actionRan = true
				if stage == "action" {
					return errors.New("action failed")
				}
				return nil
			})
			if err == nil {
				t.Fatal("expected failure")
			}
			if read(t, c.Snippet) != old {
				t.Fatal("snippet not restored")
			}
			if read(t, c.Caddyfile) != original {
				t.Fatal("Caddyfile changed")
			}
			if (stage == "validate" || stage == "reload") && actionRan {
				t.Fatal("action ran after route failure")
			}
			want := 3
			if stage == "validate" {
				want = 1
			}
			if len(calls) != want {
				t.Fatalf("commands %v", calls)
			}
			backups, _ := filepath.Glob(filepath.Join(c.BackupDir, "*-cerberus-routes-*", "routes.caddy"))
			if len(backups) != 1 || read(t, backups[0]) != old {
				t.Fatal("missing backup")
			}
		})
	}
}
func TestConcurrentReconcileRefusesThenRetries(t *testing.T) {
	c, rs := setup(t)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	m := Manager{Run: func(_ context.Context, args []string) error {
		if args[0] == "validate" {
			close(started)
			<-release
		}
		return nil
	}}
	go func() { done <- m.Reconcile(context.Background(), c, rs, "a", true, func() error { return nil }) }()
	<-started
	other := Manager{Run: func(context.Context, []string) error { return nil }}
	err := other.Reconcile(context.Background(), c, rs, "b", true, func() error { return nil })
	close(release)
	if first := <-done; first != nil {
		t.Fatal(first)
	}
	if err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("second operation: %v", err)
	}
	if err = other.Reconcile(context.Background(), c, rs, "b", true, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, c.Snippet), "reverse_proxy") {
		t.Fatal("lost concurrent removal")
	}
}
func TestImportMustBeUniqueAndInSite(t *testing.T) {
	c, _ := setup(t)
	for _, body := range []string{c.Site + "\n}\n", c.Site + "\nimport " + c.Snippet + "\nimport " + c.Snippet + "\n}\n", c.Site + "\n}\nother.test {\nimport " + c.Snippet + "\n}\n"} {
		if e := os.WriteFile(c.Caddyfile, []byte(body), 0600); e != nil {
			t.Fatal(e)
		}
		if Check(c) == nil {
			t.Fatal("accepted missing/misplaced/duplicate import")
		}
	}
}

func TestStaleSnapshotAndRollbackFailureAreReported(t *testing.T) {
	c, rs := setup(t)
	m := Manager{Current: func() error { return errors.New("stale snapshot") }}
	if err := m.Reconcile(context.Background(), c, rs, "a", false, func() error { t.Fatal("action ran"); return nil }); err == nil {
		t.Fatal("stale snapshot accepted")
	}
	if read(t, c.Snippet) != "" {
		t.Fatal("stale snapshot wrote snippet")
	}
	calls := 0
	m = Manager{Run: func(context.Context, []string) error {
		calls++
		if calls > 1 {
			return errors.New("reload unavailable")
		}
		return nil
	}}
	err := m.Reconcile(context.Background(), c, rs, "a", false, func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "ROLLBACK FAILED") {
		t.Fatalf("rollback failure hidden: %v", err)
	}
	if read(t, c.Snippet) != "" {
		t.Fatal("file not restored after failed recovery reload")
	}
}
