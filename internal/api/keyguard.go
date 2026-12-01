package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hollis-labs/libs/core/store"
	"github.com/hollis-labs/substrate/apierr"
)

// mintRoutes are the identity routes that create a machine credential with a name: the admin
// keys route, pairing codes, and a person's own keys (mounted by identity since the pin of
// 2026-11-30).
var mintRoutes = map[string]bool{"/api/identity/keys": true, "/api/identity/pairing-codes": true, "/api/identity/me/keys": true}

// LiveKey is an API key that is neither revoked nor expired.
type LiveKey struct{ ID, Name string }

// LiveKeyLister lists the live API keys.
type LiveKeyLister func(ctx context.Context) ([]LiveKey, error)

// StoreLiveKeys lists the live keys in the identity module's table. The identity module serves
// no list but its HTTP route, so this reads the table (id, name, expires_at, revoked_at) itself.
func StoreLiveKeys(st *store.Store) LiveKeyLister {
	return func(ctx context.Context) ([]LiveKey, error) {
		rows, err := st.QueryContext(ctx, `SELECT id, name, expires_at FROM identity_credentials WHERE revoked_at = 0`)
		if err != nil {
			return nil, fmt.Errorf("list the API keys: %w", err)
		}
		defer func() { _ = rows.Close() }()
		now := time.Now().Unix()
		var out []LiveKey
		for rows.Next() {
			var k LiveKey
			var expires int64
			if err := rows.Scan(&k.ID, &k.Name, &expires); err != nil {
				return nil, fmt.Errorf("list the API keys: %w", err)
			}
			if expires == 0 || expires > now {
				out = append(out, k)
			}
		}
		return out, rows.Err()
	}
}

// reservedKeyChannels are the key names that set the channel a call is recorded under (plan
// D6): any other name is recorded via api.
var reservedKeyChannels = map[string]string{CLIKeyName: "cli", MCPKeyName: "mcp_stdio"}

// ReservedKeyName reports whether name (trimmed, as the identity module stores it) is one that
// sets the caller's channel.
func ReservedKeyName(name string) bool {
	_, ok := reservedKeyChannels[strings.TrimSpace(name)]
	return ok
}

// RefusedKeyName reports why a key named name may not be minted beside the live keys, or ""
// when it may. A reserved name (CLIKeyName, MCPKeyName) sets the caller's channel, so a second
// live key with it could pass as that client: only one may be live. The name limits no scope:
// the key holds what it is minted with, like any other.
func RefusedKeyName(name string, live []LiveKey) string {
	name = strings.TrimSpace(name)
	channel, reserved := reservedKeyChannels[name]
	if !reserved {
		return ""
	}
	for _, k := range live {
		if strings.TrimSpace(k.Name) == name {
			return fmt.Sprintf("a live key named %s already exists (%s): the name sets the channel its calls are recorded under (%s), so only one key may hold it; revoke %s first (DELETE /api/identity/keys/%s, as the owner), then create the new one",
				name, k.ID, channel, k.ID, k.ID)
		}
	}
	return ""
}

// KeyGuard refuses a request that would mint a second live key with a reserved name
// (RefusedKeyName; live lists the live keys, and nil skips that check). Scopes are not limited:
// a key is minted with the scopes asked for, cerberus.approve included. It wraps the handler
// the identity routes are served from.
func KeyGuard(next http.Handler, live LiveKeyLister) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !mintRoutes[strings.TrimSuffix(r.URL.Path, "/")] {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			apierr.Write(w, http.StatusBadRequest, "invalid_args", "the request body could not be read", nil)
			return
		}
		var in struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(body, &in) == nil {
			if ReservedKeyName(in.Name) {
				var keys []LiveKey
				if live != nil {
					var err error
					if keys, err = live(r.Context()); err != nil {
						apierr.Write(w, http.StatusInternalServerError, "internal", "the live API keys could not be listed, so no key with a reserved name was created", nil)
						return
					}
				}
				if why := RefusedKeyName(in.Name, keys); why != "" {
					apierr.Write(w, http.StatusConflict, "key_name_reserved", why, map[string]any{"name": strings.TrimSpace(in.Name)})
					return
				}
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}
