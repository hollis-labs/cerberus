package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/hollis-labs/substrate/module"
)

// The Host check is always on: the operator's allowed hosts and the public name from
// identity.allowed_origins are listed (loopback is httphost's own), the other httphost keys are
// kept, and check_host: false or a malformed entry stops the start.
func TestRequireHostCheck(t *testing.T) {
	app := &module.App{Config: map[string]any{
		"httphost": map[string]any{"addr": "127.0.0.1:4786", "allowed_hosts": []any{"ops.example.test", "OPS.example.test"}},
		"identity": map[string]any{"allowed_origins": []any{"https://console.example.test/", "https://ops.example.test:8443"}},
	}}
	names, err := requireHostCheck(app)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ops.example.test", "console.example.test"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("allowed hosts = %v, want %v", names, want)
	}
	hc := app.Config["httphost"].(map[string]any)
	if hc["check_host"] != true || hc["addr"] != "127.0.0.1:4786" || len(hc["allowed_hosts"].([]any)) != 2 {
		t.Fatalf("httphost config = %v", hc)
	}

	// Nothing configured: the check is still on, loopback only.
	app = &module.App{Config: map[string]any{"httphost": map[string]any{"addr": "127.0.0.1:4786"}}}
	if names, err = requireHostCheck(app); err != nil || len(names) != 0 || app.Config["httphost"].(map[string]any)["check_host"] != true {
		t.Fatalf("defaults: %v %v %v", names, err, app.Config["httphost"])
	}

	for name, cfg := range map[string]map[string]any{
		"check_host false":  {"httphost": map[string]any{"check_host": false}},
		"a non-string host": {"httphost": map[string]any{"allowed_hosts": []any{4}}},
		"hosts not a list":  {"httphost": map[string]any{"allowed_hosts": "a.example.test"}},
		"a bad origin":      {"identity": map[string]any{"allowed_origins": []any{"console.example.test"}}},
	} {
		if _, err := requireHostCheck(&module.App{Config: cfg}); err == nil {
			t.Errorf("%s: accepted", name)
		} else if name == "check_host false" && !strings.Contains(err.Error(), "httphost.allowed_hosts") {
			t.Errorf("%s: %v does not name httphost.allowed_hosts", name, err)
		}
	}
}
