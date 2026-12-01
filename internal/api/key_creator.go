package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/substrate/apierr"
)

// KeyCreator answers who a key counts as for self-approval and distinct approvers: the user at the
// top of its chain of creators ("user:<id>"), the offline-minted key at the root of a chain of
// key-created keys ("key:<id>"), or "" when the key itself has no creator to follow (a key minted
// offline, `cerberus identity key create`, which is its own identity).
type KeyCreator func(ctx context.Context, keyID string) (string, error)

// maxKeyChain bounds the walk from a key to the identity at the top of its creators.
const maxKeyChain = 16

// keyCreatedBy reads one key's created_by; found is false when the identity table has no such key.
type keyCreatedBy func(ctx context.Context, keyID string) (createdBy string, found bool, err error)

// resolveKeyCreator walks created_by from keyID up to the identity that made the chain. A key
// that holds cerberus.admin can mint keys (POST /api/identity/keys records created_by
// "key:<creator>"), so a key created by a key must count as whoever created that key, not as a new
// identity: otherwise one holder of cerberus.admin and cerberus.approve could mint itself second
// approvers and approve its own requests with self-approval off. The walk ends at a "user:" creator
// (that user) or at a key with no creator to follow (that root key, "key:<id>", unless it is keyID
// itself, which answers ""). A link the table does not have, a loop, or a chain deeper than
// maxKeyChain is an error, so the request fails closed instead of counting the key as someone new.
func resolveKeyCreator(ctx context.Context, keyID string, lookup keyCreatedBy) (string, error) {
	seen := map[string]bool{keyID: true}
	cur := keyID
	for depth := 0; depth < maxKeyChain; depth++ {
		by, found, err := lookup(ctx, cur)
		if err != nil {
			return "", fmt.Errorf("read the creator of key %s: %w", cur, err)
		}
		if !found {
			if cur == keyID {
				return "", nil
			}
			return "", fmt.Errorf("key %s descends from key %s, which the identity table does not have", keyID, cur)
		}
		by = strings.TrimSpace(by)
		switch {
		case strings.HasPrefix(by, "user:"):
			return by, nil
		case strings.HasPrefix(by, "key:"):
			next := strings.TrimSpace(strings.TrimPrefix(by, "key:"))
			if next == "" {
				return "", fmt.Errorf("key %s names an empty creator key", cur)
			}
			if seen[next] {
				return "", fmt.Errorf("the creators of key %s loop at key %s", keyID, next)
			}
			seen[next] = true
			cur = next
		default:
			if cur == keyID {
				return "", nil
			}
			return "key:" + cur, nil
		}
	}
	return "", fmt.Errorf("the creators of key %s go deeper than %d keys", keyID, maxKeyChain)
}

// StoreKeyCreator reads a key's chain of creators from the identity module's table
// (identity_credentials, created_by), as StoreLiveKeys reads the live keys.
func StoreKeyCreator(st *store.Store) KeyCreator {
	lookup := func(ctx context.Context, keyID string) (string, bool, error) {
		var by sql.NullString
		err := st.QueryRowContext(ctx, `SELECT created_by FROM identity_credentials WHERE id = ?`, keyID).Scan(&by)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "", false, nil
		case err != nil:
			return "", false, err
		}
		return by.String, true, nil
	}
	return func(ctx context.Context, keyID string) (string, error) {
		return resolveKeyCreator(ctx, keyID, lookup)
	}
}

type keyCreatorKey struct{}

// stampKeyCreator puts on the request the user who created the caller's API key, for a caller
// authenticated with a key (or a token minted from one) whose principal does not name its
// creator: GateContext attributes the caller to that user (gate Principal.Parent), so a person
// and their own keys are one identity for self-approval and distinct approvers. A creator that
// cannot be read fails the request closed rather than count the key as someone else.
func (a *API) stampKeyCreator(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := principalFrom(r)
		keyID, isKey := strings.CutPrefix(p.ID, "key:")
		if a.o.KeyCreator == nil || !ok || !isKey || strings.HasPrefix(p.Parent, "user:") {
			next(w, r)
			return
		}
		creator, err := a.o.KeyCreator(r.Context(), keyID)
		if err != nil {
			apierr.Write(w, http.StatusServiceUnavailable, "identity_unavailable", "the identity behind this API key could not be read, so nothing was done; retry", nil)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), keyCreatorKey{}, creator)))
	}
}
