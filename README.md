<div align="center">

# CONDUIT

**One OpenAI-compatible API in front of every model server.**<br>
It adds 2 ms, never overspends a budget, and can stop without failing a request.

[![Gateway](https://github.com/HXRIkumar/LLM-Gateway/actions/workflows/gateway.yml/badge.svg)](https://github.com/HXRIkumar/LLM-Gateway/actions/workflows/gateway.yml)
![Go](https://img.shields.io/badge/request_path-Go-00ADD8?logo=go&logoColor=white)
![Python](https://img.shields.io/badge/control_plane-Python-3776AB?logo=python&logoColor=white)

[Measured](#measured) · [The gateway in Go](#the-gateway-in-go) · [The control plane in Python](#the-control-plane-in-python) · [Decisions](docs/adr)

</div>

## Measured

What the gateway **adds** to the time to the first token. A fake model server streams at a fixed pace;
the load goes to it directly and through each gateway, in turns ([method and caveats](docs/adr/0009-go-data-plane.md#was-it-worth-it)).

| Users at once | Go, p50 | Go, p95 | Python, p50 | Python, p95 |
| ---: | ---: | ---: | ---: | ---: |
| 8 | **0.6 ms** | **1.2 ms** | 22.6 ms | 48.5 ms |
| 64 | **1.7 ms** | **6.0 ms** | 76.7 ms | 188.8 ms |

On Kubernetes, with two gateways and 64 users ([Switchboard's cluster](https://github.com/HXRIkumar/switchboard/tree/main/deploy/k8s)):

| | |
| --- | --- |
| Requests that failed while a gateway and a model server were deleted | 0 of 8,142 (7 of 9,454 before the [fix](https://github.com/HXRIkumar/LLM-Gateway/pull/8)) |
| Metered cost against charged budget, 41,247 requests | $4.9501691 and $4.9501691 |

Everything ran on one laptop. The model servers were stand-ins, so this is about the gateway, not a model.

## The gateway in Go

[`gateway/`](gateway) serves `/v1/chat/completions` and `/v1/models`. An OpenAI client works with it
unchanged.

```mermaid
flowchart LR
  A[Your app<br/>OpenAI SDK] --> G[Conduit]
  G -- "1. try the small model" --> S[vLLM]
  G -- "2. if its answer is broken<br/>or it is down" --> L[OpenAI]
  G <-- "budgets, rate limits" --> R[(Redis)]
  G -- "one event per request" --> K{{Kafka}}
  G -. traces, metrics .-> O[OpenTelemetry<br/>Prometheus]
```

- **Budgets that parallel requests cannot overspend.** A request reserves its worst case first and
  settles for the real cost. Checking only past spending lets many requests through together. A request
  that sets no longest answer is given one, 4,096 tokens, or the worst case would be a guess.
- **Small model first.** An answer marked `check` is held until its tool calls match the schemas in the
  request. A broken one goes to the next model, and the reason is in `X-Conduit-Escalated`.
- **No second try once an answer has started.** Half an answer cannot be taken back.
- **The least busy server gets the request.** Kubernetes balances connections, and a gateway keeps its
  connections open, so a new server would get next to nothing.
- **It can stop.** It asks clients to connect elsewhere, finishes what it is streaming, then leaves.
- **Chat in, Responses API out**, for models that only reason and use tools together there.

```bash
cd gateway
cp conduit.example.yaml conduit.yaml      # upstreams, models, tenants
OPENAI_API_KEY=... go run . -config conduit.yaml
go test -race ./...
go run ./bench -serve :9000               # the fake model server, to measure on your own machine
```

**Limits.** Circuit breakers are per gateway. A gateway that is killed without warning can lose events it
had not sent to Kafka yet; the same numbers are in its log. The check finds broken answers, not unwise ones.

## The control plane in Python

The Python service came first and still does what the Go one does not: minting keys, storing policies,
usage history, caching and dashboards. The two do not share a configuration yet.

### Why

Applications should solve business problems, not babysit AI infrastructure. Today every app wires up provider SDKs, retries, fallbacks, rate limits, budgets, logging, and tracing by hand — and re-does it for the next provider.

Conduit is the control plane that owns all of it. Point your existing OpenAI client at Conduit and it decides, per request: which provider, which model, whether to retry, fall back, cache, or reject; whether the budget and rate limits allow it; and how the request is logged and traced. Your code changes the `base_url` and nothing else.

### What it does

- **Drop-in OpenAI compatibility** — a stock OpenAI SDK works unmodified; just change `base_url`.
- **Multi-provider** — OpenAI and Ollama today; a clean adapter contract for Anthropic, Gemini, Bedrock, vLLM, and anything next.
- **Reliable by default** — retries with backoff, per-provider circuit breakers, health checks, automatic fallback.
- **Cost & governance** — API keys, token-bucket rate limits, per-key/org budgets, usage and cost accounting.
- **Intelligent routing** — cost-, latency-, and capability-aware model selection behind declarative policies.
- **Observable** — OpenTelemetry traces, Prometheus metrics, Grafana dashboards for cost, latency, tokens, and errors.
- **Optimized** — exact + semantic response caching, in-flight dedup, opt-in replay, pre-flight cost estimation (`POST /v1/estimate`), error-rate adaptive routing, and a `conduit bench` harness.

### Architecture at a glance

```mermaid
flowchart LR
    classDef actionNode fill:#0E7C66,stroke:#0A5C4C,stroke-width:2px,color:#FFFFFF;
    classDef dataNode fill:#6C3483,stroke:#4A235A,stroke-width:2px,color:#FFFFFF;
    classDef termNode fill:#2C3E50,stroke:#1B2631,stroke-width:2px,color:#FFFFFF;
    classDef extNode fill:#566573,stroke:#2C3E50,stroke-width:2px,color:#FFFFFF;

    App["Your app (OpenAI SDK)"]:::termNode --> C["Conduit gateway"]:::actionNode
    C --> S[("Postgres + Redis")]:::dataNode
    C --> P1["OpenAI"]:::extNode
    C --> P2["Ollama"]:::extNode
    C --> P3["… more providers"]:::extNode
```

Conduit uses a hexagonal design: a thin FastAPI edge, an orchestration pipeline, a pure domain core (schemas, routing, reliability), and adapters for providers and infrastructure. Full design in [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md).

### Quickstart

**Prerequisites:** Docker (with Compose) — and at least one upstream to route to:
an OpenAI API key, or a local [Ollama](https://ollama.com) with a model pulled.

```bash
git clone https://github.com/HXRIkumar/LLM-Gateway && cd LLM-Gateway
cp .env.example .env
```

Edit `.env` and point Conduit at an upstream:

- **OpenAI:** set `CONDUIT_OPENAI_API_KEY=sk-...` (models `gpt-4o`, `gpt-4o-mini`).
- **Ollama:** run `ollama serve` and `ollama pull llama3.2`, then set
  `CONDUIT_OLLAMA_BASE_URL=http://host.docker.internal:11434` (models `llama3.2`,
  `llama3.1`, `qwen2.5`).

Bring up the stack (API + Postgres + Redis) and mint a key:

```bash
make up                                        # builds + starts; API on :8080
curl -s localhost:8080/healthz                 # -> {"status":"ok"}
curl -s localhost:8080/readyz                  # -> dependencies all "ok"
docker compose exec api conduit keys create    # prints a ck-... key ONCE — save it
```

Point a stock OpenAI client at Conduit — only the `base_url` changes:

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="ck-your-conduit-key")

resp = client.chat.completions.create(
    model="gpt-4o-mini",              # or "llama3.2" — Conduit routes by model
    messages=[{"role": "user", "content": "Hello from Conduit"}],
)
print(resp.choices[0].message.content)

# Streaming works the same way:
for chunk in client.chat.completions.create(
    model="gpt-4o-mini",
    messages=[{"role": "user", "content": "Stream it"}],
    stream=True,
):
    print(chunk.choices[0].delta.content or "", end="")
```

Or with `curl`:

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer ck-your-conduit-key" \
  -H "Content-Type: application/json" \
  -d '{"model": "gpt-4o-mini", "messages": [{"role": "user", "content": "Hello"}]}'
```

`make down` stops the stack. Working locally without Docker? `make install` then
`make dev` runs the API against your own Postgres/Redis, and `make key` mints a
key from the host.

### Observability

Conduit ships with the full observability stack behind a compose profile:

```bash
make up-observability   # api + postgres + redis + otel-collector + prometheus + grafana
```

- **Metrics** — the API exposes Prometheus metrics at `http://localhost:8080/metrics`
  (gated by `CONDUIT_METRICS_ENABLED`, on by default). Prometheus scrapes it at
  `http://localhost:9090`.
- **Traces** — spans are exported over OTLP/HTTP to the OpenTelemetry Collector
  (set `CONDUIT_OTEL_EXPORTER_OTLP_ENDPOINT`; unset = no-op). The bundled collector
  logs received spans; point its exporter at Tempo/Jaeger for a real backend.
- **Dashboards** — Grafana at `http://localhost:3000` (admin / admin) auto-provisions
  the Prometheus datasource and three dashboards: **Gateway Overview**,
  **Per-Provider**, and **Governance**.

By design, secrets, API keys, and prompt/response bodies never appear in logs,
spans, or metric labels, and metric label cardinality stays bounded — see
[ADR-0007](docs/adr/0007-observability.md).

### Optimization

Conduit cuts cost and latency without any client change (all opt-in or transparent):

- **Caching** — identical deterministic requests (`temperature == 0`, no tools/vision)
  are served from Redis with no upstream call, for both unary and streaming;
  `Cache-Control: no-store` bypasses. A **semantic** near-match cache (embedding +
  vector index, off by default) serves paraphrases above a similarity threshold.
- **In-flight dedup** — concurrent identical requests collapse into one upstream call.
- **Cost prediction** — `POST /v1/estimate` returns the pre-flight cost of the chosen
  route and alternatives (a Conduit extension; the chat contract is unchanged).
- **Replay** — opt-in capture (`CONDUIT_REPLAY_CAPTURE_ENABLED`) + `POST /v1/admin/replays/{id}`
  to re-run a captured request through the current pipeline, optionally under a
  different routing policy.
- **Adaptive routing** — the balanced strategy de-weights a provider whose error rate
  is climbing and lets it recover, from worker-maintained rolling aggregates.
- **Benchmarking** — `conduit bench` reports latency percentiles, throughput, cost,
  and error rate across providers/models (mocked by default, `--live` for real):

```
PROVIDER   MODEL                    REQ   ERR%    p50ms    p95ms    p99ms     RPS      COST$
ollama     llama3.2                  10   0.0%      2.5      2.6      2.6  1209.0   0.000000
openai     gpt-4o-mini               10   0.0%      2.6      2.6      2.6  1271.0   0.000075
```

See [ADR-0008](docs/adr/0008-optimization.md) for the caching, dedup, semantic,
replay-privacy, and adaptive-routing design.

## Feature roadmap

| Phase | Theme | Highlights |
|---|---|---|
| **1 — MVP** | A real product | OpenAI-compatible API, OpenAI + Ollama, auth, streaming, Docker |
| **2 — Reliability** | Production infra | Redis, rate limits, budgets, usage, retries, circuit breakers, fallback, workers |
| **3 — Routing** | Smart selection | Cost / latency / capability-aware routing, declarative policies, classification |
| **4 — Observability** | See everything | OpenTelemetry, Prometheus, Grafana, traces, cost & latency dashboards |
| **5 — Optimization** | Do more with less | Semantic caching, dedup, replay, cost prediction, adaptive routing, benchmarking |

Details and per-phase acceptance criteria: [`docs/ROADMAP.md`](docs/ROADMAP.md).

## Project layout

```
conduit/
├── CLAUDE.md                 # working rules for this codebase
├── README.md
├── pyproject.toml            # uv-managed; Python 3.12+
├── Makefile                  # task runner (make check, make up, …)
├── Dockerfile                # multi-stage image
├── docker-compose.yml        # api + postgres + redis (+ observability profile)
├── .env.example
├── docs/
│   ├── ROADMAP.md            # mission, non-goals, phased plan
│   ├── ARCHITECTURE.md       # system design + C4/Mermaid diagrams
│   ├── CONVENTIONS.md        # coding standards, testing, git
│   ├── adr/                  # architecture decision records
│   └── phases/               # concrete task checklists per phase
└── src/conduit/              # the control plane service
```

## Development

```bash
make install     # uv sync + pre-commit hooks
make dev         # run the API with autoreload
make check       # lint + types + tests (run before every commit)
```

Standards, testing strategy, and workflow: [`docs/CONVENTIONS.md`](docs/CONVENTIONS.md).

## Contributing

Conduit aims to be adopted by engineering teams, so quality is the bar: production-worthy features, clean abstractions with recorded reasons, and tests for everything. Read [`CLAUDE.md`](CLAUDE.md), [`docs/ROADMAP.md`](docs/ROADMAP.md), and the relevant ADRs before opening a PR. Adding a provider should be a small, well-tested change against the adapter contract.

## License

TBD (an OSI-approved license — e.g. Apache-2.0 — recommended before public release).
