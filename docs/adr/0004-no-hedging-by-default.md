# 0004 Hedged requests are not on by default

## Context
Hedging (sending a second copy of a slow batch after the 95th-percentile latency) cuts tail latency in services that pay per connection. Here every request is billed by tokens.

## Decision
Hedging was in the platform during development. On dev it lowered statement success from 96.8% to 95.5% and pushed statements within their cost quote from 99.9% to 90.6%: the hedge is a second bill for the same rows, and during a brownout it adds load exactly when the endpoint is slow. It stays as the `plus_hedging` ablation.

## Consequences
The platform's tail latency on small statements relies on fair share and batching rather than duplicate work. Hedging could come back for interactive statements only, with its cost counted against the quote before sending.
