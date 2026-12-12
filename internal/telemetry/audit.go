package telemetry

import (
	"context"
	"time"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// AuditSink wraps the gate's audit sink so every operation outcome it writes is counted as a
// hollis.tool.call: tool_name "<connector>.<operation>", result the outcome code ("ok" when
// empty, "denied" when the decision refused it), duration the record's. The record itself is
// written exactly as before. With telemetry off it returns inner unchanged.
func AuditSink(inner audit.Sink) audit.Sink {
	if !Enabled() || inner == nil {
		return inner
	}
	if _, ok := inner.(interface{ Dir() string }); ok {
		return &auditSinkDir{auditSink{Sink: inner}}
	}
	return &auditSink{Sink: inner}
}

type auditSink struct{ audit.Sink }

// Write implements audit.Sink.
func (s *auditSink) Write(rec audit.Record) (audit.Record, error) {
	out, err := s.Sink.Write(rec)
	if err == nil && out.Kind == audit.KindOutcome && out.Connector != "" {
		if r := recorder.Load(); r != nil {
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
