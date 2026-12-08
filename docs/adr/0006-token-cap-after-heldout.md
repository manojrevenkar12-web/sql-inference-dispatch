# 0006 The token cap stays as pre-registered; the follow-up gets new held-out worlds

## Context
The platform batches up to 64 rows or 48,000 input tokens, whichever comes first. On dev, removing the token cap changed statement success by a few tenths of a point. On the held-out worlds, which have more document columns, removing it scored 2.7 points above the platform (94.7% against 92.0%).

## Decision
Keep the platform as it was when the claims were committed. Changing the cap after reading held-out results would make the held-out numbers a tuning set, and the README's held-out column would stop meaning anything.

## Follow-up
Make the cap per model (a vision model with few slots wants fewer, fuller batches; a text model with many slots tolerates smaller ones), choose it on dev, and test it on a fresh set of held-out seeds with its own pre-registered claims. The current `results/heldout.json` stays as the record of this design.
