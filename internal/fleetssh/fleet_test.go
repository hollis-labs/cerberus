package fleetssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/hosts"
	"golang.org/x/crypto/ssh"
)

func fixture(t *testing.T) (*hosts.File, *Config) {
	t.Helper()
	f, err := hosts.Parse([]byte(`version: 1
hosts:
  - name: alpha
    tailnet_ip: 100.64.0.10
  - name: beta
    tailnet_ip: 100.64.0.11
`))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse([]byte(`version: 1
user: sample
lan: [10.9.8.0/24]
hosts:
  alpha: {aliases: [first], identity: id_example, extra: [id_other]}
  beta: {inbound_only: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func synthetic(t *testing.T) string {
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func remote(hosts.Host) bool { return false }

func TestPlanSyncRepeatRollback(t *testing.T) {
	f, cfg := fixture(t)
	home := t.TempDir()
	dir := filepath.Join(home, ".ssh")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key, other, host := synthetic(t), synthetic(t), synthetic(t)
	keep := synthetic(t) + " comment " + key + "\r\n# keep\n"
	old := "# BEGIN fleet-ssh (managed: previous)\nold data\n# END fleet-ssh\n"
	original := map[string]string{"authorized_keys": keep + `command="echo one two" ` + key + "\n" + old, "config": old + "Host unrelated\n    User sample", "known_hosts": "# comment\n" + old + "# appended"}
	for name, text := range original {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) string {
		//nolint:gosec // Fixed test fixture under a temporary home.
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	verify := func() {
		for name, text := range original {
			if read(name) != text {
				t.Fatalf("%s differs", name)
			}
		}
	}
	run := func(_ context.Context, p peer, req request, out any) error {
		if req.Action == "facts" {
			facts := out.(*facts)
			facts.Host = host
			if p.name == "alpha" {
				facts.Keys = []string{key, other + " trailing"}
			}
			return nil
		}
		if p.name == "beta" {
			if len(req.Blocks) != 1 || req.Blocks["authorized_keys"] == nil {
				t.Fatal("inbound config touched")
			}
			return json.Unmarshal([]byte(`{"files":[]}`), out)
		}
		data, _ := json.Marshal(req)
		//nolint:gosec // Fixed test fixture under a temporary home.
		cmd := exec.Command("python3", "-c", strings.Split(helper, `if __name__`)[0]+
			`os.umask(0o077)
print(json.dumps(manage(Path(sys.argv[1]), json.load(sys.stdin))))`, dir)
		cmd.Stdin = bytes.NewReader(data)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helper: %v %s", err, b)
		}
		return json.Unmarshal(b, out)
	}
	do := func(action string) Result {
		r, err := execute(t.Context(), f, cfg, remote, action, nil, run)
		if err != nil || r.OK != 2 || len(r.Failures) != 0 {
			t.Fatalf("%s: %v %v", action, err, r.Failures)
		}
		return r.Results[0]
	}
	plan := do("plan")
	verify()
	if len(plan.Files) != 3 || plan.Rollback != "" {
		t.Fatal("incorrect preview")
	}
	first := do("sync")
	auth := read("authorized_keys")
	if !strings.HasPrefix(auth, keep) || strings.Count(auth, "fleet-ssh:alpha") != 2 || strings.Count(auth, "from=") != 2 || strings.Contains(auth, "command=") || strings.Contains(auth, "old data") || !strings.Contains(auth, "10.9.8.0/24") {
		t.Fatal("wrong grants or unrelated lines changed")
	}
	if !strings.HasSuffix(read("config"), "Host unrelated\n    User sample") || !strings.Contains(read("config"), "Host alpha first\n") || !strings.Contains(read("config"), "~/.ssh/id_example") || !strings.HasPrefix(read("known_hosts"), "# comment\n") || !strings.HasSuffix(read("known_hosts"), "# appended") {
		t.Fatal("incorrect config or pins")
	}
	second := do("sync")
	if len(second.Files) != 0 || second.Rollback != "" {
		t.Fatal("second sync wrote files")
	}
	//nolint:gosec // Fixed test fixture under a temporary home.
	cmd := exec.Command("sh", "-c", first.Rollback)
	cmd.Env = []string{"HOME=" + home, "PATH=/bin:/usr/bin"}
	if first.Rollback == "" || cmd.Run() != nil {
		t.Fatal("rollback failed")
	}
	verify()
}

func TestRejectInvalidBeforeContact(t *testing.T) {
	edit := func(name string, fn func(*Member)) func(*Config) {
		return func(c *Config) { m := c.Hosts[name]; fn(&m); c.Hosts[name] = m }
	}
	for _, bad := range []func(*Config){
		func(c *Config) { c.LAN = []string{"0.0.0.0/0"} },
		func(c *Config) { c.User = "bad user" },
		edit("alpha", func(m *Member) { m.Identity = "../other" }),
		edit("alpha", func(m *Member) { m.Aliases = []string{"Beta"} }),
		edit("alpha", func(m *Member) { m.Aliases = []string{"first\nMatch all"} }),
		// A misspelled host name must not leave the real host on defaults.
		func(c *Config) { c.Hosts["alhpa"] = Member{Inbound: true} },
	} {
		f, c := fixture(t)
		bad(c)
		if _, _, _, err := members(f, c, nil, remote); err == nil {
			t.Fatal("accepted invalid settings")
		}
	}
	f, c := fixture(t)
	if _, _, _, err := members(f, c, []string{"missing"}, remote); err == nil {
		t.Fatal("unknown target")
	}
	if _, _, _, err := members(f, nil, nil, remote); err == nil {
		t.Fatal("missing settings accepted")
	}
}

func TestSelectedPairs(t *testing.T) {
	f, cfg := fixture(t)
	f.Hosts = append(f.Hosts, hosts.Host{Name: "gamma", TailnetIP: "100.64.0.12"})
	run := func(_ context.Context, p peer, req request, out any) error {
		if p.name == "beta" || req.Action != "check" {
			t.Error("invalid source or action")
		}
		out.(*Report).Failures = []string{}
		if p.name == "gamma" {
			out.(*Report).Failures = []string{"beta"}
		}
		return nil
	}
	for want, names := range map[int][]string{1: {"beta"}, 3: nil} {
		r, err := execute(t.Context(), f, cfg, remote, "check", names, run)
		if err != nil || r.OK != want || strings.Join(r.Failures, ",") != "gamma -> beta" {
			t.Fatalf("%+v %v", r, err)
		}
	}
}

func TestRetry(t *testing.T) {
	dir := t.TempDir()
	//nolint:gosec // Fixed test fixture under a temporary home.
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(`#!/bin/sh
echo attempt >> attempts
if [ "$(wc -l <attempts)" = 2 ]; then
 echo sample
 echo ls-ok
else
 exit 255
fi
`), 0700); err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // Fixed test fixture under a temporary home.
	cmd := exec.Command("python3", "-c", strings.Split(helper, "if __name__")[0]+`print(json.dumps(check({"user":"sample","targets":["first","second"]})))`)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir + ":/bin:/usr/bin"}
	b, err := cmd.CombinedOutput()
	//nolint:gosec // Fixed test fixture under a temporary home.
	attempts, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if err != nil || strings.Count(string(attempts), "attempt") != 4 || strings.TrimSpace(string(b)) != `{"failures": ["second"]}` {
		t.Fatalf("%s %v", b, err)
	}
}

func TestKeylessBootstrap(t *testing.T) {
	dir := t.TempDir()
	//nolint:gosec // Fixed test fixture under a temporary home.
	cmd := exec.Command("python3", "-c", strings.Split(helper, "if __name__")[0]+`
root = Path(sys.argv[1])
names = ["id_ed25519"]
other = root / "id_custom"
other.write_text("fixture")
for bootstrap in (True,False):
    if not bootstrap:
        other.unlink()
    try:
        identities(root,names,bootstrap)
        raise AssertionError("unexpected generation")
    except FileNotFoundError:
        pass
first = identities(root,names,True)
assert first == identities(root,names,True)
assert first == identities(root,names,False)
`, dir)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryHostWithoutSettingsIsReported(t *testing.T) {
	f, cfg := fixture(t)
	f.Hosts = append(f.Hosts, hosts.Host{Name: "gamma", TailnetIP: "100.64.0.12"})
	peers, _, notes, err := members(f, cfg, nil, remote)
	if err != nil || len(peers) != 3 || len(notes) != 1 || !strings.HasPrefix(notes[0], "gamma:") || len(peers[2].identities) != 1 {
		t.Fatalf("%+v %v %v", peers, notes, err)
	}
}

func TestLoadCompanion(t *testing.T) {
	dir := t.TempDir()
	path := CompanionPath(filepath.Join(dir, "hosts.yaml"))
	if _, err := Load(path); !errors.Is(err, ErrNotConfigured) {
		t.Fatal(err)
	}
	const text = "version: 1\nuser: sample\nhosts:\n  alpha: {inbound_only: true}\n"
	//nolint:gosec // Fixed test fixture under a temporary home.
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("loose mode accepted: %v", err)
	}
	// Owner-only access is what is enforced; 0600 is the recommendation.
	for _, mode := range []os.FileMode{0o600, 0o700} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err != nil {
			t.Fatalf("mode %o refused: %v", mode, err)
		}
	}
	//nolint:gosec // Fixed test fixture under a temporary home.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("group-readable accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil || c.User != "sample" || !c.Hosts["alpha"].Inbound {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []string{"", "version: 2\nuser: x\n", "version: 1\nuser: x\nfleet_ssh: {}\n", "version: 1\nuser: x\nhosts:\n  a: {inbound: true}\n"} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestRefusalNamesBothDifferences(t *testing.T) {
	f, cfg := fixture(t)
	cfg.Hosts["alhpa"] = cfg.Hosts["alpha"]
	delete(cfg.Hosts, "alpha")
	_, _, _, err := members(f, cfg, nil, remote)
	if err == nil || !strings.Contains(err.Error(), "missing from hosts.yaml: alhpa") || !strings.Contains(err.Error(), "without a fleet-ssh.yaml entry: alpha") {
		t.Fatalf("%v", err)
	}
}
