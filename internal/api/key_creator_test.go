package api

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hollis-labs/libs/core/store"
)

// chainLookup is an identity table as a map of key id to created_by.
func chainLookup(table map[string]string, fail string) keyCreatedBy {
	return func(_ context.Context, keyID string) (string, bool, error) {
		if keyID == fail {
			return "", false, errors.New("table unreadable")
		}
		by, ok := table[keyID]
		return by, ok, nil
	}
}

// A key created by another key counts as whoever is at the top of its chain of creators, never as
// a new identity (review of #139, B1); a link the table lacks, a loop or a too-deep chain fails.
func TestResolveKeyCreatorFollowsKeyCreatedKeys(t *testing.T) {
	table := map[string]string{
		"k_user":    "user:u1",
		"k_child":   "key:k_user",
		"k_grand":   "key:k_child",
		"k_root":    "",
		"k_offline": "offline",
		"k_rootkid": "key:k_root",
		"k_offkid":  "key:k_offline",
		"k_gone":    "key:k_missing",
		"k_loopa":   "key:k_loopb",
		"k_loopb":   "key:k_loopa",
		"k_self":    "key:k_self",
		"k_empty":   "key:",
		"k_badread": "key:k_unreadable",
	}
	deep := "k_deep0"
	for i := 0; i < maxKeyChain+2; i++ {
		table["k_deep"+itoa(i)] = "key:k_deep" + itoa(i+1)
	}
	table["k_deep"+itoa(maxKeyChain+2)] = "user:u9"
	lookup := chainLookup(table, "k_unreadable")
	for _, c := range []struct{ key, want, err string }{
		{key: "k_user", want: "user:u1"},
		{key: "k_child", want: "user:u1"},
		{key: "k_grand", want: "user:u1"},
		{key: "k_root", want: ""},
		{key: "k_offline", want: ""},
		{key: "k_rootkid", want: "key:k_root"},
		{key: "k_offkid", want: "key:k_offline"},
		{key: "k_unknown", want: ""},
		{key: "k_gone", err: "does not have"},
		{key: "k_loopa", err: "loop"},
		{key: "k_self", err: "loop"},
		{key: "k_empty", err: "empty creator"},
		{key: "k_badread", err: "table unreadable"},
		{key: deep, err: "deeper than"},
	} {
		got, err := resolveKeyCreator(context.Background(), c.key, lookup)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: got %q, %v; want an error with %q", c.key, got, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: got %q, %v; want %q", c.key, got, err, c.want)
		}
	}
}

func itoa(i int) string {
	const digits = "0123456789"
	if i < 10 {
		return digits[i : i+1]
	}
	return itoa(i/10) + digits[i%10:i%10+1]
}

// StoreKeyCreator walks the identity module's own table.
func TestStoreKeyCreatorWalksTheIdentityTable(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, store.Config{Driver: store.DriverSQLite, SQLite: store.SQLiteConfig{Path: filepath.Join(t.TempDir(), "id.db")}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.ExecContext(ctx, `CREATE TABLE identity_credentials (id TEXT PRIMARY KEY, created_by TEXT)`); err != nil {
		t.Fatal(err)
	}
	for id, by := range map[string]string{"k_user": "user:u1", "k_child": "key:k_user", "k_grand": "key:k_child", "k_root": "", "k_rootkid": "key:k_root", "k_gone": "key:k_missing"} {
		if _, err := st.ExecContext(ctx, `INSERT INTO identity_credentials (id, created_by) VALUES (?, ?)`, id, by); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ExecContext(ctx, `INSERT INTO identity_credentials (id, created_by) VALUES ('k_null', NULL)`); err != nil {
		t.Fatal(err)
	}
	creator := StoreKeyCreator(st)
	for key, want := range map[string]string{"k_grand": "user:u1", "k_rootkid": "key:k_root", "k_root": "", "k_null": "", "k_absent": ""} {
		if got, err := creator(ctx, key); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", key, got, err, want)
		}
	}
	if got, err := creator(ctx, "k_gone"); err == nil {
		t.Errorf("k_gone: got %q with no error; a missing link must fail closed", got)
	}
}
