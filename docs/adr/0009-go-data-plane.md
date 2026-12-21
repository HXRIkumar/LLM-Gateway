# ADR-0009: The request path moves to Go

**Status:** accepted, on condition of the overhead measurement below.

## Context

A gateway spends its life holding slow streams open and copying bytes. The Python service does this
in one event loop per process, so parsing one large request delays every open stream.

## Decision

A Go service in `gateway/` takes over `/v1/chat/completions` and `/v1/models`: authentication, rate
limits, budgets, routing, fallback and streaming. The Python service stays as the control plane.

Behaviour worth knowing:

- **Budgets reserve first.** A request reserves its worst-case cost and settles for the real one.
  Checking only past spending lets parallel requests through together.
- **No second try once an answer has started.** Half an answer cannot be taken back.
- **Unknown request fields pass through**, so a new API parameter needs no release here.
- **A client's mistake is not retried.** Only 429, 5xx and network errors move on to the next target.

## Consequences

- Two languages in one repository.
- Budgets and rate limits live in Redis when `redis_url` is set, so several gateways share them. Each
  check and its update are one script: between two commands another gateway could spend the same money.
- If Redis is down, requests are refused, because money that cannot be counted is not spent. Rate
  limits are skipped instead: they protect the servers, and refusing everybody would not.
- A gateway that dies leaves its reservations charged. A crash can make a tenant spend less than
  their budget, never more.
- Breakers stay local. Each gateway finds out about a failing server on its own, after a few requests.

- With `balance: true` the gateway finds the model servers itself and gives each request to the least
  busy one. A Kubernetes service balances connections, and the gateway keeps its connections open, so
  a server added by autoscaling would otherwise get next to nothing.

## Was it worth it?

Measured on 2026-12-22 on an M4 MacBook Air that was also running other work. `gateway/bench` streams
40 tokens from a fake model server at a fixed pace, first directly and then through each gateway, in
turns. The table shows what each gateway **added** to the time to the first token.

| Users at once | Go, p50 | Go, p95 | Python, p50 | Python, p95 | Failed, Go | Failed, Python |
| --- | --- | --- | --- | --- | --- | --- |
| 8 | 0.6 ms | 1.2 ms | 22.6 ms | 48.5 ms | 0 of 80 | 0 of 80 |
| 64 | 1.7 ms | 6.0 ms | 76.7 ms | 188.8 ms | 0 of 640 | 2 of 640 |

The Python service ran two workers with 45 database connections each. With its default pool of 15 it
failed 661 of 768 requests at 64 users, because each request holds a connection while it waits.

The two do not do the same work. The Python service stores usage in PostgreSQL and limits in Redis on
the request path; in this run the Go one kept its budget in memory. So this shows what the new request
path costs, not that Python is slow. With budgets in Redis the Go gateway needs two more round trips.
