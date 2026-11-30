package mcp

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/redact"
)

// The fleet tools, main's tools_observability.go cerberus_fleet_inventory (#123, #125) and
// tools_fleet_snapshot.go cerberus_fleet_snapshot (#127, #128), over GET /api/fleet/inventory and
// GET /api/hosts/_fleet_snapshot. Both are reads, recorded by the route as the host contract's
// fleet_inventory and fleet_snapshot.

func init() {
	handlers["cerberus_fleet_inventory"] = fleetInventory
	handlers["cerberus_fleet_snapshot"] = fleetSnapshot
}

func fleetInventory(ctx context.Context, b Backend, args map[string]any) (any, error) {
	q := url.Values{}
	var hosts []string
	if hs, _ := args["hosts"].(string); strings.TrimSpace(hs) != "" {
		for _, h := range strings.Split(hs, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
	}
	if len(hosts) > 0 {
		q.Set("hosts", strings.Join(hosts, ","))
	}
	if role, _ := args["role"].(string); role != "" {
		q.Set("role", role)
	}
	if refresh, _ := args["refresh"].(bool); refresh {
		q.Set("refresh", "true")
	}
	var inv api.FleetInventory
	if err := b.Do(ctx, http.MethodGet, withQuery("/fleet/inventory", q), nil, &inv); err != nil {
		return nil, err
	}
	return indented(inv)
}

// fleetSnapshot checks offset and limit as main's tool did (nonnegative integers), and the route
// checks the bounds (limit at most 100).
func fleetSnapshot(ctx context.Context, b Backend, args map[string]any) (any, error) {
	q := url.Values{}
	for _, key := range []string{"offset", "limit"} {
		raw, ok := args[key]
		if !ok {
			continue
		}
		n, ok := raw.(float64)
		if !ok || math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) || n < 0 || n > math.MaxInt32 {
			return nil, redact.Guidance("%s must be a nonnegative integer", key)
		}
		q.Set(key, strconv.Itoa(int(n)))
	}
	var out api.FleetSnapshot
	if err := b.Do(ctx, http.MethodGet, withQuery("/hosts/_fleet_snapshot", q), nil, &out); err != nil {
		return nil, err
	}
	return indented(out)
}
