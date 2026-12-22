package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	maxBody          = 8 << 20
	attemptsPerRoute = 2
	defaultMaxOutput = 4096
)

type Gateway struct {
	cfg      *Config
	accounts map[string]*Account // by key hash
	breakers map[string]*Breaker // by upstream
	clients  map[string]*http.Client
	events   *Events
}

func NewGateway(cfg *Config, store Store, events *Events) *Gateway {
	g := &Gateway{cfg: cfg, events: events, accounts: map[string]*Account{}, breakers: map[string]*Breaker{}, clients: map[string]*http.Client{}}
	for _, t := range cfg.Tenants {
		g.accounts[t.KeySHA256] = &Account{Tenant: t, store: store}
	}
	for name, u := range cfg.Upstreams {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.MaxIdleConnsPerHost = 256 // the default of 2 would reconnect constantly under load
		transport.ResponseHeaderTimeout = u.HeaderTimeout
		g.breakers[name] = NewBreaker(cfg.Breaker)
		g.clients[name] = &http.Client{Transport: transport}
		if u.Balance {
			balancer, err := NewBalancer(u.BaseURL, transport)
			if err != nil {
				panic(err) // the configuration has been validated
			}
			go balancer.Watch(context.Background())
			g.clients[name].Transport = balancer
		}
	}
	return g
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /v1/models", g.models)
	mux.HandleFunc("POST /v1/chat/completions", g.chat)
	return mux
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	Details          struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (t Target) cost(u usage) float64 {
	fresh := u.PromptTokens - u.Details.CachedTokens
	return (float64(fresh)*t.InputPrice + float64(u.Details.CachedTokens)*t.CachedPrice + float64(u.CompletionTokens)*t.OutputPrice) / 1e6
}

// chatRequest keeps every field it does not understand, so new API parameters pass through untouched.
type chatRequest struct {
	fields    map[string]json.RawMessage
	model     string
	stream    bool
	wantUsage bool // the client asked for the usage chunk itself
	maxOutput int
	size      int
	tools     []toolSpec
}

func parseChat(body []byte) (*chatRequest, error) {
	r := &chatRequest{size: len(body), maxOutput: defaultMaxOutput}
	if err := json.Unmarshal(body, &r.fields); err != nil {
		return nil, errors.New("the body is not a JSON object")
	}
	var known struct {
		Model               string     `json:"model"`
		Stream              bool       `json:"stream"`
		MaxTokens           int        `json:"max_tokens"`
		MaxCompletionTokens int        `json:"max_completion_tokens"`
		Tools               []toolSpec `json:"tools"`
		StreamOptions       struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.Unmarshal(body, &known); err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}
	r.model, r.stream, r.wantUsage = known.Model, known.Stream, known.StreamOptions.IncludeUsage
	r.tools = known.Tools
	if n := max(known.MaxTokens, known.MaxCompletionTokens); n > 0 {
		r.maxOutput = n
	}
	return r, nil
}

// limitOutput makes the reservation true. It assumes a longest answer, so if the client did not set one,
// the model has to be told. Otherwise one long answer could cost more than the budget has left.
func (r *chatRequest) limitOutput() {
	_, old := r.fields["max_tokens"]
	_, current := r.fields["max_completion_tokens"]
	if !old && !current {
		r.fields["max_completion_tokens"] = fmt.Appendf(nil, "%d", r.maxOutput)
	}
}

func (r *chatRequest) bodyFor(t Target, api string) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(r.fields)+1)
	for k, v := range r.fields {
		out[k] = v
	}
	out["model"], _ = json.Marshal(t.Model)
	for k, v := range t.Params {
		if v == nil { // what one model needs, another may refuse
			delete(out, k)
			continue
		}
		value, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		out[k] = value
	}
	if api == apiResponses {
		translated, err := toResponses(out)
		if err != nil {
			return nil, err
		}
		return json.Marshal(translated)
	}
	if t.Check { // an answer has to be complete before it can be checked
		delete(out, "stream")
		delete(out, "stream_options")
	} else if r.stream { // without this a stream carries no token counts, and the budget would not see it
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	return json.Marshal(out)
}

