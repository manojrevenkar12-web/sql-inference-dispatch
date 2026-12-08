# 0002 A failed row is NULL with a reason; a statement fails past 1%

## Context
A statement over a million rows will meet some rows the model cannot answer: corrupt input, a timeout on one batch during a brownout. Failing the whole statement for one row wastes everything already paid for. Returning NULL silently hides a model outage as missing data.

## Decision
Each row returns its value, or NULL with a reason (`bad_input`, `timeout`, `unavailable`, `rate_limited`, `retry_budget`, `cost_quote`, `deadline`, `statement_failed`). Corrupt inputs are the data's problem and do not count against the statement. Platform and model failures count; past 1% of the statement's rows (`row_error_tolerance` in `configs/designs.json`) the statement fails with the most common reason.

## Consequences
On dev, strict statement-level errors (`minus_row_errors`) take success from 96.8% to 33.9%. The 1% is a policy, not a law: a customer running a billing job may want 0%, a recommendation job 5%. It should become a per-statement option.
