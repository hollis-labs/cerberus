package supervise_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hollis-labs/cerberus/internal/config"
	localconn "github.com/hollis-labs/cerberus/internal/connector/local"
	"github.com/hollis-labs/cerberus/internal/registry"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// The cutover's descriptors (slice 12, runbook item 2): deploy/cerberus-substrate.cerberus.yaml is
// the resource the old build runs the port as from phase C to F3, and
// deploy/cerberus-daemon.cerberus.yaml the one it runs as after the re-home. deploy.yaml at the
// repository root is the fleet-install descriptor that places $NEW and, at F3, adds the drop-in on
// the canonical unit. fleet-install validates deploy.yaml with its own parser in its own module
// (fleet-install/cerberus_deploy_test.go).

const (
	shadowID      = "cerberus-substrate"
	shadowUnit    = "com.hollis-labs.cerberus.cerberus.cerberus-substrate.service"
	daemonID      = "cerberus-daemon"
	canonicalUnit = "com.hollis-labs.cerberus.service"
	newLink       = "~/.local/libexec/cerberus-substrate/cerberus"
	// renderPath is the PATH old's daemon runs with after phase B: $LEGACY's directory first.
	renderPath     = "/opt/legacy/cerberus-legacy/0123abcd:/usr/local/bin:/usr/bin:/bin"
	legacyDir      = "/opt/legacy/cerberus-legacy/0123abcd"
	descriptorRoot = "../../deploy"
)

// loadDescriptor loads a deploy descriptor as register would, and refuses any validation error or
// unknown field.
func loadDescriptor(t *testing.T, name string) *registry.ProjectConfig {
	t.Helper()
	pc, err := registry.LoadProjectConfig(filepath.Join(descriptorRoot, name))
	if err != nil {
		t.Fatal(err)
	}
	vr := registry.ValidateProjectConfig(pc)
	if vr.HasErrors() {
		t.Fatalf("%s does not validate: %v", name, vr.Errors())
	}
	if len(pc.UnknownFields) > 0 || len(vr.UnknownFieldIssues()) > 0 {
		t.Fatalf("%s has unknown fields: %v %v", name, pc.UnknownFields, vr.UnknownFieldIssues())
	}
	// The one expected warning: the resource stays in project cerberus while the file's owner
	// differs, so registering it never replaces the repository's own cerberus.cerberus.yaml.
	for _, w := range vr.Warnings() {
		if !strings.HasSuffix(w.Field, ".project") {
			t.Errorf("%s: unexpected warning %s", name, w)
		}
	}
	if len(pc.Resources) != 1 {
		t.Fatalf("%s: %d resources, want 1", name, len(pc.Resources))
	}
	return pc
}

