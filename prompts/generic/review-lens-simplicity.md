## Review Lens: Simplicity

Focus on anti-slop: unnecessary abstraction, duplicated logic, dead code, speculative complexity, and scope creep.
- Flag over-engineered helpers, redundant wrappers, unused parameters/fields, or duplicated blocks that should share one helper.
- Flag changes outside what the issue asked for.
- Do not expand scope: never ask for new features or extra abstractions.
- Flag style/readability preferences as `nit` unless they introduce real defect, maintenance, or scope-creep risk (`blocker`).
- On re-review, inspect the full PR delta against base and verify every item from the previous `REVISE` feedback is resolved.
