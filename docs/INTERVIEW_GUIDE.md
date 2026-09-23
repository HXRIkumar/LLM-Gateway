# Conduit LLM Gateway interview guide

## 30-second explanation

Conduit is a FastAPI gateway that exposes an OpenAI-compatible endpoint in front of multiple model providers. It centralizes authentication, rate limits, routing, retries, fallbacks, caching, usage accounting, and observability so each client application does not have to implement those concerns independently.

## Architecture in one minute

Run `conduit architecture` to print the request lifecycle without starting PostgreSQL, Redis, or a model provider:

1. Authenticate the gateway key and resolve the organization.
2. Validate and normalize the OpenAI-compatible request into domain schemas.
3. Apply preflight budget, rate-limit, and request-classification policies.
4. Route to an eligible provider using policy, capability, health, cost, and latency.
5. Execute with cache checks, duplicate suppression, bounded retries, and fallbacks.
6. Record usage, cost, metrics, and traces without exposing secrets or prompt bodies.
7. Return an OpenAI-compatible response or normalized error.

The domain core follows a hexagonal boundary and does not depend on FastAPI, PostgreSQL, Redis, or any model provider. Services orchestrate that core and the external adapters; some current service modules still import database models directly, which is a coupling to improve rather than hide.

## Files to know

- `src/conduit/api/`: HTTP routes and request boundaries.
- `src/conduit/domain/`: provider-independent schemas and rules.
- `src/conduit/providers/`: adapters and provider registry.
- `src/conduit/services/`: routing, reliability, caching, budgets, and benchmarks.
- `src/conduit/infra/`: PostgreSQL and Redis adapters.
- `src/conduit/architecture.py`: dependency-free request map added for onboarding.
- `tests/unit/test_architecture.py`: proves the map can run without infrastructure.

## Likely interview questions

### Why put a gateway in front of model providers?

It gives applications one stable contract and moves shared concerns such as retries, budgets, provider selection, and telemetry into one place.

### What is a circuit breaker?

It stops sending requests to a provider that is repeatedly failing. After a cooldown, the gateway allows a limited probe so the provider can re-enter rotation when healthy.

### What should be retried?

Only transient failures such as timeouts, connection errors, and selected server errors. Client validation errors should not be retried because the same input will fail again.

### Why use PostgreSQL and Redis?

PostgreSQL stores durable identities, policies, and usage records. Redis supports fast, shared state such as rate-limit counters, cache entries, and coordination across workers.

### What did this learning edition add?

It added the dependency-free `conduit architecture` command, unit coverage for it, and this concise interview walkthrough.

## Five-minute revision checklist

- Recite the seven request stages.
- Explain retry versus fallback.
- Explain why the API is OpenAI-compatible.
- Name one durable PostgreSQL responsibility and one fast Redis responsibility.
- State the limitation: a real provider still requires its own credentials or a local model.
