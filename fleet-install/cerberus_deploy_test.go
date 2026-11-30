package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Substrate port's deploy.yaml at the root of this repository (cutover runbook, C1 and F3)
// parses and validates with this tool's own parser, and both its targets are complete. The tool
// stays generic: this test only reads that descriptor.
func TestCerberusSubstrateDeployYAML(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "deploy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseSpec(b)
	if err != nil {
		t.Fatal(err)
	}
	if s.App != "cerberus-substrate" || s.Repo != "hollis-labs/cerberus" {
		t.Fatalf("app %q repo %q", s.App, s.Repo)
	}
	if _, err := SelectTarget(s, "", "any-host", "linux", "amd64"); err == nil {
		t.Fatal("a target matched by host: the public descriptor names no host, so --target must choose")
	}
	shadow, err := SelectTarget(s, "linux-shadow", "", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := SelectTarget(s, "linux-canonical", "", "linux", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	const link = "~/.local/libexec/cerberus-substrate/cerberus"
	for _, tg := range []*Target{shadow, canonical} {
		if len(tg.Hosts) != 0 || tg.Binary != "cerberus" || len(tg.Symlinks) != 1 || tg.Symlinks[0].Path != link {
			t.Errorf("%s: hosts %v binary %q links %v", tg.ID, tg.Hosts, tg.Binary, tg.Symlinks)
		}
		if len(tg.Health) != 1 || tg.Health[0].URL != "http://127.0.0.1:4786/healthz" {
			t.Errorf("%s: health %v", tg.ID, tg.Health)
		}
	}
	if shadow.InstallRoot != canonical.InstallRoot {
		t.Errorf("one install root for both targets: %q, %q", shadow.InstallRoot, canonical.InstallRoot)
	}

	// The shadow: no drop-in, and the restart is the operator's through the old binary (exit 10).
	if len(shadow.UnitDropins) != 0 || len(shadow.Restart) != 1 {
		t.Fatalf("shadow: %+v", shadow)
	}
	if r := shadow.Restart[0]; r.Via != "cerberus" || r.Resource != "cerberus-substrate" || r.Run {
		t.Errorf("shadow restart %+v", r)
	}

	// F3: the drop-in on the canonical unit resets ExecStart and runs the link.
	if len(canonical.UnitDropins) != 1 || len(canonical.Restart) != 1 {
		t.Fatalf("canonical: %+v", canonical)
	}
	d := canonical.UnitDropins[0]
	if d.Unit != "com.hollis-labs.cerberus.service" || d.Name <= "z" {
		t.Errorf("drop-in %s/%s.conf: it must name the canonical unit and sort after the phase B drop-in", d.Unit, d.Name)
	}
	lines := strings.Split(d.Content, "\n")
	reset, run := -1, -1
	for i, l := range lines {
		switch l {
		case "ExecStart=":
			reset = i
		case "ExecStart=%h/.local/libexec/cerberus-substrate/cerberus serve":
			run = i
		}
	}
	if !strings.Contains(d.Content, "\nEnvironment=PATH=%h/.local/libexec/cerberus-substrate:") {
		t.Errorf("drop-in must set PATH with $NEW's directory first (the phase B drop-in's PATH starts with $LEGACY's):\n%s", d.Content)
	}
	if reset < 0 || run < reset {
		t.Errorf("drop-in must reset ExecStart, then run the link:\n%s", d.Content)
	}
	if r := canonical.Restart[0]; r.Via != "systemd-user" || r.Unit != d.Unit {
		t.Errorf("canonical restart %+v", r)
	}
}
