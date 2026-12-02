# Issue tracker

Use GitHub Issues in `vadymbyelov/pulse`. Run `gh` from the repo root.
If `gh` is unavailable on PATH, use `./.local/bin/gh` when present.

Verify the target with `gh repo view --json nameWithOwner` before creating
an issue. Use `gh issue list`, `gh issue view`, `gh issue create`,
`gh issue edit`, `gh issue comment`, and `gh issue close` to manage issues.

Use GitHub sub-issues for parent-child relationships and native issue
dependencies for blockers. A ticket is ready to start when all its
blockers are closed. If those features are unavailable, record the
relationships in the issue body.

PRs as a request surface: no.
