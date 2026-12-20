// Package tracing configures tracing for short-lived export jobs.
package tracing

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	downwardotel "github.com/swarm-deploy/downward-otel/go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.42.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const flushTimeout = 3 * time.Second

// FailSpan records an error whose message is safe for diagnostic output.
func FailSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
}

// LogFields adds trace correlation to structured job logs.
func LogFields(ctx context.Context) []any {
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() {
		return nil
	}
	return []any{"trace_id", span.TraceID().String(), "span_id", span.SpanID().String()}
}

// Start configures an optional provider and returns a bounded cleanup operation.
func Start(ctx context.Context, version, buildTime string) (trace.Tracer, func(context.Context)) {
	disabled := noop.NewTracerProvider().Tracer("ingress-gen")
	noCleanup := func(context.Context) {}
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") ||
		env("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return disabled, noCleanup
	}

	// Exporter and SDK errors can include remote response bodies and credentials.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		slog.ErrorContext(ctx, "OpenTelemetry SDK reported an error")
	}))
	res, err := resource.New(ctx,
		resource.WithAttributes(semconv.ServiceName("ingress-gen")),
		resource.WithDetectors(downwardotel.NewDetector()),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(semconv.ServiceVersion(version), BuildTime.String(buildTime)),
	)
	if err != nil {
		slog.ErrorContext(ctx, "initialize OpenTelemetry resource failed")
		return disabled, noCleanup
	}
	setup, cancel := context.WithTimeout(ctx, flushTimeout)
	defer cancel()
	exporter, err := newExporter(setup)
	if err != nil {
		slog.ErrorContext(ctx, "initialize OTLP exporter failed", "stage", "exporter setup")
		return disabled, noCleanup
	}

	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exporter, sdktrace.WithExportTimeout(flushTimeout)),
	)
	return provider.Tracer("ingress-gen"), func(ctx context.Context) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
		defer cancel()
		flushErr := provider.ForceFlush(cleanup)
		shutdownErr := provider.Shutdown(cleanup)
		if flushErr != nil || shutdownErr != nil {
			fields := append(LogFields(ctx), "flush_failed", flushErr != nil, "shutdown_failed", shutdownErr != nil)
			slog.ErrorContext(ctx, "OpenTelemetry trace delivery did not finish", fields...)
		}
	}
}

func newExporter(ctx context.Context) (sdktrace.SpanExporter, error) {
	switch env("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_PROTOCOL") {
	case "", "grpc":
		return otlptracegrpc.New(ctx)
	case "http/protobuf":
		return otlptracehttp.New(ctx)
	default:
		return nil, errors.New("unsupported OTLP traces protocol")
	}
}

func env(first, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(first)); value != "" {
		return value
	}
	return strings.TrimSpace(os.Getenv(fallback))
}
