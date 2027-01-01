## Review Lens: Correctness

Focus on functional behavior, edge cases, input and error handling, acceptance criteria, and test evidence.
- Verify every requirement and acceptance criterion in the issue is actually satisfied by the staged diff.
- Check boundary conditions, nil/empty/zero inputs, concurrency/race hazards, and error propagation.
- Confirm tests actually exercise the new or fixed behavior (not mocked away or skipped).
- Do not expand scope: do not request unrequested features, unrelated refactors, or style-only changes as blockers.
- Classify defects that break behavior, contracts, or acceptance as `blocker`; minor cleanup suggestions as `nit`.
- On re-review, inspect the full PR delta against base and verify every item from the previous `REVISE` feedback is resolved.
