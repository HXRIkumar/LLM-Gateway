package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestOneTraceShowsEveryAttemptAndNoContent(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	var forwarded string
	_, s := newGateway(t, Tenant{},
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) },
		func(w http.ResponseWriter, r *http.Request) {
			forwarded = r.Header.Get("traceparent")
			answer(w, 10, 5)
		})
	post(t, s, testKey, `{"model":"m","messages":[{"role":"user","content":"my secret"}]}`)
	waitFor(t, func() bool { return len(spans.Ended()) == 4 }) // two tries, the fallback, the request itself
	root := spans.Ended()[3].SpanContext().TraceID()
	for _, span := range spans.Ended() {
		if span.SpanContext().TraceID() != root {
			t.Errorf("%s is in another trace", span.Name())
		}
		if strings.Contains(fmt.Sprint(span.Attributes()), "secret") {
			t.Errorf("%s contains the prompt", span.Name())
		}
	}
	if !strings.Contains(forwarded, root.String()) {
		t.Errorf("the upstream was sent %q, not this trace", forwarded)
	}
}

func TestMetricsCountTokensAndEscalations(t *testing.T) {
	before := testutil.ToFloat64(escalations.WithLabelValues("m"))
	_, ask := cascade(t, callAnswer("refund", `{}`))
	ask(`{"model":"m","tools":` + toolList + `}`)
	waitFor(t, func() bool { return testutil.ToFloat64(escalations.WithLabelValues("m")) == before+1 })
	_, s := newGateway(t, Tenant{}, func(w http.ResponseWriter, _ *http.Request) { answer(w, 1, 1) })
	resp, err := http.Get(s.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if raw, _ := io.ReadAll(resp.Body); !strings.Contains(string(raw), "conduit_tokens_total") {
		t.Fatal("no token metric")
	}
}
