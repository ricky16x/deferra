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


