package main

import (
	"slices"
	"testing"
)

func TestOnlyServeStartsTelemetry(t *testing.T) {
	if !slices.Contains(substrateModules, "telemetry") {
		t.Fatal("substrate.yaml no longer adds the telemetry module")
	}
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"serve"}, true},
		{[]string{"--verbose", "serve"}, true},
		{[]string{"resource", "apply", "x"}, false},
		{[]string{"mcp"}, false},
		{[]string{}, false},
	} {
		got := slices.Contains(serverOnly(tc.args, substrateModules), "telemetry")
		if got != tc.want {
			t.Errorf("%v: telemetry started = %v, want %v", tc.args, got, tc.want)
		}
	}
	if !slices.Contains(substrateModules, "telemetry") {
		t.Error("serverOnly changed substrateModules in place")
	}
}
