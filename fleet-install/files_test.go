package main

import (
	"archive/tar"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
)

// entry is one tarball member under the top dir: a file (Body, Mode), a directory (Dir) or,
// for tests that the extractor itself refuses, a symlink (Link).
type entry struct {
	Body string
	Mode int64
	Dir  bool
	Link string
}

// withFiles returns the env's deploy.yaml with a files: list for target t1.
func (e *env) withFiles(paths ...string) string {
	var b strings.Builder
	b.WriteString("    files:\n")
	for _, p := range paths {
		fmt.Fprintf(&b, "      - path: %q\n", p)
	}
	return strings.Replace(e.spec, "    restart:\n", b.String()+"    restart:\n", 1)
}

// buildWith builds an artifact of version v (binary body bin) whose tarball also holds ents.
func (e *env) buildWith(v, bin, spec string, ents map[string]entry) artifact {
	top := fmt.Sprintf("example_%s_linux_amd64/", v)
	return buildArtifact(e.t, buildOpts{Version: v, Binary: bin, Spec: spec, Extra: func(tw *tar.Writer) {
		for _, name := range sortedKeys(ents) {
			x := ents[name]
			switch {
			case x.Dir:
				tw.WriteHeader(&tar.Header{Name: top + name + "/", Mode: 0o755, Typeflag: tar.TypeDir})
			case x.Link != "":
				tw.WriteHeader(&tar.Header{Name: top + name, Linkname: x.Link, Typeflag: tar.TypeSymlink})
			default:
				tw.WriteHeader(&tar.Header{Name: top + name, Mode: x.Mode, Size: int64(len(x.Body)), Typeflag: tar.TypeReg})
				tw.Write([]byte(x.Body))
			}
		}
	}})
}

func sortedKeys(m map[string]entry) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// runnerTree is an Exo-like runner/ dir: per-platform binaries, checksums and VERSION.
func runnerTree(ver string) map[string]entry {
	return map[string]entry{
		"runner/linux-amd64/exo-runner":        {Body: "runner " + ver, Mode: 0o755},
		"runner/linux-amd64/exo-runner.sha256": {Body: "sum " + ver, Mode: 0o644},
		"runner/darwin-arm64/exo-runner":       {Body: "runner-mac " + ver, Mode: 0o775}, // group write is masked
		"runner/VERSION":                       {Body: ver + "\n", Mode: 0o444},
		"runner/notes.txt":                     {Body: "x", Mode: 0o600},
		"extra.txt":                            {Body: "not declared", Mode: 0o644},
	}
}

func TestDeclaredFilesInstalledWithModes(t *testing.T) {
	e := newEnv(t, "", "")
	spec := e.withFiles("runner", "top.conf")
	ents := runnerTree("1.0.0")
	ents["top.conf"] = entry{Body: "conf", Mode: 0o640}
	if err := e.deploy(e.buildWith("1.0.0", "1.0.0\n", spec, ents), nil); err != nil {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	rel := filepath.Join(e.installRoot, "1.0.0")
	want := map[string]os.FileMode{
		"example":                              0o755,
		"runner/linux-amd64/exo-runner":        0o755,
		"runner/linux-amd64/exo-runner.sha256": 0o644,
		"runner/darwin-arm64/exo-runner":       0o755,
		"runner/VERSION":                       0o444,
		"runner/notes.txt":                     0o600,
		"top.conf":                             0o640,
	}
	for p, m := range want {
		fi, err := os.Stat(filepath.Join(rel, p))
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if fi.Mode().Perm() != m {
			t.Errorf("%s: mode %04o, want %04o", p, fi.Mode().Perm(), m)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(rel, "runner/linux-amd64/exo-runner")); string(b) != "runner 1.0.0" {
		t.Errorf("runner content %q", b)
	}
	if fileExists(filepath.Join(rel, "extra.txt")) || fileExists(filepath.Join(rel, "README.md")) {
		t.Error("an undeclared tarball file was installed")
	}
	// The binary's neighbour runner/ is reachable from the symlink, as the hub resolves it.
	exe, _ := filepath.EvalSymlinks(e.link)
	if !fileExists(filepath.Join(filepath.Dir(exe), "runner", "VERSION")) {
		t.Error("runner/ is not beside the linked binary")
	}
	mustContain(t, e.out.String(), "install: 6 declared file(s)")
}

func TestDeclaredFilesSpecRefusals(t *testing.T) {
	e := newEnv(t, "", "")
	for name, tc := range map[string]struct{ path, msg string }{
		"dotdot":        {"../runner", "no absolute path"},
		"nested dotdot": {"runner/../../x", "no absolute path"},
		"inner dotdot":  {"runner/../runner", `must not contain ".."`},
		"absolute":      {"/etc/passwd", "no absolute path"},
		"empty":         {"", "required"},
		"dot":           {".", "whole tarball"},
		"backslash":     {`runner\x`, "no absolute path"},
		"binary":        {"example", "would overwrite example"},
		"deploy.yaml":   {"deploy.yaml", "would overwrite deploy.yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseSpec([]byte(e.withFiles(tc.path)))
			if err == nil || !strings.Contains(err.Error(), "files[0].path") || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("got %v, want %q", err, tc.msg)
			}
		})
	}
	if _, err := ParseSpec([]byte(e.withFiles("runner", "runner/VERSION"))); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("overlap: %v", err)
	}
	if _, err := ParseSpec([]byte(e.withFiles("runner", "share/x.txt"))); err != nil {
		t.Fatalf("valid list refused: %v", err)
	}
}

