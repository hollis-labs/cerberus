package admin_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/admin"
	"github.com/hollis-labs/cerberus/internal/admin/admintest"
	"github.com/hollis-labs/cerberus/internal/gate"
)

// apiKey is a caller with an API key: an agent over the API.
func apiKey() context.Context {
	return gate.WithPrincipal(gate.BeginRequest(context.Background(), gate.SurfaceSocket),
		gate.Principal{Kind: gate.PrincipalAgent, Via: "api", UID: -1, Client: "key:k1", Session: "key:k1"})
}

// cliKey is the CLI's own key: an agent via the CLI.
func cliKey() context.Context {
	return gate.WithPrincipal(gate.BeginRequest(context.Background(), gate.SurfaceSocket),
		gate.Principal{Kind: gate.PrincipalAgent, Via: gate.ViaCLI, UID: -1, Client: "cerberus-cli", Session: "key:cli"})
}

// outsideTree is a directory outside the adopted root holding a file, and a symlink to it
// inside <root>/transfers.
func outsideTree(t *testing.T, root string) (outside, link string) {
	t.Helper()
	outside = t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("not for the caller"), 0o600); err != nil {
		t.Fatal(err)
	}
	transfers := filepath.Join(root, "transfers")
	if err := os.MkdirAll(transfers, 0o700); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(transfers, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	return outside, link
}

// No local path outside <adopt_root>/transfers reaches a transfer, whatever the operation and
// however it is spelled: a climb, an absolute path, a climb inside a relative one, or a symlink
// in the root pointing out of it. Nothing is transferred.
func TestLocalPathsOutsideTheTransferRootAreRefused(t *testing.T) {
	l := newLane(t, "", nil)
	outside, _ := outsideTree(t, l.root)
	paths := []string{"../escape", "/etc/passwd-copy", filepath.Join(outside, "secret.txt"), "a/../../escape", "link/secret.txt", "link"}
	for _, op := range []string{"put", "get", "put_dir", "get_dir"} {
		for _, local := range paths {
			_, err := l.svc.Execute(owner(), admin.OperationArgs{Connector: "ssh", Operation: op, Acknowledged: true,
				Config: map[string]any{"id": "box", "remote_path": "/srv/x", "local_path": local}})
			if gate.CodeOf(err) != gate.CodeInvalidArgs || !strings.Contains(err.Error(), "transfer root") {
				t.Errorf("%s with local_path %q: %v, want invalid_args naming the transfer root", op, local, err)
			}
		}
	}
	if len(l.ssh.locals) != 0 || len(l.ssh.hosts) != 0 {
		t.Fatalf("a refused path reached the transport: locals %v, hosts %v", l.ssh.locals, l.ssh.hosts)
	}
}

// A path inside the root is what the transfer is handed, resolved: a relative one is taken from
// the root.
func TestALocalPathInsideTheTransferRootIsResolved(t *testing.T) {
	l := newLane(t, "", nil)
	if _, err := l.svc.Execute(owner(), admin.OperationArgs{Connector: "ssh", Operation: "get", Acknowledged: true,
		Config: map[string]any{"id": "box", "remote_path": "/etc/hostname", "local_path": "sub/../host.txt"}}); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(l.root, "transfers"))
	if err != nil {
		t.Fatal(err)
	}
	if len(l.ssh.locals) != 1 || l.ssh.locals[0] != filepath.Join(want, "host.txt") {
		t.Fatalf("the transfer was handed %v, want %s", l.ssh.locals, filepath.Join(want, "host.txt"))
	}
}

// A dry run or a plan of an upload outside the root is refused before its preview, so the
// preview never stats or walks the outside path; nor does the plan the gate computes for a
// key's call (the plan an approval binds to), so no approval is asked for either.
func TestNoPreviewOrPlanReadsAnUnconfinedLocalPath(t *testing.T) {
	l := newLane(t, "", nil)
	outside, _ := outsideTree(t, l.root)
	for _, ctx := range []context.Context{owner(), apiKey()} {
		for _, form := range []admin.OperationArgs{{DryRun: true}, {Plan: true}, {}} {
			args := form
			args.Connector, args.Operation, args.Acknowledged = "ssh", "put_dir", true
			args.Config = map[string]any{"id": "box", "remote_path": "/srv/x", "local_path": outside}
			out, err := l.svc.Execute(ctx, args)
			if err == nil || gate.CodeOf(err) == gate.CodeApprovalPending || !strings.Contains(err.Error(), "transfer root") {
				t.Fatalf("put_dir of an outside directory (dry_run=%v plan=%v): %+v, %v", form.DryRun, form.Plan, out, err)
			}
			if strings.Contains(err.Error(), "secret.txt") {
				t.Fatalf("the refusal describes the outside tree: %v", err)
			}
		}
	}
	if pending := l.world.Broker.List(); len(pending) != 0 {
		t.Fatalf("an approval was asked for an outside path: %+v", pending)
	}
}

