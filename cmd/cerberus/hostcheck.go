package main

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/hollis-labs/substrate/module"

	"github.com/hollis-labs/cerberus/internal/redact"
)

// requireHostCheck turns on the pinned httphost's Host check for the API listener (plan
// sections 4.1 and 9.2: an unknown Host is refused 403 host_not_allowed, against DNS
// rebinding). The allowed names are the loopback names and addresses httphost always accepts,
// the operator's httphost.allowed_hosts, and the host of each identity.allowed_origins entry:
// the console's public name behind the TLS proxy (cutover runbook D5c), so naming the origin
// once is enough.
//
// Only the Host check is adopted from httphost.Harden. It is turned on through config, the way
// httphost.Handler applies hardening when a key is set: then only the configured checks run,
// with no panic guard, no default body limit and no access log (those stay deferred, plan
// "Post-adoption improvements"). The Host check carries one rule with it that Harden does not
// separate: the forwarding headers (Forwarded, X-Forwarded-For, X-Forwarded-Host, X-Real-IP,
// and X-Forwarded-Proto unless identity.trusted_proxy believes it) are removed before the
// handler. Cerberus reads none of them.
//
// httphost.check_host: false is refused: the check is not optional on this listener. A request
// accepted on a unix socket is never Host-checked (httphost's rule).
func requireHostCheck(app *module.App) ([]string, error) {
	hc, _ := app.Config["httphost"].(map[string]any)
	if v, ok := hc["check_host"]; ok {
		if b, isBool := v.(bool); !isBool || !b {
			return nil, redact.Guidance("httphost.check_host must be true or unset: cerberus always refuses an unknown Host; list extra names in httphost.allowed_hosts")
		}
	}
	var names []string
	seen := map[string]bool{}
	add := func(n string) {
		if k := strings.ToLower(n); !seen[k] {
			seen[k] = true
			names = append(names, n)
		}
	}
	switch l := hc["allowed_hosts"].(type) {
	case nil:
	case []any:
		for _, e := range l {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("httphost.allowed_hosts: entries must be strings, got %T", e)
			}
			add(s)
		}
	case []string:
		for _, s := range l {
			add(s)
		}
	default:
		return nil, fmt.Errorf("httphost.allowed_hosts must be a list, got %T", hc["allowed_hosts"])
	}
	id, _ := app.Config["identity"].(map[string]any)
	if l, ok := id["allowed_origins"].([]any); ok {
		for _, e := range l {
			s, _ := e.(string)
			u, err := url.Parse(strings.TrimRight(s, "/"))
			if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
				return nil, fmt.Errorf("identity.allowed_origins: %q is not an origin (scheme://host[:port])", s)
			}
			add(u.Hostname())
		}
	}
	out := make(map[string]any, len(hc)+2)
	for k, v := range hc {
		out[k] = v
	}
	out["check_host"] = true
	list := make([]any, len(names))
	for i, n := range names {
		list[i] = n
	}
	out["allowed_hosts"] = list
	app.Config["httphost"] = out
	return names, nil
}
