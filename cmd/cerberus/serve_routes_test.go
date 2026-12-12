package main

import (
	"errors"
	"testing"

	"github.com/hollis-labs/cerberus/internal/config"
)

func TestWithRoutesSetting(t *testing.T) {
	calls := 0
	base := func() (*config.ConfigV2, error) { calls++; return &config.ConfigV2{Version: 2}, nil }
	if got := withRoutesSetting(base, nil); got == nil {
		t.Fatal("nil routes must keep the base function")
	}
	r := &config.RoutesConfig{Snippet: "/s"}
	cfg, err := withRoutesSetting(base, r)()
	if err != nil || cfg.Routes != r {
		t.Fatalf("routes not layered: %+v %v", cfg, err)
	}
	cfg2, _ := withRoutesSetting(base, r)()
	if cfg2 == cfg || calls != 2 {
		t.Fatalf("each call must resolve fresh (calls=%d)", calls)
	}
	failing := func() (*config.ConfigV2, error) { return nil, errors.New("boom") }
	if _, err := withRoutesSetting(failing, r)(); err == nil {
		t.Fatal("base error must pass through")
	}
}
