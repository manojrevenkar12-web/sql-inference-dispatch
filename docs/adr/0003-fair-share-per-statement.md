# 0003 Fair share between statements, not between accounts

## Context
Many statements share two model endpoints. FIFO lets one 250,000-row statement hold every slot while 50-row interactive queries wait minutes.

## Decision
The next batch goes to the statement with the least decayed served tokens (processor sharing). Per-account fairness was tried first: it starved small statements of an account that also had a large one running, so it was replaced.

## Consequences
Small statements answered within 30 s go from 72.8% (`minus_fair_share`) to 92.1% on dev, and statement success rises 11 points. Large statements take longer at the median, which is the trade being made. A warehouse would add account-level quotas on top, as a cap, not as the scheduling key.
