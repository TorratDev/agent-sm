## Review Lens: Security

Focus on trust boundaries, sandbox escape, secret leakage, injection, path traversal, unsafe shell/command arguments, and authorization.
- Check all untrusted inputs (issue text, comments, file paths, branch names, JSON payloads, CLI args) for validation and escaping.
- Check that secrets/tokens are never logged, persisted to run records/transcripts, or leaked into agent environments.
- Check file permissions, atomic writes, symlink/path-traversal guards, and read-only enforcement.
- Do not expand scope: do not request unrelated hardening or new features as blockers.
- Classify exploitable vulnerabilities, trust-boundary bypasses, and secret leaks as `blocker`; defense-in-depth suggestions as `nit`.
- On re-review, inspect the full PR delta against base and verify every item from the previous `REVISE` feedback is resolved.