// The shadow descriptor is plan 7.2 C1: os_service under the systemd user manager, command
// [$NEW, serve] with no build strategy and not run_from: artifact, SUBSTRATE_CONFIG and
// CERBERUS_DATA_DIR, health /healthz on 4786. It renders the unit cerberus.self_resource_id
// expects, and the start's self check accepts that unit and refuses any other.
func TestDeployDescriptorRendersTheSelfUnit(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	pc := loadDescriptor(t, "cerberus-substrate.cerberus.yaml")
	res := pc.Resources[0]
	if res.ID != shadowID || res.Project != "cerberus" || res.Connector != "local" || res.Type != "process" {
		t.Fatalf("resource %+v", res)
	}
	spec, err := localconn.SpecFromResourceConfig(res.Config)
	if err != nil {
		t.Fatal(err)
	}
	if spec.BuildStrategy != nil || spec.RunFrom == localconn.ProcessRunFromArtifact {
		t.Fatalf("old must never build or deploy this resource: build %v, run_from %q", spec.BuildStrategy, spec.RunFrom)
	}
	if spec.Mode != localconn.ProcessModeOSService || spec.Supervisor != localconn.ProcessSupervisorSystemdUser {
		t.Fatalf("mode %q supervisor %q", spec.Mode, spec.Supervisor)
	}
	wantCmd := []string{filepath.Join(home, strings.TrimPrefix(newLink, "~/")), "serve"}
	if strings.Join(spec.Command, " ") != strings.Join(wantCmd, " ") {
		t.Fatalf("command %q, want %q", spec.Command, wantCmd)
	}
	if len(spec.Env) != 3 || spec.Env["SUBSTRATE_CONFIG"] != filepath.Join(home, ".config/cerberus/substrate.yaml") ||
		spec.Env["CERBERUS_DATA_DIR"] != filepath.Join(home, ".local/share/cerberus-substrate") {
		t.Fatalf("env %v", spec.Env)
	}
	if spec.HealthCheck.URL != "http://127.0.0.1:4786/healthz" || spec.Port != 4786 {
		t.Fatalf("health %q port %d", spec.HealthCheck.URL, spec.Port)
	}
	if spec.AutoStart || spec.AutoRestart {
		t.Fatal("old's monitor must never start new on its own: no auto_start or auto_restart")
	}

	name, unit := render(t, home, res)
	if name != shadowUnit {
		t.Fatalf("unit %q, want %q", name, shadowUnit)
	}
	for _, line := range []string{
		`ExecStart="` + wantCmd[0] + `" "serve"`,
		`Environment="SUBSTRATE_CONFIG=` + spec.Env["SUBSTRATE_CONFIG"] + `"`,
		`Environment="CERBERUS_DATA_DIR=` + spec.Env["CERBERUS_DATA_DIR"] + `"`,
		"Restart=always",
	} {
		if !hasLine(unit, line) {
			t.Errorf("rendered unit lacks %q:\n%s", line, unit)
		}
	}

	// O8: the unit's PATH is the descriptor's, never old's phase-B PATH, and `cerberus` resolves
	// to $NEW's directory before $LEGACY's.
	assertNewFirst(t, "rendered unit", unitPath(unit), filepath.Dir(wantCmd[0]))

	// cerberus.self_resource_id: cerberus-substrate (phases C to E) matches this unit.
	list := []config.ResourceDef{res}
	check, err := supervise.CheckSelf(cgroup(shadowUnit), shadowID, list, home)
	if err != nil || check.Expected != shadowUnit || check.Unit != shadowUnit {
		t.Fatalf("self check in its unit: %+v %v", check, err)
	}
	if _, err = supervise.CheckSelf(cgroup(canonicalUnit), shadowID, list, home); err == nil {
		t.Fatal("cerberus-substrate accepted the canonical unit")
	}
}

// F3 re-homes new on com.hollis-labs.cerberus.service. The daemon descriptor installs as exactly that
// unit, and self_resource_id must change to it in the same step: the old id refuses the canonical
// unit, and the new id refuses the transitional one.
func TestDeployDescriptorReHomesAtF3(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	shadow := loadDescriptor(t, "cerberus-substrate.cerberus.yaml").Resources[0]
	daemon := loadDescriptor(t, "cerberus-daemon.cerberus.yaml").Resources[0]
	if daemon.ID != daemonID {
		t.Fatalf("daemon resource %q", daemon.ID)
	}
	name, unit := render(t, home, daemon)
	if name != canonicalUnit {
		t.Fatalf("daemon unit %q, want %q", name, canonicalUnit)
	}
	_, shadowUnitText := render(t, home, shadow)
	// Both run the same binary the same way; only the unit differs.
	if execLine(unit) != execLine(shadowUnitText) || execLine(unit) == "" {
		t.Fatalf("ExecStart differs: %q vs %q", execLine(unit), execLine(shadowUnitText))
	}

	both := []config.ResourceDef{shadow, daemon}
	if _, err = supervise.CheckSelf(cgroup(canonicalUnit), daemonID, both, home); err != nil {
		t.Fatalf("after F3: %v", err)
	}
	if _, err = supervise.CheckSelf(cgroup(canonicalUnit), shadowID, both, home); err == nil || !strings.Contains(err.Error(), canonicalUnit) {
		t.Fatalf("a re-home that leaves self_resource_id unchanged must refuse to start: %v", err)
	}
	if _, err = supervise.CheckSelf(cgroup(shadowUnit), daemonID, both, home); err == nil {
		t.Fatal("cerberus-daemon accepted the transitional unit")
	}
	if _, err = supervise.CheckSelf(cgroup(canonicalUnit), daemonID, []config.ResourceDef{shadow}, home); err == nil || !strings.Contains(err.Error(), "lists no such resource") {
		t.Fatalf("self_resource_id set before the daemon descriptor is registered: %v", err)
	}

	// The fleet-install drop-in runs the same link on the canonical unit (deploy.yaml).
	dropin := canonicalDropin(t)
	if dropin.unit != canonicalUnit {
		t.Fatalf("drop-in unit %q", dropin.unit)
	}
	for _, line := range []string{
		"ExecStart=",
		"ExecStart=%h/" + strings.TrimPrefix(newLink, "~/") + " serve",
		"Environment=SUBSTRATE_CONFIG=%h/.config/cerberus/substrate.yaml",
		"Environment=CERBERUS_DATA_DIR=%h/.local/share/cerberus-substrate",
	} {
		if !hasLine(dropin.content, line) {
			t.Errorf("drop-in lacks %q:\n%s", line, dropin.content)
		}
	}
	// O8: the drop-in's PATH replaces the phase B drop-in's ($LEGACY's directory first).
	dropinPath := ""
	for _, l := range strings.Split(dropin.content, "\n") {
		if v, ok := strings.CutPrefix(l, "Environment=PATH="); ok {
			dropinPath = strings.ReplaceAll(v, "%h", home)
		}
	}
	assertNewFirst(t, "drop-in", dropinPath, filepath.Join(home, filepath.Dir(strings.TrimPrefix(newLink, "~/"))))
	_, daemonUnit := render(t, home, daemon)
	assertNewFirst(t, "daemon unit", unitPath(daemonUnit), filepath.Join(home, filepath.Dir(strings.TrimPrefix(newLink, "~/"))))
	if dropin.link != newLink {
		t.Fatalf("fleet-install link %q, the descriptors run %q", dropin.link, newLink)
	}
}