// worstCase is the most this request could cost: every checked answer rejected, then the dearest of
// the other targets. A token is at least one byte.
func (r *chatRequest) worstCase(targets []Target) float64 {
	var checked, most float64
	for _, t := range targets {
		cost := t.cost(usage{PromptTokens: r.size, CompletionTokens: r.maxOutput})
		if t.Check {
			checked += cost
		} else {
			most = max(most, cost)
		}
	}
	return checked + most
}

func (g *Gateway) authenticate(r *http.Request) *Account {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return nil
	}
	return g.accounts[hashKey(key)] // the lookup is on a hash, so its timing says nothing useful about a key
}

func (g *Gateway) models(w http.ResponseWriter, r *http.Request) {
	if g.authenticate(r) == nil {
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "Unknown API key.")
		return
	}
	type model struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	data := []model{}
	for name := range g.cfg.Models {
		data = append(data, model{name, "model"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (g *Gateway) chat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	account := g.authenticate(r)
	if account == nil {
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "Unknown API key.")
		return
	}
	if !account.TakeRequest(r.Context()) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Too many requests.")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "The request body is too large.")
		return
	}
	req, err := parseChat(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	model, ok := g.cfg.Models[req.model]
	if !ok {
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("Model %q is not configured.", req.model))
		return
	}
	inFlight.WithLabelValues(req.model).Inc()
	defer inFlight.WithLabelValues(req.model).Dec()
	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := tracer.Start(ctx, "chat "+req.model, trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(
		attribute.String("gen_ai.operation.name", "chat"), attribute.String("gen_ai.request.model", req.model),
		attribute.String("conduit.tenant", account.Name), attribute.Bool("conduit.stream", req.stream)))
	defer span.End()

	if account.BudgetUSD > 0 {
		req.limitOutput()
	}
	reserved := req.worstCase(model.Targets)
	ok, err = account.Reserve(ctx, reserved)
	if err != nil {
		span.SetStatus(codes.Error, "budget not checked")
		slog.Error("budget not checked", "tenant", account.Name, "error", err)
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "The budget could not be checked. Try again shortly.")
		return
	}
	if !ok {
		span.SetStatus(codes.Error, "budget exceeded")
		writeError(w, http.StatusPaymentRequired, "budget_exceeded", "This request could exceed the remaining budget.")
		return
	}
	var spent float64
	// The client may be gone by then, and the money still has to be settled.
	event := Event{At: start.UTC(), Trace: span.SpanContext().TraceID().String(), Tenant: account.Name, Model: req.model, Upstream: "none", Status: http.StatusBadGateway}
	defer func() {
		account.Settle(context.WithoutCancel(ctx), reserved, spent)
		event.USD, event.MS = decimal(nanos(spent)), time.Since(start).Milliseconds()
		g.events.Publish(event)
	}()

	target, resp, rejected, err := g.dispatch(ctx, req, model.Targets)
	spent, event.Escalated = rejected.usd, rejected.reason
	if err != nil {
		if r.Context().Err() != nil {
			return // the client has gone
		}
		span.SetStatus(codes.Error, "no upstream answered")
		requests.WithLabelValues(account.Name, req.model, "none", "502").Inc()
		slog.Warn("no upstream answered", "model", req.model, "error", err)
		if bad := new(unsupported); errors.As(err, &bad) {
			event.Status = http.StatusBadRequest
			writeError(w, http.StatusBadRequest, "unsupported_parameter", bad.Error())
			return
		}
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusBadGateway, "upstream_unavailable", "No upstream could answer this request.")
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("X-Conduit-Upstream", target.Upstream)
	if rejected.reason != "" {
		w.Header().Set("X-Conduit-Escalated", rejected.reason)
		escalations.WithLabelValues(req.model).Inc()
	}
	w.WriteHeader(resp.StatusCode)
	var used usage
	if req.stream && resp.StatusCode == http.StatusOK {
		used, err = copyStream(w, resp.Body, req.wantUsage)
	} else {
		used, err = copyBody(w, resp.Body)
	}
	spent += target.cost(used)
	if err != nil && used == (usage{}) {
		// Cut off before the upstream reported usage. Something was generated, so charge the reservation.
		spent = reserved
	}
	event.Upstream, event.Status = target.Upstream, resp.StatusCode
	event.InputTokens, event.CachedTokens, event.OutputTokens = used.PromptTokens, used.Details.CachedTokens, used.CompletionTokens
	record(account.Name, req.model, target, resp.StatusCode, used, spent)
	span.SetAttributes(attribute.String("conduit.upstream", target.Upstream), attribute.String("conduit.escalated", rejected.reason),
		attribute.Int("gen_ai.usage.input_tokens", used.PromptTokens), attribute.Int("gen_ai.usage.output_tokens", used.CompletionTokens),
		attribute.Float64("conduit.cost_usd", spent))
	slog.Info("chat", "trace", span.SpanContext().TraceID().String(), "tenant", account.Name, "model", req.model, "upstream", target.Upstream, "status", resp.StatusCode, "stream", req.stream,
		"input_tokens", used.PromptTokens, "output_tokens", used.CompletionTokens, "usd", spent, "escalated", rejected.reason, "ms", time.Since(start).Milliseconds())
}