// Every kind of escape stops the deploy with nothing installed.
func TestDeclaredFilesEscapesRefusedAtDeploy(t *testing.T) {
	for name, tc := range map[string]struct {
		paths []string
		ents  map[string]entry
		code  int
		msg   string
	}{
		"dotdot":         {[]string{"../escape"}, nil, ExitFail, "no absolute path"},
		"absolute":       {[]string{"/etc"}, nil, ExitFail, "no absolute path"},
		"symlink inside": {[]string{"runner"}, map[string]entry{"runner/a": {Body: "a", Mode: 0o644}, "runner/l": {Link: "a"}}, ExitRefused, "links and devices are not allowed"},
		"symlink out":    {[]string{"runner"}, map[string]entry{"runner/l": {Link: "../../../etc/passwd"}}, ExitRefused, "links and devices are not allowed"},
		"missing":        {[]string{"runner"}, nil, ExitRefused, `"runner" is not in the tarball`},
		"missing nested": {[]string{"runner/VERSION"}, map[string]entry{"runner/x": {Body: "x", Mode: 0o644}}, ExitRefused, `"runner/VERSION" is not in the tarball`},
	} {
		t.Run(name, func(t *testing.T) {
			// file_backup proves preflight did not run: its dest would exist.
			src := filepath.Join(t.TempDir(), "data")
			os.WriteFile(src, []byte("d"), 0o600)
			dest := filepath.Join(t.TempDir(), "backup")
			e := newEnv(t, "", fmt.Sprintf("      - {kind: file_backup, path: %s, dest: %s}", src, dest))
			err := e.deploy(e.buildWith("1.0.0", "1.0.0\n", e.withFiles(tc.paths...), tc.ents), nil)
			if exitCode(err) != tc.code || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("got %v (exit %d), want exit %d %q\n%s", err, exitCode(err), tc.code, tc.msg, e.out.String())
			}
			if fileExists(e.installRoot) || fileExists(e.link) || fileExists(dest) {
				t.Fatal("something was installed or backed up")
			}
		})
	}
}