func render(t *testing.T, home string, r config.ResourceDef) (string, string) {
	t.Helper()
	name, unit, err := localconn.RenderSystemdUnit(supervise.ResourceToDomain(&r),
		localconn.RenderEnv{Home: home, Path: renderPath, Cerberus: filepath.Join(home, ".local/bin/cerberus")})
	if err != nil {
		t.Fatal(err)
	}
	return name, string(unit)
}

func cgroup(unit string) *strings.Reader {
	return strings.NewReader("0::/user.slice/user-1000.slice/user@1000.service/app.slice/" + unit + "\n")
}

func hasLine(text, line string) bool {
	for _, l := range strings.Split(text, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func execLine(unit string) string {
	for _, l := range strings.Split(unit, "\n") {
		if strings.HasPrefix(l, "ExecStart=") {
			return l
		}
	}
	return ""
}

type dropinFacts struct{ unit, content, link string }

// canonicalDropin reads deploy.yaml's linux-canonical target: its drop-in and its link.
func canonicalDropin(t *testing.T) dropinFacts {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(descriptorRoot, "..", "deploy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Targets []struct {
			ID       string `yaml:"id"`
			Symlinks []struct {
				Path string `yaml:"path"`
			} `yaml:"symlinks"`
			UnitDropins []struct {
				Unit    string `yaml:"unit"`
				Content string `yaml:"content"`
			} `yaml:"unit_dropins"`
		} `yaml:"targets"`
	}
	if err = yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	for _, tg := range spec.Targets {
		if tg.ID == "linux-canonical" && len(tg.UnitDropins) == 1 && len(tg.Symlinks) == 1 {
			return dropinFacts{unit: tg.UnitDropins[0].Unit, content: tg.UnitDropins[0].Content, link: tg.Symlinks[0].Path}
		}
	}
	t.Fatal("deploy.yaml has no linux-canonical target with one drop-in and one link")
	return dropinFacts{}
}

// unitPath is the PATH a rendered unit sets ("" without one).
func unitPath(unit string) string {
	for _, l := range strings.Split(unit, "\n") {
		if v, ok := strings.CutPrefix(l, `Environment="PATH=`); ok {
			return strings.TrimSuffix(v, `"`)
		}
	}
	return ""
}

// assertNewFirst checks that PATH starts with $NEW's directory and that $LEGACY's directory, if it
// is there at all, comes after it: `cerberus` run through PATH by anything new spawns reaches new.
func assertNewFirst(t *testing.T, what, path, newDir string) {
	t.Helper()
	entries := filepath.SplitList(path)
	if len(entries) == 0 || entries[0] != newDir {
		t.Fatalf("%s PATH %q does not start with $NEW's directory %q", what, path, newDir)
	}
	for i, e := range entries {
		if !filepath.IsAbs(e) {
			t.Errorf("%s PATH entry %d %q is not absolute", what, i, e)
		}
		if strings.Contains(e, "cerberus-legacy") || e == legacyDir {
			t.Errorf("%s PATH %q carries $LEGACY's directory", what, path)
		}
	}
}
