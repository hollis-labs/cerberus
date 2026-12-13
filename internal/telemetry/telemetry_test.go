package telemetry

import (
	"context"
	"testing"

	hotel "github.com/hollis-labs/libs/core/util/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// newRecorder returns a recorder over a manual reader, and the reader.
func newRecorder(t *testing.T) (*hotel.Recorder, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	rec, err := hotel.RegisterRecorder(mp.Meter("test"), "cerberus")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return rec, reader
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

type fakeSink struct{ recs []audit.Record }

func (f *fakeSink) Write(r audit.Record) (audit.Record, error) {
	f.recs = append(f.recs, r)
	return r, nil
}
func (f *fakeSink) Digest(any) string { return "d" }

type fakeDirSink struct{ fakeSink }

func (f *fakeDirSink) Dir() string { return "/audit" }

func TestNoModuleIsANoOp(t *testing.T) {
	inner := &fakeSink{}
	if got := AuditSink(nil, inner); got != audit.Sink(inner) {
		t.Errorf("AuditSink(nil, inner) = %T, want inner unchanged", got)
	}
}

func TestAuditSinkCountsOutcomesOnly(t *testing.T) {
	rec, reader := newRecorder(t)
	inner := &fakeSink{}
	s := wrap(func() *hotel.Recorder { return rec }, inner)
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

func TestAuditSinkCountsNothingWhileOff(t *testing.T) {
	inner := &fakeSink{}
	s := wrap(func() *hotel.Recorder { return nil }, inner)
	if _, err := s.Write(audit.Record{Kind: audit.KindOutcome, Connector: "ssh", Operation: "exec"}); err != nil {
		t.Fatal(err)
	}
	if len(inner.recs) != 1 {
		t.Fatalf("inner got %d records, want 1", len(inner.recs))
	}
}

func TestAuditSinkKeepsDirExactly(t *testing.T) {
	off := func() *hotel.Recorder { return nil }
	if _, ok := wrap(off, &fakeSink{}).(interface{ Dir() string }); ok {
		t.Error("wrapper grew a Dir the inner sink does not have")
	}
	d, ok := wrap(off, &fakeDirSink{}).(interface{ Dir() string })
	if !ok || d.Dir() != "/audit" {
		t.Errorf("wrapper lost the inner Dir (ok=%v)", ok)
	}
}
