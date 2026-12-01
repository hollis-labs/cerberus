package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ghFake answers gh run list/download for run 77 like the real gh: download writes the
// artifact's files one by one (slowly, so concurrent runs overlap) and refuses to overwrite.
func ghFake(a artifact, sha string) func(name string, args []string) (string, error, bool) {
	return func(name string, args []string) (string, error, bool) {
		line := name + " " + strings.Join(args, " ")
		switch {
		case strings.HasPrefix(line, "gh run list"):
			return `[{"databaseId":77,"headSha":"` + sha + `","conclusion":"success","status":"completed"}]`, nil, true
		case strings.HasPrefix(line, "gh run download 77"):
			dir := args[len(args)-1]
			for _, f := range []string{a.Tarball, a.Sums, a.BuildInfo} {
				p := filepath.Join(dir, filepath.Base(f))
				if _, err := os.Stat(p); err == nil {
					return "", fmt.Errorf("error extracting zip archive: %s: file exists", filepath.Base(f)), true
				}
				b, _ := os.ReadFile(f)
				if err := os.WriteFile(p, b, 0o644); err != nil {
					return "", err, true
				}
				time.Sleep(5 * time.Millisecond)
			}
			return "", nil, true
		}
		return "", nil, false
	}
}

// Concurrent fetches of one run into one shared cache dir all succeed and agree; no temp dirs
// are left behind.
func TestConcurrentFetchSharedCache(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	a := buildArtifact(t, buildOpts{Version: "1.0.0", Binary: "1.0.0\n", Spec: "x"})
	cache := t.TempDir()
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	got := make([]string, n)
	for i := 0; i < n; i++ {
		d, fr, _ := newDeps(t) // one Deps per run, like separate processes
		fr.handler = ghFake(a, sha)
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f, err := d.Fetch(context.Background(), "example", Source{Commit: sha, Repo: "hollis-labs/example",
				Workflow: "build.yml", Artifact: "{app}-{sha12}", CacheDir: cache, Platform: "linux/amd64"})
			errs[i] = err
			if f != nil {
				got[i] = f.Tarball
			}
		}(i)
	}
	wg.Wait()
	want := filepath.Join(cache, "example", "run-77", filepath.Base(a.Tarball))
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Errorf("fetch %d: %v", i, errs[i])
		} else if got[i] != want {
			t.Errorf("fetch %d: tarball %s, want %s", i, got[i], want)
		}
	}
	if err := verifyCacheDir(filepath.Join(cache, "example", "run-77")); err != nil {
		t.Fatalf("cache dir: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(cache, "example"))
	if len(ents) != 1 {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("cache holds %v, want only run-77", names)
	}
}

// An interrupted older download (an incomplete run dir) is replaced, not trusted.
func TestFetchReplacesIncompleteCacheDir(t *testing.T) {
	sha := strings.Repeat("ab", 20)
	a := buildArtifact(t, buildOpts{Version: "1.0.0", Binary: "1.0.0\n", Spec: "x"})
	cache := t.TempDir()
	final := filepath.Join(cache, "example", "run-77")
	os.MkdirAll(final, 0o700)
	b, _ := os.ReadFile(a.Sums)
	os.WriteFile(filepath.Join(final, "SHA256SUMS"), b, 0o644) // sums but no tarball
	d, fr, _ := newDeps(t)
	fr.handler = ghFake(a, sha)
	f, err := d.Fetch(context.Background(), "example", Source{Commit: sha, Repo: "hollis-labs/example",
		Workflow: "build.yml", Artifact: "{app}-{sha12}", CacheDir: cache, Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Tarball != filepath.Join(final, filepath.Base(a.Tarball)) || verifyCacheDir(final) != nil {
		t.Fatalf("tarball %s", f.Tarball)
	}
	if ents, _ := os.ReadDir(filepath.Join(cache, "example")); len(ents) != 1 {
		t.Fatalf("leftovers: %d entries", len(ents))
	}
}