// The extractor already refuses links, so these cases are built by hand: collectReleaseFiles is
// the second line of defence for whatever reaches the extracted tree.
func TestCollectReleaseFilesRefusesLinksAndSpecials(t *testing.T) {
	mk := func(t *testing.T) string {
		top := t.TempDir()
		os.MkdirAll(filepath.Join(top, "runner", "sub"), 0o755)
		os.WriteFile(filepath.Join(top, "runner", "sub", "bin"), []byte("x"), 0o755)
		os.WriteFile(filepath.Join(top, "runner", "VERSION"), []byte("1"), 0o644)
		return top
	}
	for name, tc := range map[string]struct {
		setup func(t *testing.T, top string)
		path  string
		msg   string
	}{
		"symlink inside, pointing inside": {func(t *testing.T, top string) {
			os.Symlink("VERSION", filepath.Join(top, "runner", "v"))
		}, "runner", "runner/v is a symlink"},
		"symlink inside, pointing out": {func(t *testing.T, top string) {
			os.Symlink("/etc/passwd", filepath.Join(top, "runner", "sub", "p"))
		}, "runner", "outside the tarball"},
		"relative symlink out": {func(t *testing.T, top string) {
			os.Symlink("../../..", filepath.Join(top, "runner", "sub", "up"))
		}, "runner", "outside the tarball"},
		"declared path is a symlink": {func(t *testing.T, top string) {
			os.Symlink("runner", filepath.Join(top, "alias"))
		}, "alias", "alias is a symlink"},
		"ancestor is a symlink": {func(t *testing.T, top string) {
			os.Symlink(t.TempDir(), filepath.Join(top, "share"))
			os.WriteFile(filepath.Join(top, "share", "f"), []byte("x"), 0o644)
		}, "share/f", "share is a symlink"},
		"named pipe": {func(t *testing.T, top string) {
			if err := syscall.Mkfifo(filepath.Join(top, "runner", "fifo"), 0o644); err != nil {
				t.Skip(err)
			}
		}, "runner", "a named pipe"},
		"dotdot":   {func(t *testing.T, top string) {}, "../x", "no absolute path"},
		"absolute": {func(t *testing.T, top string) {}, "/etc", "no absolute path"},
	} {
		t.Run(name, func(t *testing.T) {
			top := mk(t)
			tc.setup(t, top)
			_, err := collectReleaseFiles(top, []File{{Path: tc.path}})
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("got %v, want %q", err, tc.msg)
			}
		})
	}
	// positive control: the same tree without the bad entry is accepted
	top := mk(t)
	got, err := collectReleaseFiles(top, []File{{Path: "runner"}})
	if err != nil || countFiles(got) != 2 {
		t.Fatalf("clean tree: %v %+v", err, got)
	}
}

// Install identity covers the declared files: an identical binary with changed assets is a new
// install; an identical release is still left alone.
func TestDeclaredFilesChangeWithIdenticalBinary(t *testing.T) {
	base := map[string]entry{
		"runner/linux-amd64/exo-runner": {Body: "r1", Mode: 0o755},
		"runner/VERSION":                {Body: "1\n", Mode: 0o644},
	}
	with := func(f func(m map[string]entry)) map[string]entry {
		m := map[string]entry{}
		for k, v := range base {
			m[k] = v
		}
		f(m)
		return m
	}
	for name, tc := range map[string]struct {
		ents  map[string]entry
		check func(t *testing.T, rel string)
	}{
		"content changed": {with(func(m map[string]entry) { m["runner/VERSION"] = entry{Body: "2\n", Mode: 0o644} }), func(t *testing.T, rel string) {
			if b, _ := os.ReadFile(filepath.Join(rel, "runner/VERSION")); string(b) != "2\n" {
				t.Fatalf("VERSION %q", b)
			}
		}},
		"mode changed": {with(func(m map[string]entry) { m["runner/VERSION"] = entry{Body: "1\n", Mode: 0o755} }), func(t *testing.T, rel string) {
			if fi, _ := os.Stat(filepath.Join(rel, "runner/VERSION")); fi.Mode().Perm() != 0o755 {
				t.Fatalf("mode %v", fi.Mode())
			}
		}},
		"file added": {with(func(m map[string]entry) { m["runner/darwin-arm64/exo-runner"] = entry{Body: "m", Mode: 0o755} }), func(t *testing.T, rel string) {
			if !fileExists(filepath.Join(rel, "runner/darwin-arm64/exo-runner")) {
				t.Fatal("added file missing")
			}
		}},
		"file removed": {with(func(m map[string]entry) { delete(m, "runner/VERSION") }), func(t *testing.T, rel string) {
			if fileExists(filepath.Join(rel, "runner/VERSION")) {
				t.Fatal("removed file still there")
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "", "")
			spec := e.withFiles("runner")
			if err := e.deploy(e.buildWith("1.0.0", "1.0.0\n", spec, base), nil); err != nil {
				t.Fatalf("%v\n%s", err, e.out.String())
			}
			rel := filepath.Join(e.installRoot, "1.0.0")
			bin := filepath.Join(rel, "example")
			fi1, _ := os.Stat(bin)
			// identical release: the shortcut still applies (same inode, nothing re-staged)
			if err := e.deploy(e.buildWith("1.0.0", "1.0.0\n", spec, base), nil); err != nil {
				t.Fatal(err)
			}
			if fi2, _ := os.Stat(bin); !os.SameFile(fi1, fi2) {
				t.Fatal("an identical release was reinstalled")
			}
			if err := e.deploy(e.buildWith("1.0.0", "1.0.0\n", spec, tc.ents), nil); err != nil {
				t.Fatalf("%v\n%s", err, e.out.String())
			}
			fi3, _ := os.Stat(bin)
			if os.SameFile(fi1, fi3) {
				t.Fatal("changed assets with an identical binary were not installed")
			}
			tc.check(t, rel)
			if e.linkContent() != "1.0.0" {
				t.Fatalf("link %q", e.linkContent())
			}
		})
	}
}

