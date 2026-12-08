# 0001 The engine is a state machine driven from outside

## Context
The dispatcher has to be measured against alternatives on many hours of traffic with faults, and also run as a service. Measuring a service in real time would take hours per design and would not give every design the same luck.

## Decision
`internal/dispatch` holds no clock, goroutines or I/O. `Pump(now)` returns batches to send; `Complete(now, batch, outcome)` takes results. A discrete-event simulator drives it with a virtual clock for the study; `internal/server` drives it with the wall clock and real goroutines for the service.

## Consequences
The study runs 12 designs × 3 worlds × 150 minutes in about three minutes, deterministically. The service and the study run the same code, so a result in the README is a result about the service's logic. The cost: the service holds one mutex around the engine; at very high request rates the engine would need sharding by model lane.
