package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultKeepReleases = 5

// BackupRec is a database or file backup taken before a release was installed.
type BackupRec struct {
	Kind string `json:"kind"`
	Src  string `json:"src"`
	Dest string `json:"dest"`
}

// Release is one installed version. Links maps each symlink path to its target, so a
// rollback relinks exactly what was linked. Version "legacy" is whatever was at the
// symlink paths before fleet-install first managed them.
type Release struct {
	Version     string            `json:"version"`
	Dir         string            `json:"dir,omitempty"`
	SHA12       string            `json:"sha12,omitempty"`
	Commit      string            `json:"commit,omitempty"`
	InstalledAt string            `json:"installed_at"`
	BackupDir   string            `json:"backup_dir,omitempty"`
	Backups     []BackupRec       `json:"backups,omitempty"`
	Links       map[string]string `json:"links"`
}

type State struct {
	Schema   string    `json:"schema"`
	App      string    `json:"app"`
	Target   string    `json:"target"`
	Current  *Release  `json:"current,omitempty"`
	Previous *Release  `json:"previous,omitempty"`
	History  []Release `json:"history"`
}

func statePath(installRoot string) string {
	return filepath.Join(installRoot, ".fleet-install", "state.json")
}

func LoadState(installRoot string) (*State, error) {
	b, err := os.ReadFile(statePath(installRoot))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %v", statePath(installRoot), err)
	}
	return &s, nil
}

func SaveState(installRoot string, s *State) error {
	s.Schema = "fleet-install-state/v1"
	return writeJSONAtomic(statePath(installRoot), s)
}

func writeJSONAtomic(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", p, os.Getpid())
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Registry maps an app to its repo and install roots so rollback/status/list work
// without a tarball.
type Registry struct {
	App      string            `json:"app"`
	Repo     string            `json:"repo"`
	Artifact string            `json:"artifact_name,omitempty"`
	Workflow string            `json:"workflow,omitempty"`
	Targets  map[string]string `json:"targets"` // target id -> install_root
}

func registryPath(root, app string) string { return filepath.Join(root, "apps", app+".json") }

func LoadRegistry(root, app string) (*Registry, error) {
	b, err := os.ReadFile(registryPath(root, app))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r Registry
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

func SaveRegistry(root string, r *Registry) error {
	return writeJSONAtomic(registryPath(root, r.App), r)
}

// flipLinks atomically points every path at its target (temp symlink, then rename).
func flipLinks(links map[string]string) error {
	paths := make([]string, 0, len(links))
	for p := range links {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if err := flipLink(p, links[p]); err != nil {
			return err
		}
	}
	return nil
}

func flipLink(path, target string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.fleet-tmp-%d", path, os.Getpid())
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("flip %s: %v", path, err)
	}
	return nil
}

// captureExisting records what is at path before the first flip and, for a regular
// file, keeps a copy at <path>.pre-fleet-install so it can be restored. Returns the
// target a rollback should relink ("" when nothing was there).
func captureExisting(path string) (string, error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(path), t)
		}
		return t, nil
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s exists and is not a file or symlink", path)
	}
	keep := path + ".pre-fleet-install"
	if _, err := os.Lstat(keep); err == nil {
		return keep, nil
	}
	if err := os.Link(path, keep); err != nil {
		if err := copyFile(path, keep, fi.Mode().Perm()); err != nil {
			return "", err
		}
	}
	return keep, nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// placeVersion installs files into <installRoot>/<dir>/ via a staging dir and rename.
// files maps destination name -> source path; the binary is mode 0755. extra are the
// target's declared files (files:), staged at their relative paths with their own modes.
// When dir already holds the identical binary and identical declared files, nothing is
// done and installed is false.
func placeVersion(installRoot, dir, binary string, files map[string]string, extra []releaseFile) (installed bool, err error) {
	dest := filepath.Join(installRoot, dir)
	if fileExists(filepath.Join(dest, binary)) && sameRelease(dest, binary, files[binary], extra) {
		return false, nil // identical release already in place
	}
	stage := filepath.Join(installRoot, ".fleet-install", fmt.Sprintf("stage-%d", os.Getpid()))
	_ = os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return false, err
	}
	defer os.RemoveAll(stage)
	for name, src := range files {
		mode := os.FileMode(0o644)
		if name == binary {
			mode = 0o755
		}
		if err := copyFile(src, filepath.Join(stage, name), mode); err != nil {
			return false, err
		}
	}
	for _, f := range extra {
		p := filepath.Join(stage, filepath.FromSlash(f.Rel))
		if f.Dir {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return false, err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return false, err
		}
		if err := copyFile(f.Src, p, f.Mode); err != nil {
			return false, err
		}
		if err := os.Chmod(p, f.Mode); err != nil { // exact mode, whatever the umask
			return false, err
		}
	}
	if !fileExists(dest) {
		return true, os.Rename(stage, dest)
	}
	// Replace an existing dir of the same name: move it aside, move the stage in, then remove it.
	old := filepath.Join(installRoot, ".fleet-install", fmt.Sprintf("replaced-%d", os.Getpid()))
	_ = os.RemoveAll(old)
	if err := os.Rename(dest, old); err != nil {
		return false, err
	}
	if err := os.Rename(stage, dest); err != nil {
		_ = os.Rename(old, dest)
		return false, err
	}
	_ = os.RemoveAll(old)
	return true, nil
}

