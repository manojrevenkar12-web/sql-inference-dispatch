# sql-inference-dispatch

A runtime for AI functions called from SQL. A statement such as

```sql
SELECT ticket_id FROM tickets
WHERE AI_FILTER(PROMPT('Is this customer asking for a refund? {0}', body));
```

turns into one model call per row: a few hundred for a filtered table, millions for a full scan. Someone has to batch those calls, share the model endpoints between every running statement, survive the endpoint slowing down or failing, keep to the cost the user was quoted, and return an answer for each row, or a NULL with a reason, before the statement's deadline. This repository is that layer, written in Go, with a study that measures it against the two designs people usually start with.

> **Generated file.** Prose lives in `docs/README.template.md`; every number comes from `results/` through `go run ./cmd/sid readme`. Do not edit README.md by hand.

Numbers below are from the held-out worlds (seeds [101 102 103]), run once after the claims were committed. Dev numbers are in `results/dev.json`.

## Results at a glance

1,792 SQL statements over 27,617,130 rows, from 14 accounts, against two simulated model endpoints (a text LLM and a vision LLM) that slow down, rate-limit and fail on a schedule. Every design sees exactly the same statements, faults and random draws.

| | Per-row calls | Static batching | **This platform** |
|---|---:|---:|---:|
| Statements that succeed | 9.3% | 68.1% | **92.0%** |
| Small statements answered within 30 s | 8.2% | 51.7% | **85.8%** |
| Medium statements answered within 10 min | 0.0% | 71.0% | **83.2%** |
| Statements within their cost quote | 95.9% | 99.9% | **99.8%** |
| Requests sent per 1,000 rows | 384.2 | 38.3 | **20.2** |
| Requests rate-limited (429) | 7,191,549 | 277,764 | **169** |
| Peak rows held in the dispatcher | 14,868 | 1,986,285 | **168,547** |
| Credits per 1,000 answered rows | 16.936 | 0.862 | **0.870** |

The platform succeeds on **92.0%** of statements, against 68.1% for static batching and 9.3% for one call per row. Gain over static batching, paired by statement: **+23.8 pts (95% interval +21.7 pts to +25.8 pts)**.

![Statement success by design](docs/charts/success.svg)

![Rows answered per minute through the fault windows](docs/charts/throughput.svg)

During the text-model brownout the platform sends less than static batching: adaptive concurrency backs off while the endpoint is slow, instead of piling 429s and timeouts onto it. When the endpoint recovers it clears the backlog faster, and small statements were not waiting behind large ones in the meantime.

Fault windows in these worlds:

- `text-llm` from minute 40 for 22 min: latency ×3, errors 35.0%, capacity ×0.5
- `vision-llm` from minute 45 for 14 min: latency ×2.5, errors 20.0%, capacity ×0.7
- `text-llm` from minute 95 for 25 min: latency ×1, errors 0.0%, capacity ×0.4
- `vision-llm` from minute 118 for 6 min: latency ×1, errors 100.0%, capacity ×1

### Dev against held-out

The held-out worlds have 25% more statements, more image and document columns, five times the corrupt inputs, and harder faults: both models degrade together, then the text model loses 60% of its capacity for 25 minutes, then the vision model goes down. Nothing was tuned on them.

| Platform | Dev (tuned on) | Held-out (run once) |
|---|---:|---:|
| Statements | 1,456 | 1,792 |
| Success | 96.8% | 92.0% |
| Gain over static batching | +11.0 pts | +23.8 pts |
| Small within 30 s | 92.1% | 85.8% |
| Within quote | 99.9% | 99.8% |
| Credits per 1,000 answered rows | 0.690 | 0.870 |

## Pre-registered claims

The claims below were written into `configs/claims.json` and committed before the held-out worlds were run. `results/heldout.lock` records the hash of the claims file; `sid heldout` refuses to run a second time.

**13 of 15 pre-registered claims held on the held-out worlds.**

| Claim (written before the held-out run) | Threshold | Observed | Held |
|---|---:|---:|:---:|
| At least 90% of statements succeed on the platform | >= 0.9 | 0.9196 | yes |
| The platform's gain in statement success over static batching has a lower 95% bound of at least 5 points | >= 0.05 | 0.2171 | yes |
| The platform succeeds on at least 40 points more statements than per-row calls | >= 0.4 | 0.827 | yes |
| At least 85% of small statements are answered within 30 seconds | >= 0.85 | 0.8582 | yes |
| At least 97% of statements cost no more than their quote's upper bound | >= 0.97 | 0.9983 | yes |
| Without backpressure the dispatcher holds at least 5 times more rows in memory | >= 5 | 16.97 | yes |
| Per-row calls send at least 10 times more requests than the platform | >= 10 | 19.02 | yes |
| The circuit breaker at least halves retries | <= 0.5 | 0.2302 | yes |
| At most 1% of the platform's requests are rate-limited | <= 0.01 | 0.000303 | yes |
| Fair share between statements adds at least 5 points of statement success | >= 0.05 | 0.2355 | yes |
| Answering repeated values from cache saves at least 5% of credits | >= 0.05 | 0.03196 | no |
| The platform spends no more credits per successful row than static batching | <= 1 | 1.008 | no |
| The stratified gate stops at least 75% of model versions that break a stratum | >= 0.75 | 0.8929 | yes |
| A gate on the average stops at most 20% of them | <= 0.2 | 0 | yes |
| The stratified gate blocks at most 3 good versions of 120 | <= 3 | 0 | yes |

