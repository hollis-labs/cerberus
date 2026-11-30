package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The deploy descriptors carry <OLD_DAEMON_PATH> in env PATH until the runbook fills the
// registered copy (C1, F3): register refuses them while it is left, and takes them filled.
// Resolving does not apply the check, so a registered config with such an entry still resolves.
func TestRegisterRefusesAnUnfilledPathPlaceholder(t *testing.T) {
	for _, name := range []string{"cerberus-substrate.cerberus.yaml", "cerberus-daemon.cerberus.yaml"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", name)) //nolint:gosec // the repository's own file
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // the test's own temp dir
				t.Fatal(err)
			}
			reg := newRegistry(t)
			if _, err := reg.Register(path); err == nil || !strings.Contains(err.Error(), "<OLD_DAEMON_PATH>") || !strings.Contains(err.Error(), "env.PATH") {
				t.Fatalf("register with the placeholder: %v", err)
			}
			if entries, _ := reg.List(); len(entries) != 0 {
				t.Fatalf("a refused register wrote the index: %+v", entries)
			}
			filled := strings.ReplaceAll(string(raw), "<OLD_DAEMON_PATH>", "/usr/local/bin:/usr/bin:/bin")
			if err := os.WriteFile(path, []byte(filled), 0o600); err != nil { //nolint:gosec // the test's own temp dir
				t.Fatal(err)
			}
			if _, err := reg.Register(path); err != nil {
				t.Fatalf("register filled: %v", err)
			}
		})
	}
}

func TestEnvPathProblems(t *testing.T) {
	for path, bad := range map[string]bool{
		"/usr/bin:/bin":                false,
		"~/.local/bin:/usr/bin":        false,
		"~":                            false,
		"/usr/bin::/bin":               true,
		"/usr/bin:bin":                 true,
		"/usr/bin:~/go/bin":            true,
		"<OLD_DAEMON_PATH>":            true,
		"~/x:/opt/<OLD_DAEMON_PATH>/y": true,
	} {
		yaml := projectConfigYAML("demo") + "    config:\n      env:\n        PATH: \"" + path + "\"\n"
		f := filepath.Join(t.TempDir(), "demo"+FileSuffix)
		if err := os.WriteFile(f, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := LoadProjectConfig(f)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(EnvPathProblems(p)) > 0; got != bad {
			t.Errorf("PATH %q: problem %v, want %v", path, got, bad)
		}
	}
}
