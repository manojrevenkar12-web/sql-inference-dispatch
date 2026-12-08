# sql-inference-dispatch

A runtime for AI functions called from SQL. A statement such as

```sql
SELECT ticket_id FROM tickets
WHERE AI_FILTER(PROMPT('Is this customer asking for a refund? {0}', body));
```

turns into one model call per row: a few hundred for a filtered table, millions for a full scan. Someone has to batch those calls, share the model endpoints between every running statement, survive the endpoint slowing down or failing, keep to the cost the user was quoted, and return an answer for each row, or a NULL with a reason, before the statement's deadline. This repository is that layer, written in Go, with a study that measures it against the two designs people usually start with.

> **Generated file.** Prose lives in `docs/README.template.md`; every number comes from `results/` through `go run ./cmd/sid readme`. Do not edit README.md by hand.

The held-out worlds have not been run yet. Numbers below are from the dev worlds the designs were tuned on.

## Results at a glance

1,456 SQL statements over 19,918,165 rows, from 14 accounts, against two simulated model endpoints (a text LLM and a vision LLM) that slow down, rate-limit and fail on a schedule. Every design sees exactly the same statements, faults and random draws.

| | Per-row calls | Static batching | **This platform** |
|---|---:|---:|---:|
| Statements that succeed | 31.0% | 85.8% | **96.8%** |
| Small statements answered within 30 s | 30.0% | 70.4% | **92.1%** |
| Medium statements answered within 10 min | 0.0% | 86.1% | **93.2%** |
| Statements within their cost quote | 94.3% | 100.0% | **99.9%** |
| Requests sent per 1,000 rows | 440.1 | 33.7 | **19.4** |
| Requests rate-limited (429) | 5,219,060 | 57,419 | **121** |
| Peak rows held in the dispatcher | 10,519 | 944,246 | **90,035** |
| Credits per 1,000 answered rows | 4.818 | 0.709 | **0.690** |

The platform succeeds on **96.8%** of statements, against 85.8% for static batching and 31.0% for one call per row. Gain over static batching, paired by statement: **+11.0 pts (95% interval +9.4 pts to +12.7 pts)**.

![Statement success by design](docs/charts/success.svg)

![Rows answered per minute through the fault windows](docs/charts/throughput.svg)

During the text-model brownout the platform sends less than static batching: adaptive concurrency backs off while the endpoint is slow, instead of piling 429s and timeouts onto it. When the endpoint recovers it clears the backlog faster, and small statements were not waiting behind large ones in the meantime.

Fault windows in these worlds:

- `text-llm` from minute 35 for 18 min: latency ×4, errors 25.0%, capacity ×0.6
- `vision-llm` from minute 85 for 9 min: latency ×1, errors 100.0%, capacity ×1

## Pre-registered claims

The claims below were written into `configs/claims.json` and committed before the held-out worlds were run. `results/heldout.lock` records the hash of the claims file; `sid heldout` refuses to run a second time.

Checked against dev only (15 of 15 hold); the held-out run decides.

| Claim (written before the held-out run) | Threshold | Observed | Held |
|---|---:|---:|:---:|
| At least 90% of statements succeed on the platform | >= 0.9 | 0.9677 | yes |
| The platform's gain in statement success over static batching has a lower 95% bound of at least 5 points | >= 0.05 | 0.09409 | yes |
| The platform succeeds on at least 40 points more statements than per-row calls | >= 0.4 | 0.6573 | yes |
| At least 85% of small statements are answered within 30 seconds | >= 0.85 | 0.9214 | yes |
| At least 97% of statements cost no more than their quote's upper bound | >= 0.97 | 0.9993 | yes |
| Without backpressure the dispatcher holds at least 5 times more rows in memory | >= 5 | 12.93 | yes |
| Per-row calls send at least 10 times more requests than the platform | >= 10 | 22.67 | yes |
| The circuit breaker at least halves retries | <= 0.5 | 0.3021 | yes |
| At most 1% of the platform's requests are rate-limited | <= 0.01 | 0.000313 | yes |
| Fair share between statements adds at least 5 points of statement success | >= 0.05 | 0.112 | yes |
| Answering repeated values from cache saves at least 5% of credits | >= 0.05 | 0.09814 | yes |
| The platform spends no more credits per successful row than static batching | <= 1 | 0.9738 | yes |
| The stratified gate stops at least 75% of model versions that break a stratum | >= 0.75 | 0.871 | yes |
| A gate on the average stops at most 20% of them | <= 0.2 | 0.03226 | yes |
| The stratified gate blocks at most 3 good versions of 120 | <= 3 | 0 | yes |

