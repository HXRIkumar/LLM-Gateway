<div align="center">

# Conduit

**One door to every AI model your apps use. When the budget is spent, the spending stops.**

<!-- TOP PICTURE: to change the look, replace docs/images/hero.gif and keep the name. The first frame must work as a still. -->
<img src="docs/images/hero.gif" width="620" alt="50 requests arrive at the same moment and the budget covers only a few. 9 are answered and 41 are refused at no cost. The budget holds: $0.009 of $0.010 spent.">

<sub>From a test in this repo. The AI model is a stand-in, so the prices are made up and the counting is real.</sub>

</div>

A bug makes your app ask an AI model the same thing thousands of times in one night. A normal check only looks at what
was already spent, so it lets them all through, and you find out from the bill. **Conduit sets the money aside before
each request goes out.** When the budget is gone, it says no.

- **The budget holds.** Over 41,247 requests, what it charged matched what was used, to the last digit: $4.95.
- **A server can go away and nobody notices.** I took one gateway and one model server away under load. 0 of 8,142 requests failed.
- **You don't feel it's there.** With 64 people using it at once, it usually adds less than 2 thousandths of a second.

<div align="center">

**[▶ Watch the demo](#watch-the-demo)** &nbsp; · &nbsp; **[Try it](#try-it)**

</div>

## Watch the demo

<!-- DEMO VIDEO: put the new video here when it is ready, and point the "Watch the demo" link at it. -->

Conduit works behind other products. You can see it at work in [Switchboard](https://github.com/HXRIkumar/switchboard#readme),
my AI customer support, where the agent reaches its models through it.

---

# For engineers

[![Gateway](https://github.com/HXRIkumar/LLM-Gateway/actions/workflows/gateway.yml/badge.svg?branch=main)](https://github.com/HXRIkumar/LLM-Gateway/actions/workflows/gateway.yml)

[How it works](#how-it-works) · [Try it](#try-it) · [Full results](#full-results) · [The Python side](#the-python-side) · [Limits](#limits) · [Decisions](docs/adr)

## How it works

Your app talks to Conduit as if it were OpenAI. The part that carries requests is in Go: [`gateway/`](gateway)
serves `/v1/chat/completions` and `/v1/models`, and an OpenAI client works with it unchanged.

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

## Try it

**See the budget hold.** You need Go. No key, no database:

```bash
git clone https://github.com/HXRIkumar/LLM-Gateway && cd LLM-Gateway/gateway
go test -race -v -run 'Overspend|ShareOneBudget' .
```

**Send a request through it,** still without a real key. From the same folder, start a stand-in model server and the gateway:

```bash
sed "s/0\{64\}/$(printf %s my-key | shasum -a 256 | cut -d' ' -f1)/" conduit.example.yaml > conduit.yaml
go run ./bench -serve :8000 &
go run . -config conduit.yaml &
```

Wait a few seconds until both are running, then ask:

```bash
curl -N localhost:8080/v1/chat/completions -H "Authorization: Bearer my-key" \
  -d '{"model":"support","stream":true,"messages":[{"role":"user","content":"Hello"}]}'
```

**Use real models.** Put your servers and models in `conduit.yaml`, set `OPENAI_API_KEY`, and point your OpenAI client's
`base_url` at `http://localhost:8080/v1`.

**Check it.** `go test -race ./...` runs every test.

## Full results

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

The full table of restarts, with the runs that went wrong, is in
[Switchboard's cluster notes](https://github.com/HXRIkumar/switchboard/blob/main/deploy/k8s/README.md#pods-deleted-under-load-64-users).
Killing three model servers with no warning in the middle of their answers did lose the 24 answers they were writing.

## The Python side

The Python service came first and still does what the Go one does not: minting keys, storing policies, usage history,
caching and dashboards. The two do not share a configuration yet. Its design is in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

<details>
<summary><b>What it does</b></summary>
<br>

- **Drop-in OpenAI compatibility** — a stock OpenAI SDK works unmodified; just change `base_url`.
- **Multi-provider** — OpenAI and Ollama today; a clean adapter contract for Anthropic, Gemini, Bedrock, vLLM, and anything next.
- **Reliable by default** — retries with backoff, per-provider circuit breakers, health checks, automatic fallback.
- **Cost & governance** — API keys, token-bucket rate limits, per-key/org budgets, usage and cost accounting.
- **Intelligent routing** — cost-, latency-, and capability-aware model selection behind declarative policies.
- **Observable** — OpenTelemetry traces, Prometheus metrics, Grafana dashboards for cost, latency, tokens, and errors.
- **Optimized** — exact + semantic response caching, in-flight dedup, opt-in replay, pre-flight cost estimation (`POST /v1/estimate`), error-rate adaptive routing, and a `conduit bench` harness.

</details>

<details>
<summary><b>Run it with Docker</b></summary>
<br>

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

</details>

<details>
<summary><b>Metrics, traces and dashboards</b></summary>
<br>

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

</details>

<details>
<summary><b>Caching and cost</b></summary>
<br>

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

</details>

To work on it: `make install`, then `make check` runs lint, types and tests. The house rules are in
[docs/CONVENTIONS.md](docs/CONVENTIONS.md).

## Limits

- Everything was measured on one laptop with stand-in model servers. The numbers are about the gateway, not a model.
- Each gateway finds out about a failing server on its own, after a few requests.
- A gateway killed without warning can lose events it had not sent to Kafka yet. The same numbers are in its log.
- The check on a small model's answer finds broken answers, not unwise ones.
- An answer that has started can't move to another server. Half of it has already been read.

## Licence

I have not chosen a licence yet, so please ask me before you reuse the code.
