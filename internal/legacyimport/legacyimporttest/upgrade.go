package legacyimporttest

import (
	"database/sql"
	"testing"

	_ "modernc.org/sqlite" // the old database is SQLite
)

// The old build's host_samples migrations after the fixture's (main's
// internal/store/sqlite/migrations, #127 and #128), verbatim.
const (
	oldMigration009 = `-- Nullable additions preserve the difference between old samples and idle CPUs.
ALTER TABLE host_samples ADD COLUMN cpu_percent REAL;
ALTER TABLE host_samples ADD COLUMN mounts TEXT;
ALTER TABLE host_samples ADD COLUMN mem_available_unknown INTEGER;`
	oldMigration010 = `-- Nullable: legacy rows (plugins that predate the probe marker) stay NULL.
ALTER TABLE host_samples ADD COLUMN probe_version INTEGER;`
)

// UpgradeOldDB brings the fixture's main.db at path (main's migrations up to 008) to top (9 or
// 10) as the old build's own migrator does: the migrations, then their schema_migrations rows.
// The existing rows keep NULL in the new columns; box-1's samples then get the values a build at
// that version writes (box-2's stay NULL, as a host whose probe predates them), so a test sees
// both kinds of row carried.
func UpgradeOldDB(t testing.TB, path string, top int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must(t, err)
	defer func() { _ = db.Close() }()
	stmts := []string{oldMigration009, `INSERT INTO schema_migrations (version, applied_at) VALUES (9, '2026-11-20T00:00:00Z')`,
		`UPDATE host_samples SET cpu_percent = 12.5, mounts = '[{"mount":"/","used":1024,"total":4096}]', mem_available_unknown = 0 WHERE host = 'box-1'`}
	if top >= 10 {
		stmts = append(stmts, oldMigration010, `INSERT INTO schema_migrations (version, applied_at) VALUES (10, '2026-11-21T00:00:00Z')`,
			`UPDATE host_samples SET probe_version = 1 WHERE host = 'box-1'`)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("upgrade the old main.db to %d: %s: %v", top, s, err)
		}
	}
}
