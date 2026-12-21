package main

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Prompts, answers and keys never go into a span, a label or a log line.
var (
	tracer = otel.Tracer("conduit")

	requests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "conduit_requests_total", Help: "Finished chat requests.",
	}, []string{"tenant", "model", "upstream", "status"})
	inFlight = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "conduit_requests_in_flight", Help: "Chat requests being served. Model servers can be scaled on this.",
	}, []string{"model"})
	firstByte = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "conduit_first_byte_seconds", Help: "Time until an upstream started to answer.",
		Buckets: prometheus.ExponentialBuckets(0.025, 2, 12),
	}, []string{"model", "upstream"})
	escalations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "conduit_escalations_total", Help: "Requests where a checked answer was broken and the next target was asked.",
	}, []string{"model"})
	tokens = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "conduit_tokens_total", Help: "Tokens, by kind.",
	}, []string{"tenant", "upstream", "kind"})
	dollars = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "conduit_cost_usd_total", Help: "Token cost, rejected answers included.",
	}, []string{"tenant", "model"})
)

// startTracing sends spans to the collector named by the standard OTEL_EXPORTER_OTLP_ENDPOINT.
// Without it nothing is recorded, but trace headers are still passed on.
func startTracing(ctx context.Context) (stop func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.TraceContext{})
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func(context.Context) error { return nil }, nil
	}
	exporter, err := otlptracehttp.New(ctx)
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "conduit"))),
	)
	otel.SetTracerProvider(provider)
	return provider.Shutdown, nil
}

func record(tenant, model string, t Target, status int, used usage, usd float64) {
	requests.WithLabelValues(tenant, model, t.Upstream, strconv.Itoa(status)).Inc()
	tokens.WithLabelValues(tenant, t.Upstream, "input").Add(float64(used.PromptTokens - used.Details.CachedTokens))
	tokens.WithLabelValues(tenant, t.Upstream, "cached").Add(float64(used.Details.CachedTokens))
	tokens.WithLabelValues(tenant, t.Upstream, "output").Add(float64(used.CompletionTokens))
	dollars.WithLabelValues(tenant, model).Add(usd)
}

func since(start time.Time) float64 { return time.Since(start).Seconds() }
