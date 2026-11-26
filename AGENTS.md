# AGENTS.md

## Style Guide

### General Principles

- Validate unknown values once at the boundary that owns them. Pass typed values inward instead of repeating type assertions and field validation. Do not defensively revalidate values already guaranteed by a schema, constructor, or internal type.
- Do not extract single-use helpers preemptively. Inline the logic at the call site unless the helper is reused, hides a genuinely complex boundary, or has a clear independent name that improves the caller.
- Before adding complexity for a speculative or vanishingly unlikely race or security edge case, explain the concrete failure mode, likelihood, and complexity cost to the user and get their buy-in. Do not silently expand scope for theoretical robustness.
- Avoid using `any` (`interface{}`) when a concrete type or a more specific interface can be used.
- Do not define interfaces before they are needed. Prefer small interfaces defined by the consumer rather than the implementer.