## What each piece is worth

Each row removes (or adds) one mechanism from the platform and reruns the same worlds. Sorted by statement success.

| Change to the platform | Success | vs platform | Small within 30 s | Peak queued rows | Retries | 429s | What the piece protects |
|---|---:|---:|---:|---:|---:|---:|---|
| `minus_row_errors` | 33.9% | -62.9 pts | 49.1% | 46,716 | 35,450 | 287 | the statement from one bad row (row-level NULL, 1% tolerance) |
| `minus_fair_share` | 85.6% | -11.2 pts | 72.8% | 95,204 | 82,318 | 109 | small statements behind large ones (per-statement processor sharing) |
| `minus_adaptive_concurrency` | 88.6% | -8.2 pts | 92.3% | 22,636 | 670,694 | 19,109 | the endpoints from overload when they slow down (AIMD on latency and 429s) |
| `plus_hedging` | 95.5% | -1.3 pts | 92.4% | 89,994 | 78,475 | 153 | tail latency, at a cost (rejected on dev: see ADR 0004) |
| `minus_breaker` | 96.0% | -0.8 pts | 92.2% | 90,080 | 241,571 | 3,338 | the endpoints and the retry bill during an outage |
| `minus_backpressure` | 96.9% | +0.1 pts | 92.3% | 1,164,465 | 85,609 | 183 | the dispatcher's memory (caps queued rows per statement) |
| `minus_token_batching` | 97.0% | +0.2 pts | 92.0% | 76,198 | 167,011 | 1,422 | batch latency on long inputs (token cap as well as row cap) |
| `minus_cache` | 97.0% | +0.3 pts | 92.3% | 90,344 | 84,351 | 122 | credits on repeated values |
| `minus_retry_budget` | 97.1% | +0.3 pts | 91.7% | 89,930 | 74,902 | 116 | the endpoints from a retry storm (caps retried rows at 15% of sent rows) |

Not every piece buys statement success. Backpressure, the retry budget and the cache can score within a few tenths of a point of the platform, or above it, on success alone; they exist for the dispatcher's memory, the endpoints' health and the bill, and their columns show that. Hedging was in the platform during development and was taken out: on dev it cost 1.3 points of success and pushed 9% of statements over their quote, because a hedged request is a second bill for the same rows (ADR 0004).

### By statement size and column type

| Statement | Per-row calls | Static batching | This platform |
|---|---:|---:|---:|
| small | 46.1% | 81.6% | 95.5% |
| medium | 0.0% | 93.7% | 99.2% |
| large | 0.0% | 96.8% | 100.0% |
| text column | 30.9% | 92.0% | 97.1% |
| image column | 33.1% | 64.6% | 94.5% |
| document column | 29.3% | 50.5% | 97.0% |

### Latency and work done

| Design | Success | Small p50 | Small p99 | Medium p50 | Large p50 | Retries | Breaker opens | Cache hits |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `naive` | 31.0% | 12.0 s | 2.2 min | -1.0 s | -1.0 s | 3,372,041 | 0 | 0 |
| `static_batch` | 85.8% | 2.8 s | 2.6 min | 18.0 s | 72.0 s | 2,157,622 | 0 | 0 |
| `platform` | 96.8% | 2.6 s | 2.1 min | 11.1 s | 72.3 s | 72,987 | 9 | 1,975,871 |

## Quality gate for a new model version

Cost and uptime are half the problem; the other half is a model version that answers worse. A new version is shadowed on a sample of rows per stratum (function × input type) and compared, paired, with the current one. A single threshold on the pooled average lets a version through that is fine on text and broken on images, because images are a small share of rows. The stratified gate blocks a stratum whose one-sided lower bound falls below the tolerance.

| Gate | Broken versions shipped | Good versions blocked |
|---|---:|---:|
| None | 31 of 31 | 0 |
| One threshold on the pooled average | 30 of 31 | 0 of 89 |
| **Per stratum (function × input), one-sided bound** | **4 of 31** | **0 of 89** |

## How it works

