package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func releaseFixture(t *testing.T, root, name string, age int) Release {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app"), []byte(name), 0755); err != nil {
		t.Fatal(err)
	}
	return Release{Version: name, Dir: name, InstalledAt: time.Date(2026, 1, 1, 0, age, 0, 0, time.UTC).Format(time.RFC3339)}
}

func TestPruneNewestAndProtectedOutsideLimit(t *testing.T) {
	root := t.TempDir()
	var rs []Release
	for i := 0; i < 10; i++ {
		rs = append(rs, releaseFixture(t, root, fmt.Sprintf("v%d", i), i))
	}
	link := filepath.Join(t.TempDir(), "app")
	// Relative, indirect live link; state still claims v1 is current.
	alias := filepath.Join(root, "live-alias")
	if err := os.Symlink("../v0/app", filepath.Join(root, "v3", "relay")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("v3/relay", alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(alias, link); err != nil {
		t.Fatal(err)
	}
	rs[1].Links = map[string]string{link: filepath.Join(root, "v1", "app")}
	// Deliberately unordered, duplicated history. Newest means install time, not name/order.
	st := &State{Current: &rs[1], Previous: &rs[2], History: []Release{rs[3], rs[1], rs[9], rs[6], rs[0], rs[2], rs[8], rs[5], rs[4], rs[7], rs[9]}}
	releaseFixture(t, root, "unrecorded-manual", 0)
	removed, err := prune(root, st, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(removed, []string{"v4"}) {
		t.Fatalf("removed %v", removed)
	}
	for i := 0; i < 10; i++ {
		if got := fileExists(filepath.Join(root, fmt.Sprintf("v%d", i))); got != (i != 4) {
			t.Errorf("v%d present=%v", i, got)
		}
	}
	if !fileExists(filepath.Join(root, "unrecorded-manual")) {
		t.Fatal("deleted unknown release")
	}
	if len(st.History) != 9 {
		t.Fatalf("history: %v", st.History)
	}
}

func TestPruneLegacyPreviousAndInspectionFailure(t *testing.T) {
	root := t.TempDir()
	old := releaseFixture(t, root, "old", 1)
	current := releaseFixture(t, root, "current", 2)
	link := filepath.Join(t.TempDir(), "app")
	previous := &Release{Version: "legacy", Links: map[string]string{link: filepath.Join(root, "old", "app")}}
	st := &State{Current: &current, Previous: previous, History: []Release{current, old}}
	if _, err := prune(root, st, 1); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(root, "old")) {
		t.Fatal("deleted legacy previous")
	}
	st.Previous = nil
	if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
		t.Fatal(err)
	}
	current.Links = map[string]string{link: filepath.Join(root, "current", "app")}
	if _, err := prune(root, st, 1); err == nil {
		t.Fatal("broken live link must refuse pruning")
	}
	if !fileExists(filepath.Join(root, "old")) {
		t.Fatal("pruned after inspection failure")
	}
}

func TestDeployStaleStatePreservesActualPrevious(t *testing.T) {
	e := newEnv(t, "", "")
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0"} {
		if err := e.deploy(e.build(v), nil); err != nil {
			t.Fatal(err)
		}
	}
	st, err := LoadState(e.installRoot)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a manual relink back to an old recorded release, leaving state stale.
	// Use the actual binary basename from recorded state rather than a fixture assumption.
	for link, target := range st.Current.Links {
		if err := flipLink(link, filepath.Join(e.installRoot, "1.0.0", filepath.Base(target))); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.deploy(e.build("1.5.0"), func(o *DeployOpts) { o.KeepReleases = 1 }); err != nil {
		t.Fatal(err)
	}
	st, err = LoadState(e.installRoot)
	if err != nil {
		t.Fatal(err)
	}
	if st.Previous == nil || st.Previous.Version != "legacy" {
		t.Fatalf("previous %+v", st.Previous)
	}
	if !fileExists(filepath.Join(e.installRoot, "1.0.0")) {
		t.Fatal("manual previous pruned")
	}
	if err := e.d.Rollback(context.Background(), "example", "", e.state, false); err != nil {
		t.Fatal(err)
	}
	for link := range st.Previous.Links {
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatal(err)
		}
		if target != st.Previous.Links[link] {
			t.Fatalf("rollback target %s", target)
		}
	}
}

func TestPruneRejectsInvalidLimitAndUnsafeState(t *testing.T) {
	root := t.TempDir()
	newest := releaseFixture(t, root, "newest", 5)
	unknown := releaseFixture(t, root, "undated", 1)
	unknown.InstalledAt = ""
	st := &State{History: []Release{newest, unknown, {Dir: "../outside", InstalledAt: newest.InstalledAt}}}
	if _, err := prune(root, st, 0); err == nil {
		t.Fatal("accepted zero")
	}
	if _, err := prune(root, st, 1); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(root, "undated")) {
		t.Fatal("deleted undated release")
	}
	d, _, _ := newDeps(t)
	if got := run(context.Background(), d, []string{"deploy", "testapp", "--keep-releases", "0", "--from-file", "missing"}); got != ExitUsage {
		t.Fatalf("exit %d", got)
	}
}

func TestPruneFailedRemovalStaysInHistory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission bits")
	}
	root := t.TempDir()
	old := releaseFixture(t, root, "old", 1)
	current := releaseFixture(t, root, "current", 2)
	oldDir := filepath.Join(root, "old")
	if err := os.Chmod(oldDir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(oldDir, 0755) })
	st := &State{Current: &current, History: []Release{current, old}}
	removed, err := prune(root, st, 1)
	if err == nil || len(removed) != 0 || len(st.History) != 2 {
		t.Fatalf("removed=%v history=%v err=%v", removed, st.History, err)
	}
}

func TestPruneMissingAndSymlinkEntriesDoNotConsumeRetention(t *testing.T) {
	root := t.TempDir()
	old := releaseFixture(t, root, "old", 1)
	current := releaseFixture(t, root, "current", 2)
	missing := Release{Dir: "missing", InstalledAt: time.Date(2026, 1, 1, 0, 4, 0, 0, time.UTC).Format(time.RFC3339)}
	alias := Release{Dir: "alias", InstalledAt: time.Date(2026, 1, 1, 0, 3, 0, 0, time.UTC).Format(time.RFC3339)}
	if err := os.Symlink("current", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	st := &State{History: []Release{missing, alias, current, old}}
	removed, err := prune(root, st, 2)
	if err != nil || len(removed) != 0 || !fileExists(filepath.Join(root, "old")) {
		t.Fatalf("removed=%v err=%v", removed, err)
	}
}
