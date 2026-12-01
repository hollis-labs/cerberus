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

// KeyCreator answers the user who created the API key with id ("user:<id>"), or "" when no user
// did (a key minted offline, `cerberus identity key create`).
type KeyCreator func(ctx context.Context, keyID string) (string, error)

// StoreKeyCreator reads a key's creator from the identity module's table (identity_credentials,
// created_by), as StoreLiveKeys reads the live keys.
func StoreKeyCreator(st *store.Store) KeyCreator {
	return func(ctx context.Context, keyID string) (string, error) {
		var by string
		err := st.QueryRowContext(ctx, `SELECT created_by FROM identity_credentials WHERE id = ?`, keyID).Scan(&by)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return "", nil
		case err != nil:
			return "", fmt.Errorf("read the creator of key %s: %w", keyID, err)
		}
		if !strings.HasPrefix(by, "user:") {
			return "", nil
		}
		return by, nil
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