// prune only removes recorded releases. Unknown directories are never candidates.
// Live links and rollback targets are protected in addition to the newest N unique
// releases by install time (stable history order breaks ties). Inspection failures
// refuse pruning; failed removals remain in history for a later retry.
func prune(installRoot string, s *State, count int) ([]string, error) {
	if count < 1 {
		return nil, fmt.Errorf("keep-releases must be positive")
	}
	root, err := filepath.EvalSymlinks(installRoot)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	protect := func(target string) error {
		path, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		// Protect every release traversed by a symlink chain, not just its final
		// target: removing an intermediate release would also break the live link.
		for hops := 0; hops < 255; hops++ {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if rel != "." && filepath.IsLocal(rel) {
				keep[strings.Split(rel, string(filepath.Separator))[0]] = true
			}
			parts := strings.Split(strings.TrimPrefix(path, string(filepath.Separator)), string(filepath.Separator))
			prefix := string(filepath.Separator)
			followed := false
			for i, part := range parts {
				prefix = filepath.Join(prefix, part)
				fi, err := os.Lstat(prefix)
				if err != nil {
					return err
				}
				if fi.Mode()&os.ModeSymlink == 0 {
					continue
				}
				next, err := os.Readlink(prefix)
				if err != nil {
					return err
				}
				if !filepath.IsAbs(next) {
					next = filepath.Join(filepath.Dir(prefix), next)
				}
				path = filepath.Join(append([]string{next}, parts[i+1:]...)...)
				followed = true
				break
			}
			if !followed {
				return nil
			}
		}
		return fmt.Errorf("too many symlinks resolving %s", target)
	}
	links := map[string]bool{}
	for _, r := range []*Release{s.Current, s.Previous} {
		if r == nil {
			continue
		}
		keep[r.Dir] = true
		for p, target := range r.Links {
			links[p] = true
			if err := protect(target); err != nil {
				return nil, fmt.Errorf("protect rollback target %s: %w", target, err)
			}
		}
	}
	for _, r := range s.History {
		for p := range r.Links {
			links[p] = true
		}
	}
	for p := range links {
		if _, err := os.Lstat(p); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := protect(p); err != nil {
			return nil, fmt.Errorf("inspect live link %s: %w", p, err)
		}
	}
	history := append([]Release(nil), s.History...)
	sort.SliceStable(history, func(i, j int) bool {
		a, _ := time.Parse(time.RFC3339Nano, history[i].InstalledAt)
		b, _ := time.Parse(time.RFC3339Nano, history[j].InstalledAt)
		return a.After(b)
	})
	seen := map[string]bool{}
	var kept []Release
	var removed []string
	var failures []error
	newest := 0
	for _, r := range history {
		if r.Dir == "" {
			kept = append(kept, r)
			continue
		}
		if seen[r.Dir] {
			continue
		}
		seen[r.Dir] = true
		// Malformed or undated state must not authorize deletion.
		_, dateErr := time.Parse(time.RFC3339Nano, r.InstalledAt)
		if filepath.Base(r.Dir) != r.Dir || strings.HasPrefix(r.Dir, ".") || dateErr != nil {
			kept = append(kept, r)
			continue
		}
		path := filepath.Join(root, r.Dir)
		fi, err := os.Lstat(path)
		if err == nil && !fi.IsDir() {
			kept = append(kept, r)
			continue
		}
		if err != nil && !os.IsNotExist(err) {
			kept = append(kept, r)
			failures = append(failures, err)
			continue
		}
		if os.IsNotExist(err) {
			kept = append(kept, r)
			continue // missing state entries do not consume a retention slot
		}
		newest++
		if newest <= count || keep[r.Dir] {
			kept = append(kept, r)
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			kept = append(kept, r)
			failures = append(failures, err)
			continue
		}
		removed = append(removed, r.Dir)
	}
	s.History = kept
	return removed, errors.Join(failures...)
}

// writeDropins writes unit drop-ins idempotently; it reports whether any file changed.
func (d *Deps) writeDropins(t *Target, dry bool) (bool, error) {
	changed := false
	for _, dp := range t.UnitDropins {
		name := dp.Name
		if filepath.Ext(name) != ".conf" {
			name += ".conf"
		}
		dir := filepath.Join(d.Home, ".config", "systemd", "user", dp.Unit+".d")
		p := filepath.Join(dir, name)
		if cur, err := os.ReadFile(p); err == nil && string(cur) == dp.Content {
			d.say("dropin: %s unchanged", p)
			continue
		}
		changed = true
		if dry {
			d.say("dropin: would write %s", p)
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return changed, err
		}
		if err := os.WriteFile(p, []byte(dp.Content), 0o644); err != nil {
			return changed, err
		}
		d.say("dropin: wrote %s", p)
	}
	if changed && !dry {
		if _, err := d.Run.Run(context.Background(), "systemctl", "--user", "daemon-reload"); err != nil {
			return changed, fmt.Errorf("daemon-reload: %v", err)
		}
		d.say("dropin: systemctl --user daemon-reload")
	}
	return changed, nil
}
