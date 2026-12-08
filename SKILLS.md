# SKILLS.md

Repeatable tasks in this repository. Each one ends with the tests passing and the generated files current.

## Add a model endpoint

1. Add the model to `models` in `configs/world.json` (replicas, slots, latency profile, token-rate limit, prices) and point an input type at it.
2. `go test ./...` then `go run ./cmd/sid dev`. A new lane appears in the engine automatically; check `peak_queued_rows` and `rate_limited` for it in `results/dev.json`.
3. `go run ./cmd/sid readme` and commit.

## Add an AI function

1. Add it to `functions` in `configs/world.json` with its share and output tokens.
2. Add its answer shape to `answer()` in `internal/server/server.go`, and a DuckDB wrapper in `clients/python/sid_duckdb.py`.
3. The gate's strata pick it up from the config. Run the tests, `sid dev`, `sid readme`.

## Try a new dispatch mechanism

1. Add a switch to `Design` in `internal/dispatch/engine.go`, default off.
2. Add an ablation in `configs/designs.json` (`plus_<name>` while it is off in the platform; `minus_<name>` once it is on).
3. Write a test that shows the behaviour in isolation (see `engine_test.go` for the `driver`).
4. Run `sid dev`. Turn it on in `platform` only if it wins on dev without costing quote adherence or small-statement latency; otherwise keep the ablation and write down why in an ADR (as for hedging, ADR 0004).

## Rehearse an incident on the service

```bash
go run ./cmd/dispatchd -speed 0.05 &
curl -s localhost:8080/v1/faults -d '{"model":"vision-llm","seconds":60,"error":1}'
curl -s localhost:8080/metrics | grep -E 'breaker|lane_limit|statements_total'
```

Statements on the failing model should return NULL rows with reasons and fail fast once more than 1% of rows are lost; statements on the other model should not slow down.

## Gate a new model version

`internal/gate` shadows a sample per stratum (function × input) and blocks a stratum whose one-sided lower bound on the quality difference is below `-tolerance` in `configs/lab.json`. To change the sample size or tolerance, change `lab.json`, rerun `sid dev`, and check `gate_totals` for both shipped-bad and blocked-good counts.