// The connection settings are the resource's: a caller cannot name the key file or the
// known_hosts file the connector opens.
func TestSSHConnectsWithTheResourcesKeyOnly(t *testing.T) {
	l := newLane(t, "", nil)
	for _, key := range []string{"key_file", "known_hosts_file"} {
		_, err := l.svc.Execute(apiKey(), admin.OperationArgs{Connector: "ssh", Operation: "exec", Acknowledged: true,
			Config: map[string]any{"id": "box", "command": "uptime", key: "/etc/shadow"}})
		// The key table refuses it; under the key's approve policy, by refusing the plan.
		if err == nil || !strings.Contains(err.Error(), "refusing fields ("+key+")") {
			t.Fatalf("a caller's %s: %v, want the key table's refusal", key, err)
		}
	}
	if len(l.ssh.keys) != 0 || len(l.world.Broker.List()) != 0 {
		t.Fatalf("a refused call connected (%v) or asked for an approval", l.ssh.keys)
	}
	if _, err := l.svc.Execute(owner(), admin.OperationArgs{Connector: "ssh", Operation: "exec", Acknowledged: true,
		Config: map[string]any{"id": "box", "command": "uptime"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.ssh.keys, ",") != "/keys/box" {
		t.Fatalf("connected with keys %v, want only the resource's", l.ssh.keys)
	}
}

// Cerberus composes no remote command from a caller's input. exec sends the caller's command
// as the one exec request, byte for byte: what the remote shell makes of it is the operation
// itself, gated as exec. status and stop take no command, so a caller's cannot ride on them.
func TestSSHCommandsAreNeverBuiltFromCallerInput(t *testing.T) {
	l := newLane(t, "", nil)
	command := `uptime; echo "$(id)" && rm -rf -- '/tmp/x y'`
	if _, err := l.svc.Execute(owner(), admin.OperationArgs{Connector: "ssh", Operation: "exec", Acknowledged: true,
		Config: map[string]any{"id": "box", "command": command}}); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"status", "stop"} {
		_, err := l.svc.Execute(owner(), admin.OperationArgs{Connector: "ssh", Operation: op, Acknowledged: true,
			Config: map[string]any{"id": "box", "command": "reboot"}})
		if gate.CodeOf(err) != gate.CodeInvalidArgs {
			t.Fatalf("%s with a command: %v, want invalid_args", op, err)
		}
	}
	if len(l.ssh.cmds) != 1 || l.ssh.cmds[0] != command {
		t.Fatalf("commands sent: %q, want exactly the caller's exec command", l.ssh.cmds)
	}
}

// An API key's plugin_dir is held to the transfer root: a directory outside it, or a symlink
// in it pointing out, is refused before anything is read or staged. The console owner and the
// CLI still name any directory, as the old terminal-only install did.
func TestAKeysPluginDirIsHeldToTheTransferRoot(t *testing.T) {
	l := newLane(t, "", nil)
	src := pluginSource(t, "fresh")
	transfers := filepath.Join(l.root, "transfers")
	if err := os.MkdirAll(transfers, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(transfers, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{src, link, filepath.Join(transfers, "..", "..")} {
		_, _, err := l.svc.Plugins().Install(apiKey(), admin.ReviewRequest{PluginDir: dir}, admin.GateOpts{})
		var input admin.InputError
		if !errors.As(err, &input) || !strings.Contains(err.Error(), "transfer root") {
			t.Fatalf("a key installing from %s: %v, want an input error naming the transfer root", dir, err)
		}
	}
	if left := staging(t, l.root); len(left) != 0 {
		t.Fatalf("a refused source was staged: %v", left)
	}
	// The CLI names its own directory: the install reaches the owner's approval.
	_, _, err := l.svc.Plugins().Install(cliKey(), admin.ReviewRequest{PluginDir: src}, admin.GateOpts{})
	if gate.CodeOf(err) != gate.CodeApprovalPending {
		t.Fatalf("the CLI installing from its own directory: %v, want approval_pending", err)
	}
	// So does a key, from inside the root.
	inside := filepath.Join(transfers, "fresh")
	if err = admintest.WriteSource(inside, echoBinary, "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = l.svc.Plugins().Install(apiKey(), admin.ReviewRequest{PluginDir: inside}, admin.GateOpts{}); gate.CodeOf(err) != gate.CodeApprovalPending {
		t.Fatalf("a key installing from inside the transfer root: %v, want approval_pending", err)
	}
}
