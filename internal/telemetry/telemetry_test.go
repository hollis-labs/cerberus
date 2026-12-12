package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	hotel "github.com/hollis-labs/libs/core/util/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// withRecorder installs a recorder over a manual reader for the test and returns the reader.
func withRecorder(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	rec, err := hotel.RegisterRecorder(mp.Meter("test"), ServiceName)
	if err != nil {
		t.Fatal(err)
	}
	recorder.Store(rec)
	t.Cleanup(func() { recorder.Store(nil); _ = mp.Shutdown(context.Background()) })
	return reader
}

// points returns the attribute sets of every count data point of the named instrument.
func points(t *testing.T, reader *sdkmetric.ManualReader, name string) []attribute.Set {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	var out []attribute.Set
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					out = append(out, dp.Attributes)
				}
			}
		}
	}
	return out
}

func attr(set attribute.Set, key string) string {
	v, _ := set.Value(attribute.Key(key))
	return v.String()
}

func TestOffIsANoOp(t *testing.T) {
	t.Setenv("HOLLIS_OTEL_ENABLED", "")
	t.Setenv(EnvVar, "")
	recorder.Store(nil)
	Start(context.Background(), t.Logf)()
	if Enabled() {
		t.Fatal("telemetry on with the gate closed")
	}
	h := http.NotFoundHandler()
	if got := HTTP(h, nil); got == nil {
		t.Fatal("nil handler")
	}
	var sink audit.Sink = &fakeSink{}
	if AuditSink(sink) != sink {
		t.Fatal("AuditSink wrapped the sink with telemetry off")
	}
}

func TestRouteIsBounded(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/resources/{id}", func(http.ResponseWriter, *http.Request) {})
	cases := map[string]string{
		"/v1/resources/abc123":         "GET /v1/resources/{id}",
		"/mcp":                         "/mcp",
		"/registry/agents/msg://x/y/z": "/registry",
		"/":                            "/",
	}
	for path, want := range cases {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if got := Route(mux, r); got != want {
			t.Errorf("Route(%q) = %q, want %q", path, got, want)
		}
	}
	if got := SpanName("GET", "GET /v1/resources/{id}"); got != "GET /v1/resources/{id}" {
		t.Errorf("SpanName kept method twice: %q", got)
	}
	if got := SpanName("POST", "/mcp"); got != "POST /mcp" {
		t.Errorf("SpanName = %q", got)
	}
}

func TestHTTPRecordsRouteAndStatus(t *testing.T) {
	reader := withRecorder(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/resources/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	h := HTTP(mux, mux)
	rw := httptest.NewRecorder()
	h.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/v1/resources/one", nil))
	if rw.Code != http.StatusTeapot {
		t.Fatalf("status %d", rw.Code)
	}
	ps := points(t, reader, "hollis.http.request.count")
	if len(ps) != 1 {
		t.Fatalf("points = %d, want 1", len(ps))
	}
	if r := attr(ps[0], "route"); r != "GET /v1/resources/{id}" {
		t.Errorf("route = %q", r)
	}
	if c := attr(ps[0], "status_code"); c != "418" {
		t.Errorf("status_code = %q", c)
	}
}

func TestStatusWriterKeepsFlusher(t *testing.T) {
	withRecorder(t)
	flushed := false
	h := HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		flushed = true
	}), nil)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/events", nil))
	if !flushed {
		t.Fatal("handler did not run")
	}
}

type fakeSink struct{ recs []audit.Record }

func (f *fakeSink) Write(r audit.Record) (audit.Record, error) {
	f.recs = append(f.recs, r)
	return r, nil
}
func (f *fakeSink) Digest(any) string { return "d" }

type fakeDirSink struct{ fakeSink }

func (f *fakeDirSink) Dir() string { return "/audit" }

func TestAuditSinkCountsOutcomesOnly(t *testing.T) {
	reader := withRecorder(t)
	inner := &fakeSink{}
	s := AuditSink(inner)
	for _, r := range []audit.Record{
		{Kind: audit.KindIntent, Connector: "ssh", Operation: "exec"},
		{Kind: audit.KindOutcome, Connector: "ssh", Operation: "exec", OutcomeCode: "ok", DurationMS: 12},
		{Kind: audit.KindOutcome, Connector: "docker", Operation: "stop", Decision: "deny"},
		{Kind: audit.KindApprovalRequested},
	} {
		if _, err := s.Write(r); err != nil {
			t.Fatal(err)
		}
	}
	if len(inner.recs) != 4 {
		t.Fatalf("inner got %d records, want all 4", len(inner.recs))
	}
	got := map[string]string{}
	for _, p := range points(t, reader, "hollis.tool.call.count") {
		got[attr(p, "tool_name")] = attr(p, "result")
	}
	want := map[string]string{"ssh.exec": "ok", "docker.stop": "denied"}
	if len(got) != len(want) {
		t.Fatalf("tool calls = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s result = %q, want %q", k, got[k], v)
		}
	}
}

func TestAuditSinkKeepsDirExactly(t *testing.T) {
	withRecorder(t)
	if _, ok := AuditSink(&fakeSink{}).(interface{ Dir() string }); ok {
		t.Error("wrapper grew a Dir the inner sink does not have")
	}
	d, ok := AuditSink(&fakeDirSink{}).(interface{ Dir() string })
	if !ok || d.Dir() != "/audit" {
		t.Errorf("wrapper lost the inner Dir (ok=%v)", ok)
	}
}
