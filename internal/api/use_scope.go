package api

import (
	"context"
	"slices"

	libauth "github.com/hollis-labs/libs/security/auth"
)

// UseImpliesOperate wraps v so that a principal holding ScopeUse (what Substrate's identity
// roles grant: admin and member) also holds ScopeOperate: cerberus.use grants what
// cerberus.operate grants, on every route and MCP tool the guard checks. A principal already
// holding operate, or not holding use, is answered unchanged.
func UseImpliesOperate(v libauth.Verifier) libauth.Verifier {
	if v == nil {
		return nil
	}
	return useVerifier{v}
}

type useVerifier struct{ next libauth.Verifier }

func (u useVerifier) Verify(ctx context.Context, token string) (libauth.Principal, error) {
	p, err := u.next.Verify(ctx, token)
	if err != nil {
		return p, err
	}
	return WithUseScopes(p), nil
}

// WithUseScopes is p with ScopeOperate added when it holds ScopeUse and not ScopeOperate.
func WithUseScopes(p libauth.Principal) libauth.Principal {
	if p.HasScope(ScopeUse) && !p.HasScope(ScopeOperate) {
		p.Scopes = append(slices.Clone(p.Scopes), ScopeOperate)
	}
	return p
}
