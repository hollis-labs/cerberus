package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// releaseFile is one entry of a target's declared files, resolved in the extracted tarball.
// Rel is slash-separated and relative to both the tarball top dir and the release dir.
type releaseFile struct {
	Rel  string
	Src  string
	Mode os.FileMode // permission bits as installed (tarball mode, group/other write masked)
	Dir  bool
}

// installMode is the mode a declared file is installed with: its own permission bits with
// group/other write removed (setuid, setgid and sticky are never kept).
func installMode(m os.FileMode) os.FileMode { return m.Perm() &^ 0o022 }

// collectReleaseFiles resolves the target's declared files inside top (the extracted tarball's
// top dir). It refuses unsafe paths, a missing path, symlinks anywhere on the way to or inside a
// declared tree, and anything that is not a regular file or a directory. Nothing is written.
func collectReleaseFiles(top string, decl []File) ([]releaseFile, error) {
	var out []releaseFile
	seen := map[string]bool{}
	for _, f := range decl {
		rel, err := validateFilePath(f.Path)
		if err != nil {
			return nil, fmt.Errorf("files: %v", err)
		}
		// Every ancestor inside the tarball must be a real directory, not a symlink.
		parts := strings.Split(rel, "/")
		for i := 1; i < len(parts); i++ {
			anc := strings.Join(parts[:i], "/")
			fi, err := os.Lstat(filepath.Join(top, filepath.FromSlash(anc)))
			if err != nil {
				return nil, fmt.Errorf("files: %q is not in the tarball (%s missing)", f.Path, anc)
			}
			if !fi.IsDir() {
				return nil, fmt.Errorf("files: %q: %s is %s, not a directory", f.Path, anc, kindOf(fi.Mode()))
			}
		}
		root := filepath.Join(top, filepath.FromSlash(rel))
		fi, err := os.Lstat(root)
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("files: %q is not in the tarball", f.Path)
		}
		if err != nil {
			return nil, fmt.Errorf("files: %v", err)
		}
		if !fi.IsDir() {
			if err := checkEntry(top, root, fi.Mode()); err != nil {
				return nil, err
			}
			out = append(out, releaseFile{Rel: rel, Src: root, Mode: installMode(fi.Mode())})
			continue
		}
		err = filepath.WalkDir(root, func(p string, de fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			info, err := de.Info() // Lstat semantics: WalkDir never follows links
			if err != nil {
				return err
			}
			r, err := filepath.Rel(top, p)
			if err != nil {
				return err
			}
			r = filepath.ToSlash(r)
			if err := checkEntry(top, p, info.Mode()); err != nil {
				return err
			}
			if seen[r] {
				return nil
			}
			seen[r] = true
			out = append(out, releaseFile{Rel: r, Src: p, Mode: installMode(info.Mode()), Dir: info.IsDir()})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Rel < out[j].Rel })
	return out, nil
}

// checkEntry accepts regular files and directories; a symlink is refused, and the message
// says when its target would leave the tarball.
func checkEntry(top, p string, m os.FileMode) error {
	rel, _ := filepath.Rel(top, p)
	switch {
	case m.IsRegular(), m.IsDir():
		return nil
	case m&os.ModeSymlink != 0:
		tg, _ := os.Readlink(p)
		abs := tg
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(filepath.Dir(p), tg)
		}
		if r, err := filepath.Rel(top, abs); err != nil || !filepath.IsLocal(r) {
			return fmt.Errorf("files: %s is a symlink to %q, outside the tarball: refused", filepath.ToSlash(rel), tg)
		}
		return fmt.Errorf("files: %s is a symlink (to %q): symlinks are refused", filepath.ToSlash(rel), tg)
	}
	return fmt.Errorf("files: %s is %s: only regular files and directories are installed", filepath.ToSlash(rel), kindOf(m))
}

func kindOf(m os.FileMode) string {
	switch {
	case m.IsRegular():
		return "a regular file"
	case m.IsDir():
		return "a directory"
	case m&os.ModeSymlink != 0:
		return "a symlink"
	case m&os.ModeNamedPipe != 0:
		return "a named pipe"
	case m&os.ModeSocket != 0:
		return "a socket"
	case m&os.ModeDevice != 0:
		return "a device"
	}
	return "an unsupported file type"
}

// sameRelease reports whether dest already holds exactly this release: the identical binary and,
// besides it and fleet-install's own deploy.yaml and build-info.json, exactly the declared files
// with the same sha256 and mode. A target without files compares the binary alone, as before.
func sameRelease(dest, binary, binSrc string, extra []releaseFile) bool {
	a, _ := SHA256File(filepath.Join(dest, binary))
	b, _ := SHA256File(binSrc)
	if a == "" || a != b {
		return false
	}
	want := map[string]releaseFile{}
	for _, f := range extra {
		want[f.Rel] = f
	}
	got := 0
	same := true
	err := filepath.WalkDir(dest, func(p string, de fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if p == dest {
			return nil
		}
		r, _ := filepath.Rel(dest, p)
		r = filepath.ToSlash(r)
		if r == binary || reservedReleaseNames[r] {
			return nil
		}
		w, ok := want[r]
		info, err := de.Info()
		if !ok || err != nil || w.Dir != info.IsDir() {
			same = false
			return fs.SkipAll
		}
		got++
		if w.Dir {
			return nil
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != w.Mode {
			same = false
			return fs.SkipAll
		}
		x, _ := SHA256File(p)
		y, _ := SHA256File(w.Src)
		if x == "" || x != y {
			same = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && same && got == len(want)
}

func countFiles(files []releaseFile) int {
	n := 0
	for _, f := range files {
		if !f.Dir {
			n++
		}
	}
	return n
}
