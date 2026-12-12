// Package telemetry wires Cerberus into the shared OpenTelemetry bootstrap (hotel, from
// github.com/hollis-labs/libs/core/util/otel): traces, the hollis.* metric set and Go runtime
// metrics over OTLP HTTP.
//
// It is opt-in, like every hollis-labs app: HOLLIS_OTEL_ENABLED decides when set, otherwise
// CERBERUS_OTEL_ENABLED (hotel.EnabledFromEnv). The exporter endpoint is the SDK's
// (OTEL_EXPORTER_OTLP_ENDPOINT, default localhost:4318). Logs stay on stderr: the host collector
// already ships the log files, so OTLP log export would send every line twice.
//
// What it records, all with bounded labels:
//   - one server span and one hollis.http.request.{count,duration} point per HTTP request, named
//     and labelled by the matched route pattern, never the raw path;
//   - one hollis.tool.call.{count,duration} point per gated operation outcome, tool_name
//     "<connector>.<operation>", result the outcome code.
package telemetry

import (
	"context"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	hotel "github.com/hollis-labs/libs/core/util/otel"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// EnvVar is Cerberus's own opt-in switch; HOLLIS_OTEL_ENABLED overrides it when set.
const EnvVar = "CERBERUS_OTEL_ENABLED"

// ServiceName is the service.name every signal carries.
const ServiceName = "cerberus"

// recorder is the process-wide hollis.* recorder; nil while telemetry is off.
var recorder atomic.Pointer[hotel.Recorder]

// Enabled reports whether Start turned telemetry on in this process.
func Enabled() bool { return recorder.Load() != nil }

// Start initialises telemetry when the opt-in gate allows it and returns the shutdown to defer
// (it flushes within 5 s and never blocks exit longer). With the gate closed it does nothing and
// returns a no-op. logf receives a failure to initialise; telemetry then stays off.
func Start(ctx context.Context, logf func(format string, args ...any)) (shutdown func()) {
	if !hotel.EnabledFromEnv(EnvVar) {
		return func() {}
	}
	stop := hotel.InitOrWarn(ctx, logf, 5*time.Second,
		hotel.WithServiceName(ServiceName),
		hotel.WithServiceVersion(Version()),
		hotel.WithServiceNamespace("hollis"),
		hotel.WithEnvironment(hotel.EnvironmentFromEnv("CERBERUS_ENV", "development")),
		hotel.WithMetricsEnabled(),
		hotel.WithRuntimeMetrics(),
		hotel.WithResourceDetectors(hotel.DefaultDetectors()...),
	)
	rec, err := hotel.RegisterRecorder(otel.Meter(ServiceName), ServiceName)
	if err != nil {
		logf("telemetry: register the hollis.* instruments: %v", err)
		return stop
	}
	recorder.Store(rec)
	return func() {
		recorder.Store(nil)
		stop()
	}
}

// Version is the module version of the running binary, or its VCS revision, or "dev".
func Version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 12 {
			return s.Value[:12]
		}
	}
	return "dev"
}

// HTTP wraps the outermost handler: it continues an incoming W3C trace, opens a server span and
// records the request against its route. routes resolves the route pattern (the API's
// ServeMux); a request it does not route (the host's own /mcp and health endpoints) is labelled
// by its first path segment. With telemetry off it returns next unchanged.
func HTTP(next http.Handler, routes *http.ServeMux) http.Handler {
	if !Enabled() {
		return next
	}
	tracer := otel.Tracer("cerberus/http")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := Route(routes, r)
		ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tracer.Start(ctx, SpanName(r.Method, route), trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		span.SetAttributes(
			attribute.String("http.request.method", r.Method),
			attribute.String("http.route", route),
		)
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(sw, r.WithContext(ctx))
		span.SetAttributes(attribute.Int("http.response.status_code", sw.status))
		if sw.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(sw.status))
		}
		if rec := recorder.Load(); rec != nil {
			rec.HTTPRequest(ctx, route, sw.status, time.Since(start))
		}
	})
}

// Route is the bounded route label for r: the ServeMux pattern that would serve it, else
// "/<first segment>", else "/".
func Route(routes *http.ServeMux, r *http.Request) string {
	if routes != nil {
		if _, pattern := routes.Handler(r); pattern != "" {
			return pattern
		}
	}
	seg := strings.TrimPrefix(r.URL.Path, "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if seg == "" {
		return "/"
	}
	return "/" + seg
}

// SpanName is "<METHOD> <route>"; a pattern that already starts with a method keeps its own.
func SpanName(method, route string) string {
	if i := strings.IndexByte(route, ' '); i > 0 && !strings.HasPrefix(route, "/") {
		return route
	}
	return method + " " + route
}

// statusWriter captures the status code and keeps Flush and Unwrap working for streaming
// handlers (SSE, the MCP stream) through http.ResponseController.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
