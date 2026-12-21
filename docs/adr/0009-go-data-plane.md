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

## How this could turn out wrong

If the measured overhead at 64 concurrent streams is no better than the Python service's, the rewrite
was not worth it. The comparison will be published either way.