// Without files: an identical binary is still a no-op, exactly as before.
func TestNoFilesIdenticalBinaryUnchanged(t *testing.T) {
	e := newEnv(t, "", "")
	if err := e.deploy(e.build("1.0.0"), nil); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.installRoot, "1.0.0", "example")
	fi1, _ := os.Stat(bin)
	if err := e.deploy(e.build("1.0.0"), nil); err != nil {
		t.Fatal(err)
	}
	if fi2, _ := os.Stat(bin); !os.SameFile(fi1, fi2) {
		t.Fatal("identical binary reinstalled")
	}
	ents, _ := os.ReadDir(filepath.Join(e.installRoot, "1.0.0"))
	if len(ents) != 3 {
		t.Fatalf("release dir has %d entries, want example, deploy.yaml, build-info.json", len(ents))
	}
}

func TestDeclaredFilesRollbackRestoresOldAssets(t *testing.T) {
	e := newEnv(t, "", "")
	spec := e.withFiles("runner")
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if err := e.deploy(e.buildWith(v, v+"\n", spec, runnerTree(v)), nil); err != nil {
			t.Fatalf("%s: %v\n%s", v, err, e.out.String())
		}
	}
	runnerVersion := func() string {
		exe, err := filepath.EvalSymlinks(e.link)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(exe), "runner", "VERSION"))
		return strings.TrimSpace(string(b))
	}
	if runnerVersion() != "2.0.0" {
		t.Fatalf("after deploy: runner %q", runnerVersion())
	}
	if err := e.d.Rollback(context.Background(), "example", "", e.state, false); err != nil {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	if e.linkContent() != "1.0.0" || runnerVersion() != "1.0.0" {
		t.Fatalf("after rollback: binary %q runner %q", e.linkContent(), runnerVersion())
	}
	if b, _ := os.ReadFile(filepath.Join(e.installRoot, "2.0.0", "runner", "VERSION")); strings.TrimSpace(string(b)) != "2.0.0" {
		t.Fatal("the rolled-back-from release lost its own runner/")
	}
	// an automatic rollback relinks the old release dir with its runner/ too
	e.svc.failures = 1
	if err := e.deploy(e.buildWith("3.0.0", "3.0.0\n", spec, runnerTree("3.0.0")), nil); exitCode(err) != ExitRolledBack {
		t.Fatalf("%v", err)
	}
	if e.linkContent() != "1.0.0" || runnerVersion() != "1.0.0" {
		t.Fatalf("after auto-rollback: binary %q runner %q", e.linkContent(), runnerVersion())
	}
}

func TestDeclaredFilesDryRunListsThem(t *testing.T) {
	e := newEnv(t, "", "")
	a := e.buildWith("1.0.0", "1.0.0\n", e.withFiles("runner"), runnerTree("1.0.0"))
	before := treeSnapshot(t, filepath.Dir(e.installRoot)) + treeSnapshot(t, e.state)
	if err := e.deploy(a, func(o *DeployOpts) { o.DryRun = true }); err != nil {
		t.Fatalf("%v\n%s", err, e.out.String())
	}
	if after := treeSnapshot(t, filepath.Dir(e.installRoot)) + treeSnapshot(t, e.state); after != before {
		t.Fatalf("dry run changed the tree:\n%s\n%s", before, after)
	}
	dir := filepath.Join(e.installRoot, "1.0.0")
	mustContain(t, e.out.String(),
		"would place "+dir+"/runner/linux-amd64/exo-runner (0755)",
		"would place "+dir+"/runner/linux-amd64/exo-runner.sha256 (0644)",
		"would place "+dir+"/runner/darwin-arm64/exo-runner (0755)",
		"would place "+dir+"/runner/VERSION (0444)",
		"dry-run complete: ok")
	// a missing declared path fails the dry run as well
	b := e.buildWith("1.0.0", "1.0.0\n", e.withFiles("runner"), nil)
	if err := e.deploy(b, func(o *DeployOpts) { o.DryRun = true }); exitCode(err) != ExitRefused {
		t.Fatalf("dry run with a missing path: %v", err)
	}
}
