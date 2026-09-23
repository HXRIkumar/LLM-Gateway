"""Interview-friendly description of Conduit's request lifecycle."""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class RequestStage:
    """One canonical stage of the gateway request pipeline."""

    name: str
    purpose: str
    failure_behavior: str


REQUEST_LIFECYCLE = (
    RequestStage(
        "Authenticate",
        "Resolve the gateway key to its principal and organization.",
        "Reject unknown or inactive credentials before any provider work.",
    ),
    RequestStage(
        "Validate and normalize",
        "Parse the OpenAI-compatible request into domain schemas.",
        "Return a consistent client error for unsupported input.",
    ),
    RequestStage(
        "Preflight policy",
        "Check organization budgets, rate limits, and request classification.",
        "Reject before routing when policy, budget, or limits fail.",
    ),
    RequestStage(
        "Route",
        "Choose a provider and model from policy, capability, health, cost, and latency signals.",
        "Skip unhealthy circuits and select an eligible fallback.",
    ),
    RequestStage(
        "Execute reliably",
        "Check cache, collapse duplicate work, call the provider, and apply bounded retries.",
        "Retry transient failures, then fall back or return a normalized upstream error.",
    ),
    RequestStage(
        "Account and observe",
        "Record bounded metrics, traces, token usage, and cost without logging secrets.",
        "Observability failures must not expose prompts, keys, or provider credentials.",
    ),
    RequestStage(
        "Respond",
        "Return an OpenAI-compatible body or a correctly terminated SSE stream.",
        "Normalize provider failures into the documented OpenAI-shaped error envelope.",
    ),
)


def format_request_lifecycle() -> str:
    """Return a stable plain-text architecture map for the admin CLI."""
    lines = ["Conduit request lifecycle", ""]
    for number, stage in enumerate(REQUEST_LIFECYCLE, start=1):
        lines.extend(
            (
                f"{number}. {stage.name}",
                f"   Purpose: {stage.purpose}",
                f"   Failure: {stage.failure_behavior}",
            )
        )
    return "\n".join(lines)
