// Package telemetry counts Cerberus's gated operations as hollis.tool.call metrics.
//
// Everything else comes from Substrate's telemetry module (started by `cerberus serve`): the
// exporters, the opt-in (CERBERUS_OTEL_ENABLED, or HOLLIS_OTEL_ENABLED when set), the endpoint
// (OTEL_EXPORTER_OTLP_ENDPOINT, default localhost:4318), Go runtime metrics, and one server span
// and hollis.http.request point per HTTP request, labeled by route pattern (httphost wraps the
// handler). Logs stay on stderr: the host collector already ships the log files.
package telemetry

import (
	"context"
	"time"

	hotel "github.com/hollis-labs/libs/core/util/otel"
	subtel "github.com/hollis-labs/substrate/modules/telemetry"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// AuditSink wraps the gate's audit sink so every operation outcome it writes is counted as a
// hollis.tool.call: tool_name "<connector>.<operation>", result the outcome code ("ok" when
// empty, "denied" when the decision refused it), duration the record's. The record itself is
// written exactly as before. Without the telemetry module it returns inner unchanged; with it,
// each outcome uses the module's current recorder, so nothing is counted while telemetry is off.
func AuditSink(ctl *subtel.Controller, inner audit.Sink) audit.Sink {
	if ctl == nil {
		return inner
	}
	return wrap(ctl.Recorder, inner)
}

func wrap(rec func() *hotel.Recorder, inner audit.Sink) audit.Sink {
	if inner == nil {
		return nil
	}
	if _, ok := inner.(interface{ Dir() string }); ok {
		return &auditSinkDir{auditSink{Sink: inner, rec: rec}}
	}
	return &auditSink{Sink: inner, rec: rec}
}

type auditSink struct {
	audit.Sink
	rec func() *hotel.Recorder
}

// Write implements audit.Sink.
func (s *auditSink) Write(rec audit.Record) (audit.Record, error) {
	out, err := s.Sink.Write(rec)
	if err == nil && out.Kind == audit.KindOutcome && out.Connector != "" {
		if r := s.rec(); r != nil {
			r.ToolCall(context.Background(), out.Connector+"."+out.Operation, Result(out),
				time.Duration(out.DurationMS)*time.Millisecond)
		}
	}
	return out, err
}

// auditSinkDir is auditSink over an inner sink that has an audit directory. The gate's rate
// limiter and brakes find the audit files through Dir, so the wrapper must keep it exactly when
// the inner sink has it, and must not grow one when it does not.
type auditSinkDir struct{ auditSink }

// Dir forwards the inner sink's audit directory.
func (s *auditSinkDir) Dir() string { return s.Sink.(interface{ Dir() string }).Dir() }

// Result is the bounded result label of an outcome record.
func Result(rec audit.Record) string {
	switch {
	case rec.OutcomeCode != "":
		return rec.OutcomeCode
	case rec.Decision != "" && rec.Decision != "allow" && rec.Decision != "allowed":
		return "denied"
	default:
		return "ok"
	}
}
