# Contributing to CASS

## Workflow

1. One branch per issue, named `<issue number>-<short-name>` (for example `2-storage-occ`).
2. Every PR references its issue in the description (`Closes #n`).
3. Every PR needs one review from another member before merge.
4. CI must be green before merge: `go vet ./...` and `go test -race ./...`.
5. Run the same two commands locally before pushing.

## The contract

`docs/api.md` is frozen once issue #1 merges. Any change to it needs agreement from all three members, and the PR that changes it must update `docs/api.md` in the same commit as the code.

## AI usage

If you catch an AI tool producing wrong code or advice, add a dated entry to `docs/ai-log.md`: what it suggested, why it was wrong, and how you found it. The final writeup draws on this log.

## Style

- Go code is formatted with `gofmt`.
- Never use em dashes in docs, comments, or commit messages.
- Ordering across agents always uses versions, never timestamps.
