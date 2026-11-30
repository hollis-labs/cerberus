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
	// renderPath is what the old daemon renders the shadow unit under; the descriptor sets its own
	// PATH, so it never reaches the unit.
	renderPath     = "/opt/legacy/cerberus-legacy/0123abcd:/usr/local/bin:/usr/bin:/bin"
	oldPathMarker  = "<OLD_DAEMON_PATH>"
	descriptorPath = "~/.local/libexec/cerberus-substrate:" + oldPathMarker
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
	if env, _ := res.Config["env"].(map[string]any); env["PATH"] != descriptorPath {
		t.Fatalf("the repository's descriptor PATH must be %s (a placeholder, never a live PATH): %v", descriptorPath, env["PATH"])
	}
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
	if len(spec.Env) != 3 || spec.Env["PATH"] != filepath.Join(home, ".local/libexec/cerberus-substrate")+":"+oldPathMarker || spec.Env["SUBSTRATE_CONFIG"] != filepath.Join(home, ".config/cerberus/substrate.yaml") ||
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
	// O8: the drop-in sets no PATH; runbook F3 writes old's pre-B daemon PATH as a private drop-in.
	if strings.Contains(dropin.content, "PATH=") {
		t.Errorf("the public drop-in must not set PATH (it is old's pre-B daemon PATH, private):\n%s", dropin.content)
	}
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

// The parity fixtures' environment: the units in testdata/parity were rendered by main under
// this PATH, standing for old's daemon PATH before phase B.
const (
	fixtureHome = "/u/op"
	fixturePath = "/u/op/.local/bin:/usr/local/bin:/usr/bin:/bin"
)

// withOldPath is the descriptor as runbook C1 registers it: <OLD_DAEMON_PATH> filled with old's
// pre-B daemon PATH.
func withOldPath(r config.ResourceDef, oldPath string) config.ResourceDef {
	cfg := map[string]any{}
	for k, v := range r.Config {
		cfg[k] = v
	}
	env := map[string]any{}
	for k, v := range r.Config["env"].(map[string]any) {
		env[k] = v
	}
	env["PATH"] = strings.Replace(env["PATH"].(string), oldPathMarker, oldPath, 1)
	cfg["env"] = env
	r.Config = cfg
	return r
}

// parityCase is one of main's rendered units (testdata/parity in the local connector).
type mainUnitCase struct {
	name, unitName string
	res            config.ResourceDef
	golden         []byte
}

func mainUnitCases(t *testing.T) []mainUnitCase {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("..", "connector", "local", "testdata", "parity", "*", "resource.yaml"))
	if err != nil || len(paths) < 7 {
		t.Fatalf("found %d parity cases: %v", len(paths), err)
	}
	var out []mainUnitCase
	for _, p := range paths {
		raw, err := os.ReadFile(p) //nolint:gosec // test fixtures
		if err != nil {
			t.Fatal(err)
		}
		var r config.ResourceDef
		if err = yaml.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		golden, err := os.ReadFile(filepath.Join(filepath.Dir(p), "unit.golden")) //nolint:gosec // test fixtures
		if err != nil {
			t.Fatal(err)
		}
		nameLine, unit, _ := strings.Cut(string(golden), "\n")
		out = append(out, mainUnitCase{name: filepath.Base(filepath.Dir(p)), unitName: strings.TrimPrefix(nameLine, "# unit: "), res: r, golden: []byte(unit)})
	}
	return out
}

func renderFixture(t *testing.T, r config.ResourceDef, servingPath string) (string, string) {
	t.Helper()
	name, unit, err := localconn.RenderSystemdUnit(supervise.ResourceToDomain(&r),
		localconn.RenderEnv{Home: fixtureHome, Path: servingPath, Cerberus: fixtureHome + "/.local/bin/cerberus"})
	if err != nil {
		t.Fatal(err)
	}
	return name, string(unit)
}

// O8: serve hands cerberus.unit_path to the renderer (Systemd.Env.Path), so the PATH written into a
// workload unit that sets none is the key's, not new's own. New's own PATH, from the filled
// descriptor, puts $NEW's directory first and keeps old's pre-B PATH after it (plugins and dev
// sessions inherit it); with the key set to old's pre-B PATH, every workload unit new renders is
// byte for byte the one main rendered: the first apply after the handoff rewrites and restarts
// nothing. (TestUnitPathKeyKeepsUnitsWhateverTheProcessPath shows the precedence through the lane.)
func TestDeployDescriptorKeepsWorkloadUnitsAsOldRenderedThem(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	shadow := withOldPath(loadDescriptor(t, "cerberus-substrate.cerberus.yaml").Resources[0], fixturePath)
	_, unit := render(t, home, shadow)
	processPath := unitPath(unit)
	newDir := filepath.Join(home, ".local/libexec/cerberus-substrate")
	if processPath != newDir+":"+fixturePath {
		t.Fatalf("new's own PATH is %q; want $NEW's directory, then old's pre-B PATH", processPath)
	}
	if strings.Contains(processPath, "cerberus-legacy") {
		t.Fatalf("new's own PATH carries $LEGACY's directory: %q", processPath)
	}
	unitKey := fixturePath // cerberus.unit_path, set at D5 from the A4 capture
	for _, c := range mainUnitCases(t) {
		name, got := renderFixture(t, c.res, unitKey)
		if name != c.unitName || got != string(c.golden) {
			t.Errorf("%s: the unit new renders differs from main's (%s):\n%s", c.name, name, got)
		}
	}
	// Without the key, new's own PATH would be written into the units.
	changed := 0
	for _, c := range mainUnitCases(t) {
		if _, got := renderFixture(t, c.res, processPath); got != string(c.golden) {
			changed++
		}
	}
	if changed == 0 {
		t.Fatal("new's own PATH changed no unit: the key would not be needed, and this test proves nothing")
	}
}

// What O8 guards against: a serving PATH other than old's (here $NEW's directory first, as the
// first fix had it, or the phase-B PATH with $LEGACY's directory first) changes the PATH line of
// every workload unit that sets none, so the first apply under new would restart it.
func TestAnotherServingPathBreaksRendererParity(t *testing.T) {
	for _, servingPath := range []string{
		fixtureHome + "/.local/libexec/cerberus-substrate:/usr/local/bin:/usr/bin:/bin",
		"/opt/legacy/cerberus-legacy/0123abcd:" + fixturePath,
	} {
		changed := 0
		for _, c := range mainUnitCases(t) {
			if _, got := renderFixture(t, c.res, servingPath); got != string(c.golden) {
				changed++
			}
		}
		if changed == 0 {
			t.Errorf("serving under %q changed no unit; the parity test above would not catch a wrong PATH", servingPath)
		}
	}
}
