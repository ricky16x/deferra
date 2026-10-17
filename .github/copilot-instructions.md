Project name: deferra. Go module: github.com/ricky16x/deferra.
The build spec is docs/DEFERRA_SPEC.md (local file, not in git). Read it fully before starting any phase.
Follow Section 0 (rules for the agent) and build phase by phase (Section 17).
Do only the phase I ask for and stop when its acceptance criteria pass.
After each phase run gofmt, go vet and go test -race ./... , fix failures, then commit "phase N: <title>".
Money is int64 paise and rates are int64 basis points. Never use floats for money.
Record any ambiguity in DECISIONS.md. Never invent benchmark numbers.
