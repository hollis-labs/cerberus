package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fakeCerberus(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestResolveCerberusPrecedenceAndFallback(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	exe := filepath.Join(root, "bin", "fleet-install")
	configured := filepath.Join(root, "configured", "cerberus")
	sibling := filepath.Join(filepath.Dir(exe), "cerberus")
	homeBin := filepath.Join(home, ".local", "bin", "cerberus")
	pathBin := filepath.Join(root, "path", "cerberus")
	for _, p := range []string{configured, sibling, homeBin, pathBin} {
		fakeCerberus(t, p)
	}
	t.Setenv("PATH", filepath.Dir(pathBin))
	for _, tc := range []struct{ name, config, want string }{
		{"configured", configured, configured},
		{"executable directory", "", sibling},
		{"home local bin", "", homeBin},
		{"PATH", "", pathBin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveCerberus(tc.config, exe, home)
			if err != nil || got != tc.want {
				t.Fatalf("got %q %v want %q", got, err, tc.want)
			}
		})
		if err := os.Remove(tc.want); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := resolveCerberus("", exe, home); err == nil {
		t.Fatal("accepted missing executable")
	}
}

func TestResolveCerberusInvalidConfiguredAndNonExecutableFallback(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "bin", "fleet-install")
	homeBin := filepath.Join(root, ".local", "bin", "cerberus")
	fakeCerberus(t, homeBin)
	sibling := filepath.Join(filepath.Dir(exe), "cerberus")
	fakeCerberus(t, sibling)
	if err := os.Chmod(sibling, 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	got, err := resolveCerberus("", exe, root)
	if err != nil || got != homeBin {
		t.Fatalf("got %s %v", got, err)
	}
	for _, bad := range []string{"cerberus", filepath.Join(root, "missing"), sibling, root} {
		if _, err := resolveCerberus(bad, exe, root); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	// Executable directory must also work with no home and no PATH.
	if err := os.Chmod(sibling, 0755); err != nil {
		t.Fatal(err)
	}
	got, err = resolveCerberus("", exe, "")
	if err != nil || got != sibling {
		t.Fatalf("got %s %v", got, err)
	}
}

func TestCerberusRestartExecutesResolverWithoutPATH(t *testing.T) {
	d, _, _ := newDeps(t)
	bin := filepath.Join(d.Home, ".local", "bin", "cerberus")
	marker := filepath.Join(d.Home, "called")
	fakeCerberus(t, bin)
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$HOME/called\"\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", d.Home)
	t.Setenv("PATH", "")
	t.Setenv("FLEET_INSTALL_CERBERUS", "")
	d.Run = execRunner{}
	pending, err := d.restartAll(context.Background(), []Restart{{Via: "cerberus", Resource: "fake-resource", Run: true}}, nil, false, false)
	if err != nil || pending {
		t.Fatalf("restart: %v pending=%v", err, pending)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "resource\nreload\nfake-resource\n--ack" {
		t.Fatalf("argv: %s", b)
	}
	// Configured executable is also exercised through the real runner.
	configured := filepath.Join(t.TempDir(), "cerberus")
	fakeCerberus(t, configured)
	t.Setenv("FLEET_INSTALL_CERBERUS", configured)
	out, err := (execRunner{}).Run(context.Background(), "cerberus", "resource", "list")
	if err != nil || out != "resource\nlist\n" {
		t.Fatalf("exec: %q %v", out, err)
	}
}