```
                       ┌────────────── dispatcher (internal/dispatch) ───────────────┐
SQL statement ──scan──▶│ cost quote from a 200-row sample (+12%), retries stop at it │
 (rows stream in)      │ backpressure: at most 4,096 rows queued per statement      │
                       │ cache: same account, function, prompt, model and value     │
                       │ fair share: the statement with the least recent service    │──▶ text-llm   (24 × 4 slots)
                       │   goes next, so a 50-row query is not stuck behind 250k    │──▶ vision-llm (12 × 2 slots)
                       │ batches of up to 64 rows or 48k tokens, 150 ms max wait    │
                       │ per model: AIMD concurrency on latency and 429s,           │
                       │   circuit breaker with a half-open probe,                  │
                       │   retries with backoff inside a 15% retry budget           │
                       │ per row: value, or NULL + reason; the statement fails only │
                       │   when more than 1% of rows hit platform or model failures │
                       └─────────────────────────────────────────────────────────────┘
```

The dispatcher is a pure state machine: `Pump(now)` returns the batches to send, `Complete(now, batch, outcome)` takes the answer back. The study drives it with a virtual clock and a discrete-event simulator; the service drives the same code with the wall clock. Nothing in the engine knows which one is calling.

| Folder | What is in it |
|---|---|
| `internal/dispatch` | the engine: scan, batching, fair share, AIMD, breaker, retries, cache, quote, row errors |
| `internal/backend` | simulated model endpoints: slots, token-rate limit, latency from prefill and decode, stragglers, faults |
| `internal/workload` | statements, rows, accounts and duplicate values, generated from a seed; dev and held-out worlds |
| `internal/sim` | discrete-event loop that runs a design over a world |
| `internal/gate` | shadow evaluation and the stratified release gate |
| `internal/lab` | the study, claims, held-out lock, this README and its charts |
| `internal/server`, `cmd/dispatchd` | the HTTP service |
| `clients/python` | DuckDB functions `ai_filter`, `ai_classify`, `ai_extract`, `ai_complete` that call the service |
| `configs/` | the world, the designs, the claims; every setting lives here, not in code |
| `docs/adr` | why the main choices were made |

## Run it

Needs Go 1.24. No dependencies outside the standard library.

```bash
go test -race ./...                 # unit, engine and service tests
go run ./cmd/sid dev                # every design on the dev worlds (about 3 minutes on 4 cores); prints the result hash
go run ./cmd/sid claims             # check the claims against the latest results
go run ./cmd/sid readme             # regenerate this README and docs/charts
```

The service:

```bash
go run ./cmd/dispatchd -addr :8080 -speed 0.1     # model latency scaled to 10%
curl -s localhost:8080/v1/quote -d '{"function":"AI_COMPLETE","prompt":"summarise","rows":["…","…"]}'
curl -s localhost:8080/v1/statements -d '{"function":"AI_FILTER","prompt":"Is this a refund request?","rows":["…"],"deadline_s":60}'
curl -s localhost:8080/v1/faults -d '{"model":"text-llm","seconds":30,"error":0.5}'   # rehearse an incident
curl -s localhost:8080/metrics
```

From DuckDB:

```python
import duckdb, sid_duckdb                      # clients/python
con = duckdb.connect()
sid_duckdb.register(con, "http://localhost:8080")
con.sql("SELECT id, ai_classify('topic', body, 'billing,delivery,other') FROM tickets")
```

`docker build -t sid . && docker run -p 8080:8080 sid` runs the service in a distroless image.

## Limits

- **The models are simulated.** Endpoint capacity, latency, rate limits and faults come from `configs/world.json`, not from measuring a real deployment. The shapes are realistic (prefill and decode costs, token-rate limits, 2% stragglers, brownouts), the absolute numbers are mine. The service's answers are deterministic placeholders, not model output.
- **REST, not gRPC.** The service speaks JSON over HTTP from the Go standard library. The sandbox this was built in could not download Go modules, so gRPC and Protobuf were not available; the engine does not depend on the transport, and a gRPC front end would replace `internal/server` only.
- **One dispatcher.** There is no multi-node coordination: fair share, the cache and the breakers are per process. In a warehouse with many query nodes those would need a shared view (or per-account routing to one dispatcher).
- **DuckDB sees vectors, not statements.** A DuckDB scalar function receives one vector (up to 2,048 rows) at a time, so one SQL query becomes several dispatcher statements. Inside the warehouse engine the dispatcher would see the whole statement.
- **Quality is simulated too.** The gate study draws model versions with known per-stratum quality; it shows the statistics of the gate, not a real model's behaviour.
- **Three worlds per split.** Intervals are bootstrapped over statements, not over worlds; three worlds cannot say much about rare events.

## Reproduce

Same code, same configs, same seeds: same numbers. Result hash for this README: `c3012a1b59718451` (dev: `c3012a1b59718451`). CI reruns the dev study and fails if the hash or this README changes.
