package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/hollis-labs/libs/core/store"
)

// AllTargets is the pause_state target that pauses everything (old: the file "paused").
const AllTargets = "*"

// SetPaused records target as paused at now, or clears it. Pausing an already paused target
// keeps its first paused_at.
func SetPaused(ctx context.Context, st *store.Store, target string, paused bool, now time.Time) error {
	if target == "" {
		return errors.New("pause: empty target")
	}
	return st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		if !paused {
			_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`DELETE FROM pause_state WHERE target = ?`), target)
			return err
		}
		_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO pause_state (target, paused_at) VALUES (?, ?) ON CONFLICT (target) DO NOTHING`),
			target, now.UTC().Unix())
		return err
	})
}

// Paused reports whether target is paused, either itself or through AllTargets.
func Paused(ctx context.Context, st *store.Store, target string) (bool, error) {
	var n int
	err := st.Reader().QueryRowContext(ctx, st.Dialect().Rebind(`SELECT COUNT(*) FROM pause_state WHERE target IN (?, ?)`), target, AllTargets).Scan(&n)
	return n > 0, err
}

// PausedTargets lists every paused target, sorted.
func PausedTargets(ctx context.Context, st *store.Store) ([]string, error) {
	rows, err := st.Reader().QueryContext(ctx, st.Dialect().Rebind(`SELECT target FROM pause_state ORDER BY target`))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SetApplied records the digest resourceID was just applied with. An unchanged digest is
// left as it is.
func SetApplied(ctx context.Context, st *store.Store, resourceID, digest string, now time.Time) error {
	if resourceID == "" || digest == "" {
		return errors.New("applied definition: empty resource id or digest")
	}
	return st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO applied_definitions (resource_id, digest, applied_at) VALUES (?, ?, ?)
ON CONFLICT (resource_id) DO UPDATE SET digest = excluded.digest, applied_at = excluded.applied_at
WHERE applied_definitions.digest <> excluded.digest`), resourceID, digest, now.UTC().Unix())
		return err
	})
}

// Applied is the digest resourceID was last applied with, if any.
func Applied(ctx context.Context, st *store.Store, resourceID string) (string, bool, error) {
	var d string
	err := st.Reader().QueryRowContext(ctx, st.Dialect().Rebind(`SELECT digest FROM applied_definitions WHERE resource_id = ?`), resourceID).Scan(&d)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return d, err == nil, err
}

// DeleteApplied removes any recorded applied digest for resourceID.
func DeleteApplied(ctx context.Context, st *store.Store, resourceID string) error {
	if resourceID == "" {
		return errors.New("applied definition: empty resource id")
	}
	return st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`DELETE FROM applied_definitions WHERE resource_id = ?`), resourceID)
		return err
	})
}

// AppliedCount is how many resources have an applied digest.
func AppliedCount(ctx context.Context, st *store.Store) (int, error) {
	var n int
	err := st.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM applied_definitions`).Scan(&n)
	return n, err
}

// AppliedKey is the recorded fingerprint of the key applied digests are keyed with, if any.
func AppliedKey(ctx context.Context, st *store.Store) (string, bool, error) {
	var fp string
	err := st.Reader().QueryRowContext(ctx, `SELECT fingerprint FROM applied_digest_key WHERE id = 1`).Scan(&fp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return fp, err == nil, err
}

// SetAppliedKey records the fingerprint of the key applied digests are keyed with.
func SetAppliedKey(ctx context.Context, st *store.Store, fingerprint string, now time.Time) error {
	if fingerprint == "" {
		return errors.New("applied digest key: empty fingerprint")
	}
	return st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO applied_digest_key (id, fingerprint, recorded_at) VALUES (1, ?, ?)
ON CONFLICT (id) DO UPDATE SET fingerprint = excluded.fingerprint, recorded_at = excluded.recorded_at`), fingerprint, now.UTC().Unix())
		return err
	})
}

// Receipt is one credential-issuance lifecycle record. References name file:// paths, never
// values.
type Receipt struct {
	IssuanceID    string
	State         string
	Connector     string
	Operation     string
	BindingDigest string
	References    map[string]string
	At            time.Time
}

// ErrReceiptExists means the issuance already has a receipt for that state: a receipt is
// written once, as the old create-once files were.
var ErrReceiptExists = errors.New("credential issuance receipt already recorded for this state")

