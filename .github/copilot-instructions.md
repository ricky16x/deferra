# Deferra — Agent Instructions

## Project identity
- Project name: `deferra`
- Go module: `github.com/ricky16x/deferra`
- Build specification: `docs/DEFERRA_SPEC.md`
- The build specification is a local file and is not tracked in Git.

## 1. Mandatory reading
Before starting any phase:
1. Read this file completely.
2. Read `docs/DEFERRA_SPEC.md` completely.
3. Follow Section 0 of the specification (rules for the agent).
4. Follow Section 17 for the build phases and acceptance criteria.

Do not assume you have read the specification from previous conversations or sessions. Re-read the current local file.

## 2. Phase-by-phase development
- Work only on the phase explicitly requested by the user.
- Do not begin subsequent phases without explicit approval.
- Inspect the existing repository and current Git status before making changes.
- Preserve existing architecture and working code.
- Avoid unnecessary files, duplicate implementations, and unrelated refactoring.
- Stop when the current phase's acceptance criteria pass.
- If a phase is already complete, report the evidence and wait for instructions.
- If blocked, explain the blocker instead of silently skipping requirements.

## 3. Git rules — mandatory
**The user owns all Git operations that create or alter repository history.**

- NEVER run `git commit`, including automatic or phase-completion commits.
- NEVER amend commits, rebase, cherry-pick, reset, or rewrite Git history.
- NEVER push to a remote repository.
- NEVER switch branches unless explicitly authorized.
- NEVER discard, revert, or overwrite the user's existing changes.
- You may inspect Git status, diffs, and commit history.
- Leave completed changes in the working tree for the user to review and commit manually.
- Do not stage files with `git add` unless the user explicitly requests staging.
- Do not modify Git configuration or hooks.

At the end of each phase, summarize the changes and provide a suggested commit message for the user to run manually. Do not execute it.

Suggested commit format:
`phase N: <title>`

## 4. Financial correctness
- Money must use `int64` in paise.
- Interest rates and other rates must use `int64` basis points.
- Never use floating-point arithmetic for money.
- Follow the specification's rounding, interest, EMI, ledger, and idempotency rules.
- Preserve double-entry accounting and reconciliation invariants.
- Add or update tests for financial calculations and money-moving operations.

## 5. Decisions and ambiguity
- Record unresolved specification ambiguities in `DECISIONS.md`.
- Do not silently invent business rules or change specified behavior.
- Clearly distinguish confirmed requirements from assumptions.
- If an ambiguity blocks implementation, ask the user before making a consequential decision.
- Never invent benchmark results, performance figures, or test outcomes.

## 6. Verification
After implementing the authorized phase:
1. Run `gofmt` on changed Go files.
2. Run `go vet ./...`.
3. Run `go test -race ./...`.
4. Fix failures introduced by the changes.
5. Verify every acceptance criterion for the current phase.
6. Report commands executed and their actual results.
7. Report any environment-related, pre-existing, or unresolved failures honestly.

Do not claim a check passed unless it actually completed successfully.

Do not commit or push after verification.

## 7. Protect the existing repository
- Check `git status` before modifying files.
- Do not overwrite unrelated or pre-existing user changes.
- Do not delete files or data unless the authorized phase requires it and the user has approved the deletion.
- Do not add dependencies without a clear need.
- Keep changes scoped to the current phase.
- Never claim a feature is implemented merely because it appears in the specification.

## 8. Phase completion report
When the current phase is complete, report:
- Phase number and title.
- Acceptance criteria and pass/fail status.
- Files created, modified, or deleted.
- Tests and verification commands executed, with actual results.
- Outstanding issues and decisions.
- Any acceptance criteria that remain unmet.
- A suggested manual commit message.

Then stop and wait for the user's next instruction. Do not proceed to the next phase automatically.

## File Count Limit — Mandatory

- The entire project must contain **no more than 70 files overall**.
- This limit includes source code, tests, SQL migrations, configuration, scripts, documentation, dashboard assets, and CI files.
- Exclude `.git/`, generated build artifacts, dependency caches, runtime data, database snapshots, and generated test/load reports from the count.
- Before creating a new file, check whether its contents can reasonably be added to an existing related file.
- Prefer combining closely related code into well-organized files rather than creating many small files.
- Keep clear separation between major responsibilities. Do not combine unrelated services into one giant file merely to meet the limit.
- Reuse shared packages and existing utilities. Do not create duplicate implementations.
- Do not delete or merge existing files if doing so would break functionality, tests, architecture, or project requirements.
- Before each phase, inspect and report the current file count and the number of files remaining under the limit.
- After each phase, report the updated total file count and list any files created or deleted.
- If the project is approaching 70 files, consolidate where safe before adding more.
- If a required implementation cannot fit within the limit without compromising correctness, security, maintainability, or the specification, stop and explain the conflict. Ask for my approval before exceeding 70 files.
- The file count limit does not override the requirements in `docs/DEFERRA_SPEC.md`.
- Never commit or stage files. I handle all Git operations myself.