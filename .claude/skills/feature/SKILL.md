---
name: feature
description: Implement one numbered feature from plans/ (e.g. "/feature 02", "build the orders API", "start feature 05"). Use when starting, continuing or finishing a planned feature.
argument-hint: <feature number, e.g. 02>
---

# Feature

Build feature `$ARGUMENTS` from `plans/`. Features are built in order and each plan is the spec.

## 1. Understand

1. Read `plans/00-master-plan.md` (stack, core invariants, out of scope) and the feature's plan `plans/NN-*.md`, including any "Implementation notes" at the end.
2. Check that earlier features are done: their "Done when" holds and their code exists. If not, stop and tell the user which one is missing.
3. Read the code the feature touches. Follow the patterns already there (package layout under `backend/internal/`, interfaces at boundaries, `slog` logging).
4. If the plan is ambiguous or conflicts with the code, ask the user before building. Do not quietly choose.

## 2. Build

- Implement only this feature's scope. Note ideas for later features instead of building them.
- **Place code by concern before writing it.** List the concepts the feature touches (for example products vs orders, or a repo vs its HTTP handlers). Each concept that has its own table or will grow on its own gets its own package under `internal/`, and in `internal/http` its own file (see the `api` skill). When adding code, do not default to the file that is already open; decide where it belongs first.
- **No Stripe SDK, keys or calls before feature 05.**
- Schema work: use the `database` skill (new migration, never edit an applied one).
- Keep the core invariants from the master plan: money as `BIGINT` minor units, amounts from our DB not the client, conditional state updates, idempotency keys.
- New config values go in `internal/config` (fail fast if required) and `.env.example`.
- Add tests for what the feature promises, especially anything an invariant or constraint protects.

## 3. Verify

Work through the plan's **"Done when"** list item by item and run real checks:

1. Run the **`test-runner`** agent (vet, unit + integration tests with `-race`, `make up` + `/readyz` on host port 8081). Fix failures and rerun until green.
2. **Structure check** on the uncommitted change. Fix before moving on:
   - Does any file hold more than one resource's types, routes, handlers or tests?
   - Does any package own code for a second domain concept (for example a `Product` type inside `orders`)?
   - Are shared helpers and `Deps` outside the resource files, and resource-only helpers inside them?
   - Is any validation or business rule done twice in different layers?
3. Run the reviewers, in parallel when both apply, on the uncommitted change:
   - **`migration-reviewer`** if any file in `backend/migrations/` changed.
   - **`payment-safety-reviewer`** if the change touches orders, payments, idempotency, webhooks, ledger, refunds or Stripe.
4. Fix `critical`/`high`/`blocker` findings and rerun the affected checks. Tell the user about any finding you chose not to fix and why.

Do not report the feature as done while any "Done when" item fails or was not checked. Say which items were checked and how.

## 4. Record

Add or update an `## Implementation notes` section at the end of the feature's plan with anything that differs from the plan or that a later feature needs to know (decisions made, deviations, ports, follow-ups). Keep it short. If the change affects CLAUDE.md (new commands, architecture), update that too.

**README check.** The README is for someone who just cloned the repo. Read all of `README.md` against the finished feature and update every section that is now wrong or missing something:
- **Status** line and the **Roadmap** table: mark the feature `(done)`; update the milestone when one is complete.
- **Quick start** and **Commands**: new `make` targets, setup steps or env vars a newcomer needs.
- **Endpoints** table: new or changed routes, with the headers and rules a caller must know (e.g. `Idempotency-Key`).
- **How it is built**: new binaries, packages under `internal/`, top-level folders.
- **Safety rules**: only if an invariant changed.

Describe what exists now, not plans. Keep the README's plain, short style; details belong in the plan's implementation notes. If nothing needs to change, say so in the summary to the user.

## 5. Commit

Show the user a summary and ask before committing. Then use the `commit` skill. Plan updates may go in the same commit as the code they describe.

## 6. Ship

When the user says "ship the feature" (or "ship it", "commit, push and open a PR"), that is the go-ahead for the whole sequence below; do not ask again between steps. Stop at the first failure and report it.

1. **Record.** If step 4 has not run for this change, run it now, including the README check.
2. **Test.** Run the `test-runner` agent (or at least `go vet ./...` and `go test ./...` with `TEST_DATABASE_URL` set). Do not continue unless it is green. If `-race` is unavailable (no cgo), say so.
3. **Branch.** If on `main`, create `feature/NN-short-name` (matching the plan file name, e.g. `feature/03-orders-api`). If already on a feature branch, stay on it.
4. **Commit.** Use the `commit` skill: short plain message, no Claude attribution, never stage `.env`. Split unrelated changes into separate commits.
5. **Push.** `git push -u origin <branch>`. Never force-push.
6. **Pull request.** `gh pr create --base main` with a short title (same style as commit messages) and a body of 2-4 bullets: what changed, why, how it was verified. No Claude attribution or "Generated with" line. Return the PR URL.
7. Never merge the PR.