// RecordReceipt writes r once.
func RecordReceipt(ctx context.Context, st *store.Store, r Receipt) error {
	if r.IssuanceID == "" || r.State == "" {
		return errors.New("credential issuance receipt: empty id or state")
	}
	refs := r.References
	if refs == nil {
		refs = map[string]string{}
	}
	data, err := json.Marshal(refs)
	if err != nil {
		return fmt.Errorf("credential issuance receipt: %w", err)
	}
	err = st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		_, execErr := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO credential_issuance_receipts
(issuance_id, state, connector, operation, binding_digest, refs, at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
			r.IssuanceID, r.State, r.Connector, r.Operation, r.BindingDigest, string(data),
			r.At.UTC().Format(time.RFC3339Nano))
		return execErr
	})
	if store.IsUniqueViolation(err) {
		return ErrReceiptExists
	}
	return err
}

// stateOrder is the lifecycle order receipts are returned in.
var stateOrder = map[string]int{"preparing": 0, "prepared": 1, "dispatching": 2, "completed": 3, "uncertain": 3}

// Receipts returns an issuance's receipts in lifecycle order.
func Receipts(ctx context.Context, st *store.Store, issuanceID string) ([]Receipt, error) {
	out, err := queryReceipts(ctx, st, `SELECT issuance_id, state, connector, operation, binding_digest, refs, at
FROM credential_issuance_receipts WHERE issuance_id = ?`, issuanceID)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return stateOrder[out[i].State] < stateOrder[out[j].State] })
	return out, nil
}

// ReceiptsAll returns every receipt of every issuance: by issuance id, then in lifecycle order
// (export-legacy writes them back as the old build's files).
func ReceiptsAll(ctx context.Context, st *store.Store) ([]Receipt, error) {
	out, err := queryReceipts(ctx, st, `SELECT issuance_id, state, connector, operation, binding_digest, refs, at
FROM credential_issuance_receipts ORDER BY issuance_id, state`)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IssuanceID != out[j].IssuanceID {
			return out[i].IssuanceID < out[j].IssuanceID
		}
		return stateOrder[out[i].State] < stateOrder[out[j].State]
	})
	return out, nil
}

func queryReceipts(ctx context.Context, st *store.Store, query string, args ...any) ([]Receipt, error) {
	rows, err := st.Reader().QueryContext(ctx, st.Dialect().Rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Receipt
	for rows.Next() {
		var r Receipt
		var refs, at string
		if scanErr := rows.Scan(&r.IssuanceID, &r.State, &r.Connector, &r.Operation, &r.BindingDigest, &refs, &at); scanErr != nil {
			return nil, scanErr
		}
		if jsonErr := json.Unmarshal([]byte(refs), &r.References); jsonErr != nil {
			return nil, fmt.Errorf("credential issuance %s %s: refs: %w", r.IssuanceID, r.State, jsonErr)
		}
		var parseErr error
		if r.At, parseErr = time.Parse(time.RFC3339Nano, at); parseErr != nil {
			return nil, fmt.Errorf("credential issuance %s %s: at: %w", r.IssuanceID, r.State, parseErr)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ErrAppliedNotEmpty is ImportApplied's refusal of a store that already holds applied digests
// or a digest-key fingerprint: an import fills a new store, never merges into a used one.
var ErrAppliedNotEmpty = errors.New("applied digests: the store already holds applied digests or a digest-key fingerprint")

// ImportApplied records the old build's applied digests (runtime/applied.json, resource id to
// digest, verbatim) and the fingerprint of the key they were made with, in ONE transaction: a
// store never holds migrated digests without the fingerprint that says which key they need
// (supervise.OpenAppliedKey refuses a start on a key with another fingerprint). Every digest gets
// applied_at at. The store must hold neither digests nor a fingerprint yet.
func ImportApplied(ctx context.Context, st *store.Store, digests map[string]string, fingerprint string, at time.Time) error {
	if fingerprint == "" {
		return errors.New("applied digests: empty key fingerprint")
	}
	ids := make([]string, 0, len(digests))
	for id, d := range digests {
		if id == "" || d == "" {
			return fmt.Errorf("applied digests: empty resource id or digest (%q)", id)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return st.WriteTx(ctx, func(ctx context.Context, tx store.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM applied_definitions) + (SELECT COUNT(*) FROM applied_digest_key)`).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrAppliedNotEmpty
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO applied_definitions (resource_id, digest, applied_at) VALUES (?, ?, ?)`),
				id, digests[id], at.UTC().Unix()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, tx.Dialect().Rebind(`INSERT INTO applied_digest_key (id, fingerprint, recorded_at) VALUES (1, ?, ?)`),
			fingerprint, at.UTC().Unix())
		return err
	})
}

// AppliedAll returns every applied digest by resource id.
func AppliedAll(ctx context.Context, st *store.Store) (map[string]string, error) {
	rows, err := st.Reader().QueryContext(ctx, `SELECT resource_id, digest FROM applied_definitions ORDER BY resource_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, d string
		if err := rows.Scan(&id, &d); err != nil {
			return nil, err
		}
		out[id] = d
	}
	return out, rows.Err()
}
