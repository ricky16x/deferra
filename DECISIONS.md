# DECISIONS.md

Record of specification ambiguities and the chosen resolution.

| # | Question | Decision | Rationale |
|---|----------|----------|-----------|
| 1 | Redis image version: spec says Redis, no version pinned | Pin to `redis:7.4-bookworm` | Pinned stable release for reproducibility; bookworm matches the Go builder and Postgres base |
| 2 | Kafka image: spec says "KRaft, single broker" | Pin to `apache/kafka:3.9.0` | Pinned official Apache release with production-ready KRaft mode out of the box |
| 3 | Postgres 16: image version pinning | Pin to `postgres:16-bookworm` | Spec says "PostgreSQL 16"; pinning to bookworm variant ensures reproducible OS base |
| 4 | Distroless runtime image | Use `gcr.io/distroless/static-debian12:nonroot` | Static Go binaries, no CGO; nonroot for security |
| 5 | Go version: spec says 1.22+, go.mod says 1.23 | Keep `go 1.23` from existing go.mod | Already set by the project owner; satisfies ≥1.22 |
| 6 | EMI reducing-balance arithmetic | Exact rational math via `*big.Int` | Eliminates floating-point drift and overflow; rounds half-up to nearest paisa per Section 2.4 |
| 7 | Ledger key for a collected installment | `inst_<id>:collection`, independent of the retry attempt | With one key per attempt, a crash after the posting and a restart on a later retry day charged the customer twice. Seeded rows keep `inst_<id>:attempt_1` |
| 8 | Affordability or exposure leaves nothing to finance | Decline (`AFFORDABILITY_EXCEEDED` or `EXPOSURE_CAP_EXCEEDED`) | An approval for Rs 0 created a loan the ledger rejects, stuck in `PENDING_FUNDING` |
| 9 | `loans.principal` after a return | Drops by the principal reduced, so it equals the sum of all installment principal parts, paid ones included | Matches verifier check 5; the return response still reports the outstanding principal |
| 10 | Who is a "new" customer | Anyone who has never had a loan with us, in any state. Earlier applications do not count, and the first loan need not be closed | Decided by the project owner; replaces "until their first loan is closed" |
| 11 | Simulated debit failures | Each loan gets a fixed payer behaviour from a hash of its ID: 35% pay in the free period, 45% pay EMIs on time, 15% pay late, 5% default. `DEBIT_FAILURES=off` disables it | Same behaviours as the seed data; must be repeatable so that crash recovery gives the same result |
| 12 | Early repayment | Only in full and only in the interest-free period; the outstanding principal is collected whatever larger amount is offered | No rule for partial repayment or for settling converted loans was found |
| 13 | PAN in stored decision inputs | Replaced by a placeholder in valid PAN format; the migration also redacts existing rows | Replay needs only the format |
