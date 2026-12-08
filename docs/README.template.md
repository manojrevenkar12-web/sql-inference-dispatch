# sql-inference-dispatch

A runtime for AI functions called from SQL. A statement such as

```sql
SELECT ticket_id FROM tickets
WHERE AI_FILTER(PROMPT('Is this customer asking for a refund? {0}', body));
```

turns into one model call per row: a few hundred for a filtered table, millions for a full scan. Someone has to batch those calls, share the model endpoints between every running statement, survive the endpoint slowing down or failing, keep to the cost the user was quoted, and return an answer for each row, or a NULL with a reason, before the statement's deadline. This repository is that layer, written in Go, with a study that measures it against the two designs people usually start with.

> **Generated file.** Prose lives in `docs/README.template.md`; every number comes from `results/` through `go run ./cmd/sid readme`. Do not edit README.md by hand.

{{.SplitNote}}

## Results at a glance

{{.Statements}} SQL statements over {{.Rows}} rows, from 14 accounts, against two simulated model endpoints (a text LLM and a vision LLM) that slow down, rate-limit and fail on a schedule. Every design sees exactly the same statements, faults and random draws.

{{.Tiles}}
The platform succeeds on **{{.SuccessPlatform}}** of statements, against {{.SuccessStatic}} for static batching and {{.SuccessNaive}} for one call per row. Gain over static batching, paired by statement: **{{.Gain}}**.

![Statement success by design](docs/charts/success.svg)

![Rows answered per minute through the fault windows](docs/charts/throughput.svg)

During the text-model brownout the platform sends less than static batching: adaptive concurrency backs off while the endpoint is slow, instead of piling 429s and timeouts onto it. When the endpoint recovers it clears the backlog faster, and small statements were not waiting behind large ones in the meantime.

Fault windows in these worlds:

{{.Faults}}
{{if .DevVsHeldout}}### Dev against held-out

The held-out worlds have 25% more statements, more image and document columns, five times the corrupt inputs, and harder faults: both models degrade together, then the text model loses 60% of its capacity for 25 minutes, then the vision model goes down. Nothing was tuned on them.

{{.DevVsHeldout}}
{{end}}## Pre-registered claims

The claims below were written into `configs/claims.json` and committed before the held-out worlds were run. `results/heldout.lock` records the hash of the claims file; `sid heldout` refuses to run a second time.

{{.ClaimsHeld}}

{{.Claims}}
{{if .Findings}}### What the held-out run showed that dev did not

{{.Findings}}
{{end}}## What each piece is worth

Each row removes (or adds) one mechanism from the platform and reruns the same worlds. Sorted by statement success.

{{.Ablations}}
Not every piece buys statement success. Backpressure, the retry budget and the cache score within a few tenths of a point of the platform on success alone; they exist for the dispatcher's memory, the endpoints' health and the bill, and their columns show that. Removing the token cap scores above the platform on the held-out worlds (see above). Hedging was in the platform during development and was taken out: on dev it cost 1.3 points of success and pushed 9% of statements over their quote, because a hedged request is a second bill for the same rows (ADR 0004).

### By statement size and column type

{{.ByInput}}
### Latency and work done

{{.Designs}}
## Quality gate for a new model version

Cost and uptime are half the problem; the other half is a model version that answers worse. A new version is shadowed on a sample of rows per stratum (function × input type) and compared, paired, with the current one. A single threshold on the pooled average lets a version through that is fine on text and broken on images, because images are a small share of rows. The stratified gate blocks a stratum whose one-sided lower bound falls below the tolerance.

{{.Gate}}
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

Same code, same configs, same seeds: same numbers. Result hash for this README: `{{.Hash}}` (dev: `{{.DevHash}}`). CI reruns the dev study and fails if the hash or this README changes.