// dispatch tries each target in order. It returns as soon as one starts to answer; from then on the
// answer belongs to the client and there is no second try, because half an answer cannot be taken back.
func (g *Gateway) dispatch(ctx context.Context, req *chatRequest, targets []Target) (Target, *http.Response, rejection, error) {
	var errs []error
	var rejected rejection
next:
	for _, t := range targets {
		breaker := g.breakers[t.Upstream]
		for attempt := range attemptsPerRoute {
			if attempt > 0 && !sleep(ctx, time.Duration(50+rand.IntN(100))*time.Millisecond) {
				return t, nil, rejected, ctx.Err()
			}
			if !breaker.Allow() {
				errs = append(errs, fmt.Errorf("%s: circuit open", t.Upstream))
				break
			}
			resp, err := g.send(ctx, req, t)
			if ctx.Err() != nil {
				breaker.Abandon()
				if resp != nil {
					resp.Body.Close()
				}
				return t, nil, rejected, ctx.Err()
			}
			if err == nil && !retryable(resp.StatusCode) {
				breaker.Success()
				if api := g.cfg.Upstreams[t.Upstream].API; (t.Check || api == apiResponses) && resp.StatusCode == http.StatusOK {
					reason, usd := check(resp, req, t, api)
					if reason != "" { // the server is fine, its answer is not: asking again would likely repeat it
						rejected = rejection{reason, rejected.usd + usd}
						errs = append(errs, fmt.Errorf("%s: %s", t.Upstream, reason))
						continue next
					}
				}
				return t, resp, rejected, nil
			}
			if bad := new(unsupported); errors.As(err, &bad) { // the request cannot be put to this target; it is not the server's fault
				breaker.Abandon()
				errs = append(errs, fmt.Errorf("%s: %w", t.Upstream, err))
				continue next
			}
			breaker.Failure()
			if err == nil {
				err = fmt.Errorf("status %d", resp.StatusCode)
				resp.Body.Close()
			}
			errs = append(errs, fmt.Errorf("%s: %w", t.Upstream, err))
		}
	}
	return Target{}, nil, rejected, errors.Join(errs...)
}

// unsupported means that the request cannot be expressed in a target's API.
type unsupported struct{ error }

// rejection records answers that were paid for and not used.
type rejection struct {
	reason string
	usd    float64
}

