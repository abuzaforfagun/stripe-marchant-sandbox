# Contributing

Every change starts as a plan. Code comes only after the plan is approved.

## The process

1. **Plan first.** Open a pull request that adds or changes a file in [`plans/`](plans/). Use the next free number and follow the style of the existing plans (objective, steps, "Done when"). Do not include implementation code in this PR.
2. **Plan review.** A maintainer reviews the plan. The plan PR is merged only when it is approved. Merging it is the approval.
3. **Implementation PR.** After the plan is merged, open a new pull request that implements it. Link the plan file in the description and make sure the plan's "Done when" is met.
4. **Update the plan if the build differs.** Add what changed to the plan's "Implementation notes" in the implementation PR.

Plan PRs and implementation PRs are always separate. A PR that mixes a new plan with its code will be asked to split.

Small fixes (typos, a broken link, a bug in already-approved behaviour) do not need a new plan. Say so in the PR description.

## Rules for every plan and change

- Read [`plans/00-master-plan.md`](plans/00-master-plan.md) first. Plans must respect its invariants: money in integer minor units, idempotency, signed and deduplicated webhooks, conditional state changes, exactly-once fulfilment.
- Features are built in order. Do not start a feature whose earlier features are not done.
- No Stripe code or dependency before feature 05. Use test-mode keys only, and never log client secrets or card data.
- Never edit a committed migration. Add a new one.
- Never commit `.env` or any secret. `.env.example` is fine.

## Before you open an implementation PR

```sh
make hooks        # once per clone: enables the pre-commit hook
make lint         # gofmt, go vet and golangci-lint (install command is in the README)
make test-race    # needs a C compiler (gcc); use make test if you have none
```

Lint and tests must pass locally (CI in `.github/workflows/ci.yml` runs the same checks on every push and pull request), and new behaviour needs tests. Concurrency-sensitive code needs a test run with `-race`.

## Commit and PR style

- Short, plain-language commit messages in the imperative: "Add orders API", "Fix double refund race".
- Plan-only commits start with `Plan:`.
- One logical change per commit.
