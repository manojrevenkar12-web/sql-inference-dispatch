# AGENTS.md

Instructions for anyone, person or coding agent, changing this repository.

## What this is

A dispatcher for AI functions called from SQL (`AI_FILTER`, `AI_CLASSIFY`, `AI_EXTRACT`, `AI_COMPLETE`), and a study that measures it on simulated worlds. Go 1.24, standard library only. The Python client in `clients/python` is the only non-Go code.

## Invariants

1. **The engine is a pure state machine.** `internal/dispatch` never reads the clock, sleeps, starts goroutines or does I/O. Time comes in as `now`; batches go out from `Pump`; outcomes come back through `Complete`. The simulator and the HTTP service both drive it, and must keep driving the same code.
2. **Same luck for every design.** All randomness is hashed from (seed, statement, row, attempt) with `workload.Hash`/`workload.U`. Never use `math/rand` or map iteration order in anything that affects results. `go run ./cmd/sid dev` must print the same hash twice.
3. **Settings live in `configs/`.** Batch sizes, limits, tolerances, fault windows and seeds are config, not constants in code.
4. **Held-out is run once.** `results/heldout.lock` exists after the run; `sid heldout` refuses a second run. Never edit or delete `results/heldout.json`, `results/heldout.lock` or `configs/claims.json` after the lock exists, and never tune anything on held-out seeds.
5. **Generated files are not edited by hand.** `README.md` and `docs/charts/*.svg` come from `go run ./cmd/sid readme`; edit `docs/README.template.md` or `internal/lab/report.go` instead.
6. **No row content in logs or metrics.** Rows are customer data. Log statement ids, counts, credits and reasons; never values, prompts or answers.
7. **A row's failure is a NULL with a reason, not a silent NULL.** Every path that gives up on a row calls `fail` (or `expire`) with a reason that ends up in `failures_by_reason`.
8. **Report what the numbers say.** If an ablation beats the platform on a metric, the README says so. No claim in the README without a number from `results/` behind it.

## Commands

```bash
gofmt -l .                       # must print nothing
go vet ./...
go test -race ./...
python3 -m pytest clients/python tools/hooks -q    # DuckDB end to end (builds dispatchd) and hook tests
go run ./cmd/sid dev             # ~3 min; writes results/dev.json and prints its hash
go run ./cmd/sid claims          # claims against the latest results
go run ./cmd/sid readme          # regenerate README.md and docs/charts
```

After any change to `internal/dispatch`, `internal/backend`, `internal/workload`, `internal/sim` or `configs/`: run the tests, `sid dev`, then `sid readme`, and commit `results/dev.json`, `README.md` and the charts with the change. CI fails if any of them is stale.

## Conventions

- Package comments say what the package is for; exported names get a comment when the name alone does not say it.
- Errors are returned, not logged and swallowed. `cmd/` decides how to exit.
- Tests name the behaviour they check (`TestCorruptRowIsNullNotAFailedStatement`), and assert on outcomes a user would see.
- Commit messages: imperative summary line, a body that says why.
- Decisions with a trade-off get an ADR in `docs/adr/`.
