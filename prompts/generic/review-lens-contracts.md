## Review Lens: Contracts

Focus on public APIs, types, wire JSON schemas, CLI flags, configuration schemas, state transitions, compatibility, and invariants.
- Check backward compatibility of JSON fields, config keys, CLI behavior, and state machine transitions.
- Verify schema/type definitions match their serialization, validation, and consumer expectations.
- Check that error paths and state invariants fail closed rather than silently succeeding or corrupting state.
- Do not expand scope: do not request unrequested features, unrelated refactors, or style-only changes as blockers.
- Classify contract breaks, schema mismatches, and invariant violations as `blocker`; minor naming/doc polish as `nit`.
- On re-review, inspect the full PR delta against base and verify every item from the previous `REVISE` feedback is resolved.