### What the held-out run showed that dev did not

- **Failed: Answering repeated values from cache saves at least 5% of credits** (threshold >= 0.05, observed 0.03196). The cache saved 3.2% of credits here against 9.8% on dev. The held-out worlds have the same share of repeated values, but more of the bill sits in large statements and image and document columns, most likely because repeats are a smaller part of that spend; the 5% bar did not leave room for that.
- **Failed: The platform spends no more credits per successful row than static batching** (threshold <= 1, observed 1.008). Credits per answered row depend on which rows get answered. Static batching answered 31.6% of image statements and 26.2% of document statements; the platform answered 92.2% and 74.8%. Image and document rows cost several times a text row, so the platform's average row is dearer even where each row costs the same. The claim compared averages over different mixes; a fair comparison holds the mix fixed, which this metric does not. It is reported as failed.
- **`minus_token_batching` beat the platform by +2.7 pts of statement success** (94.7% against 92.0%), which it did not do on dev. The 48,000-token cap per batch was set on dev, where document columns are 8% of statements. With more document columns, the cap splits 3,600-token documents into batches of about 13 rows; the likely cost is that the vision model, with 24 slots, spends them on many small batches and pays its fixed per-request latency more often. The platform keeps the cap: changing it after seeing held-out numbers would be tuning on the test. ADR 0006 records the follow-up.

## What each piece is worth

Each row removes (or adds) one mechanism from the platform and reruns the same worlds. Sorted by statement success.

| Change to the platform | Success | vs platform | Small within 30 s | Peak queued rows | Retries | 429s | What the piece protects |
|---|---:|---:|---:|---:|---:|---:|---|
| `minus_row_errors` | 10.8% | -81.2 pts | 15.1% | 16,569 | 53,189 | 126 | the statement from one bad row (row-level NULL, 1% tolerance) |
| `minus_fair_share` | 68.4% | -23.5 pts | 54.6% | 161,938 | 128,797 | 116 | small statements behind large ones (per-statement processor sharing) |
| `minus_adaptive_concurrency` | 82.1% | -9.8 pts | 86.9% | 29,939 | 1,533,850 | 45,316 | the endpoints from overload when they slow down (AIMD on latency and 429s) |
| `plus_hedging` | 91.5% | -0.4 pts | 86.1% | 168,419 | 158,215 | 496 | tail latency, at a cost (rejected on dev: see ADR 0004) |
| `minus_breaker` | 91.6% | -0.4 pts | 86.5% | 164,028 | 572,456 | 5,558 | the endpoints and the retry bill during an outage |
| `minus_backpressure` | 91.9% | -0.1 pts | 87.0% | 2,859,550 | 153,685 | 385 | the dispatcher's memory (caps queued rows per statement) |
| `minus_cache` | 92.0% | +0.0 pts | 86.1% | 168,594 | 137,056 | 152 | credits on repeated values |
| `minus_retry_budget` | 92.2% | +0.3 pts | 85.9% | 168,970 | 134,446 | 162 | the endpoints from a retry storm (caps retried rows at 15% of sent rows) |
| `minus_token_batching` | 94.7% | +2.7 pts | 87.2% | 158,205 | 200,150 | 933 | batch latency on long inputs (token cap as well as row cap) |

Not every piece buys statement success. Backpressure, the retry budget and the cache score within a few tenths of a point of the platform on success alone; they exist for the dispatcher's memory, the endpoints' health and the bill, and their columns show that. Removing the token cap scores above the platform on the held-out worlds (see above). Hedging was in the platform during development and was taken out: on dev it cost 1.3 points of success and pushed 9% of statements over their quote, because a hedged request is a second bill for the same rows (ADR 0004).

### By statement size and column type

| Statement | Per-row calls | Static batching | This platform |
|---|---:|---:|---:|
| small | 13.5% | 63.9% | 92.6% |
| medium | 0.0% | 75.7% | 91.5% |
| large | 0.0% | 82.3% | 87.8% |
| text column | 8.7% | 83.5% | 94.6% |
| image column | 10.1% | 31.6% | 92.2% |
| document column | 11.4% | 26.2% | 74.8% |

### Latency and work done

| Design | Success | Small p50 | Small p99 | Medium p50 | Large p50 | Retries | Breaker opens | Cache hits |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `naive` | 9.3% | 12.5 s | 2.3 min | – | – | 4,551,371 | 0 | 0 |
| `static_batch` | 68.1% | 3.2 s | 2.7 min | 25.1 s | 2.1 min | 9,976,799 | 0 | 0 |
| `platform` | 92.0% | 3.1 s | 2.2 min | 16.3 s | 2.2 min | 131,782 | 19 | 2,556,103 |

## Quality gate for a new model version

Cost and uptime are half the problem; the other half is a model version that answers worse. A new version is shadowed on a sample of rows per stratum (function × input type) and compared, paired, with the current one. A single threshold on the pooled average lets a version through that is fine on text and broken on images, because images are a small share of rows. The stratified gate blocks a stratum whose one-sided lower bound falls below the tolerance.

| Gate | Broken versions shipped | Good versions blocked |
|---|---:|---:|
| None | 28 of 28 | 0 |
| One threshold on the pooled average | 28 of 28 | 0 of 92 |
| **Per stratum (function × input), one-sided bound** | **3 of 28** | **0 of 92** |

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

Same code, same configs, same seeds: same numbers. Result hash for this README: `2b7141bd94858179` (dev: `c3012a1b59718451`). CI reruns the dev study and fails if the hash or this README changes.