// check reads the whole answer. If it is usable, resp is left ready to be copied to the client.
func check(resp *http.Response, req *chatRequest, t Target, api string) (reason string, usd float64) {
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err == nil && api == apiResponses {
		raw, err = fromResponses(raw)
	}
	var answer completion
	if err != nil || json.Unmarshal(raw, &answer) != nil {
		return "unreadable answer", 0
	}
	if reason := problem(answer, req.tools); t.Check && reason != "" {
		return reason, t.cost(answer.Usage)
	}
	if req.stream {
		if raw, err = asStream(raw, true); err != nil { // copyStream removes the usage chunk if it was not asked for
			return "unreadable answer", t.cost(answer.Usage)
		}
		resp.Header.Set("Content-Type", "text/event-stream")
	}
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return "", 0
}

func (g *Gateway) send(ctx context.Context, req *chatRequest, t Target) (*http.Response, error) {
	ctx, span := tracer.Start(ctx, "ask "+t.Upstream, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(attribute.String("gen_ai.response.model", t.Model)))
	defer span.End() // the span covers the wait for the first byte; the parent covers the whole answer
	start := time.Now()
	u := g.cfg.Upstreams[t.Upstream]
	body, err := req.bodyFor(t, u.API)
	if err != nil {
		return nil, &unsupported{err}
	}
	path := map[string]string{apiResponses: "/responses"}[u.API]
	if path == "" {
		path = "/chat/completions"
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(u.BaseURL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	out.Header.Set("Content-Type", "application/json")
	if u.APIKeyEnv != "" {
		out.Header.Set("Authorization", "Bearer "+os.Getenv(u.APIKeyEnv))
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(out.Header))
	resp, err := g.clients[t.Upstream].Do(out)
	if err != nil {
		span.SetStatus(codes.Error, "no answer")
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	firstByte.WithLabelValues(req.model, t.Upstream).Observe(since(start))
	return resp, nil
}

func retryable(status int) bool { return status == http.StatusTooManyRequests || status >= 500 }

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func copyBody(w io.Writer, body io.Reader) (usage, error) {
	raw, err := io.ReadAll(body)
	var parsed struct {
		Usage usage `json:"usage"`
	}
	_ = json.Unmarshal(raw, &parsed) // an error body has no usage, and is passed on as it is
	if _, werr := w.Write(raw); err == nil {
		err = werr
	}
	return parsed.Usage, err
}

// copyStream forwards server-sent events as they arrive and reads the token counts on the way past.
func copyStream(w http.ResponseWriter, body io.Reader, wantUsage bool) (usage, error) {
	var used usage
	var clientErr error
	flush := http.NewResponseController(w).Flush
	lines := bufio.NewReaderSize(body, 32<<10)
	dropBlank := false
	for {
		line, err := lines.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(line, []byte("data: ")); ok && bytes.Contains(data, []byte(`"usage"`)) {
			var chunk struct {
				Usage   *usage            `json:"usage"`
				Choices []json.RawMessage `json:"choices"`
			}
			if json.Unmarshal(data, &chunk) == nil && chunk.Usage != nil {
				used = *chunk.Usage
				if !wantUsage && len(chunk.Choices) == 0 { // we asked for this chunk, the client did not
					line, dropBlank = nil, true
				}
			}
		} else if dropBlank && len(bytes.TrimSpace(line)) == 0 {
			line, dropBlank = nil, false
		}
		if len(line) > 0 && clientErr == nil {
			if _, clientErr = w.Write(line); clientErr == nil {
				clientErr = flush()
			}
		}
		if err == io.EOF {
			return used, clientErr
		}
		if err != nil {
			return used, err
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError uses OpenAI's error shape, so their client libraries raise the right exception.
func writeError(w http.ResponseWriter, status int, code, message string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"message": message, "type": kind, "code": code, "param": nil}})
}
