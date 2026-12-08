# 10 - Testing

## Why
Features 01-09 each shipped with their own tests, so most of the safety net exists. This feature does not start a test suite. It does four things:
1. **Audits** the suite against the must-have cases below and fills the gaps.
2. **Adds the lint step** that CI still lacks.
3. **Adds the Stripe contract layer**: a few tests that talk to real Stripe in test mode. Until now every Stripe call in a test went to the fake gateway, so nothing proves the fake behaves like Stripe.
4. **Writes the manual walkthrough** with each test card.

No new product code. If an audit gap turns out to be a real bug, fix it in the owning package and note it in Implementation notes.

## Layers
| Layer | What it proves | Where | Runs in CI |
|---|---|---|---|
| Unit | State transitions, money math, key and hash derivation | next to the code, no DB | yes |
| Integration | Repos, constraints, triggers, idempotency middleware, against real Postgres (`TEST_DATABASE_URL`, skipped without it) | each package, `internal/db/schema_test.go` | yes |
| Concurrency | N goroutines on `/pay`, the same webhook event, refunds, expiry vs paying: exactly one winner | `*_test.go` named `Concurrent`, `Race` or `Parallel` | yes, `-race`, repeated (see CI) |
| Stripe contract | The fake gateway and our Stripe calls match real Stripe test mode | `backend/internal/stripetest` (new), build tag `stripe` | no, manual (see below) |
| End to end (from 11b) | The whole flow in a real browser with real Stripe test mode: pay, decline then pay, 3DS, double-click Pay, reload, totals | `frontend/e2e/`, Playwright | yes, `e2e` job (required) |
| Frontend (from 11) | Idempotency keys per cart, retries with the same key, one confirm per double-click, declines, polling until a final order status | `frontend/src/**/*.test.ts(x)`, Vitest + Testing Library + MSW | yes, `frontend` job |
| Manual walkthrough | The whole flow with each test card, in a browser or Postman | README + `postman/` | no |
| Alert rules (10b) | Each alert fires and stays quiet when it should; every alert has a test and a runbook; no metric label holds an id or personal data | `observability/prometheus/alerts_test.yml` (promtool), `internal/metrics` (`TestEveryAlertHasTestAndRunbook`, `checkLabelsSafe`) | yes |

Rules for the existing layers (the `testing` skill has the how-to):
- Money tests use `BIGINT` minor units. No float appears in a test, except to prove a float is refused.
- A concurrency test asserts the **end state in the database** (row counts, statuses, `ledger.Imbalances` empty), not goroutine timing. It never uses `time.Sleep` to "let the other one win"; it uses a start barrier and the fake gateway's hooks.
- Tests that scan the whole database (reconcile) create their own rows and check for their own ids, never for "empty".
- A test that needs a failure at a precise point uses a fault hook on the fake (`SetFailCancel`, lost-response injection), not a mock written inline.

## Must-have cases: coverage
Audit result at the start of this feature (by test name; "verify" means the name suggests it but the assertion was not checked):

| # | Case | Existing tests | Status |
|---|---|---|---|
| 1 | Double POST `/pay` gives one PI and one payments row | `TestPayConcurrentRequestsCreateOneIntent`, `TestStartConcurrentCallsCreateOnePaymentIntent`, `TestParallelSameKeyOneBusinessRow`; client side (11): `CheckoutPage.test.tsx` (one order and one `/pay` under StrictMode, one `confirmPayment` per double-click) and `runCheckout.test.ts` (retries reuse the key) | covered |
| 2 | Duplicate webhook gives one state change, one ledger pair, one outbox row | `TestWebhookSucceededPaysOrderOnceUnderReplays`, `TestWebhookSucceededBooksAndFulfilsOnce`, `TestWebhookConcurrentEventsAndPay` | covered |
| 3 | Out-of-order webhooks end in `paid` | `TestWebhookOutOfOrderEndsInRightState` | covered |
| 4 | Tampered body or signature gives 400 and nothing stored | `TestWebhookRejectsBadSignature`, `TestWebhookRejectsOversizedBody` | covered: the test sends a changed body under the old signature, a wrong secret, no header, a stale timestamp and a garbage header, and checks `stripe_events` stays empty |
| 5 | Amount tampering from the client is ignored | `TestCreateOrderIdempotentAndServerPriced`, `TestCreateTotalsComeFromDatabase` | covered: `/orders` refuses client amounts with 400; `TestPayIgnoresAmountSentByClient` (added here) shows `/pay` ignores `amount` and `currency` in its body |
| 6 | Over-refund race is rejected | `TestRefundConcurrentRequestsNeverOverRefund`, `TestRefundLockOrderNoDeadlock`, schema trigger test in `TestRefundConstraints` | covered |
| 7 | Crash between the Stripe call and the DB commit: retry reuses the same PI | `TestStartRetryAfterLostResponseReusesPaymentIntent`, `TestRefundRetryAfterKeysExpireDoesNotRefundTwice` | covered against the fake only; the real-Stripe check is in the contract layer |

Extra invariants that already have tests and must stay in the suite: one live PI per order (`TestPaymentConstraints`), fulfilment once per message (`TestFulfilmentRunsOnceWhenMessageIsRedelivered`), ledger append-only and balanced (`TestLedgerConstraints`), handled event types match the Compose list (`TestHandledTypesMatchComposeEventsList`), live keys refused (`TestLoadStripeKeysTestModeOnly`).

### Work
- For 4 and 5: read the listed tests. If an assertion is missing, add it to the existing test (same file, same setup). Do not create a second copy of the setup.
- Keep this table current: when a case gets a new test, update the row. It is the only place that maps the invariants to tests.

## Lint (CI addition)
Add `backend/.golangci.yml` and a `golangci-lint` step to `.github/workflows/ci.yml`, next to the gofmt and vet step (pin the action and the linter version).

Start with a small set, so a first run is not a wall of noise:
- `errcheck`, `govet`, `staticcheck`, `ineffassign`, `unused`: the defaults.
- `bodyclose`, `rowserrcheck`, `sqlclosecheck`: an unclosed `sql.Rows` or response body leaks a pooled connection, and a leaked connection holding a row lock hangs checkout.
- `noctx`: every DB and HTTP call takes a context, so a stuck Stripe call cannot hold a transaction forever.
- `errorlint`: errors are matched with `errors.Is` / `errors.As` (we rely on `*payments.RejectedError`; a `==` or type switch on a wrapped error would silently turn "rejected" into "unknown").
- `forbidigo`: ban `fmt.Print*` and `log.Print*` in `internal/` (everything logs through `slog`, where the `safeError` rules apply).

Fix what the first run finds in one commit, and add `//nolint:<linter> // reason` only with a reason. Add `make lint`.

## Concurrency in CI
The base workflow already runs `go test -race -count=1 ./...`. Add a second step that repeats only the race tests, because a race that fails one run in twenty passes a single run:

```sh
go test -race -count=10 -run 'Concurrent|Race|Parallel|LockOrder' ./internal/...
```

If a repeated test is flaky, that is a bug in the code or the test. Fix it. Never lower the count to make it pass.

## Stripe contract tests
Goal: catch the day Stripe behaves differently from our fake. Few tests, each tied to something we rely on.

- **Location and gate:** `backend/internal/stripetest`, build tag `//go:build stripe`. They need `STRIPE_SECRET_KEY` (a test-mode key; the config loader already refuses live keys) and skip without it. `make test-stripe` runs `go test -tags stripe -count=1 ./internal/stripetest`.
- **Not in the required CI checks.** They need a secret, they are slow, and they depend on Stripe's uptime. Add them as a separate workflow, `workflow_dispatch` only (plus a weekly schedule), which reads the key from a repository secret and never runs for pull requests from forks.
- **No Postgres, no webhooks.** They call `StripeGateway` directly and compare with what the fake returns for the same call.

What each test pins down:
1. **Idempotent create:** two `CreatePaymentIntent` calls with the same key return the same PI id. (Fake: same.)
2. **Same key, different body:** Stripe returns an idempotency error, which `safeError` maps to a non-retryable result, not to `RejectedError`.
3. **Cancel states:** cancel a `requires_payment_method` PI succeeds; cancelling a `succeeded` PI (`pm_card_visa`, confirm, then cancel) is refused with `payment_intent_unexpected_state` and becomes `*payments.RejectedError`. Reconcile relies on exactly this.
4. **Declined card stays live:** confirm with `pm_card_chargeDeclined`; the PI goes back to `requires_payment_method`, not to a terminal state. (CLAUDE.md "there is no `failed` payment status".)
5. **Refund over the amount:** refund more than was paid is refused and mapped to `RejectedError`. A partial refund then a full one of the rest succeeds.
6. **Refund lookup by metadata:** a refund created with `metadata.refund_id` is found again by listing, which the "Stripe keys expire after 24h" rule depends on.
7. **Event list filter:** `Events.List` with the 15 handled types and `created[gte]` returns without a "too many types" error (limit 20).
8. **No secrets in errors:** a deliberately refused call returns an error whose text contains no client secret and no object body.

Each test cleans up what it creates where Stripe allows it (cancel open PIs) and names its objects with a `contract-test` metadata tag, so strays are easy to find in the Dashboard.

### Webhook path with the Stripe CLI
The signature and delivery path is tested by hand, using the `stripe-cli` service from `docker-compose.yml`:
- `stripe trigger payment_intent.succeeded` (and `payment_intent.payment_failed`, `charge.dispute.created`): the event is stored once, as `processed`. A trigger makes its own PI, so the handler must treat "unknown payment" as ignored (`TestRefundWebhookUnknownPaymentIsIgnored`, `TestDisputeOnUnknownPaymentIsIgnored` cover this).
- `stripe events resend <evt_id>` for an event already stored: `200`, no state change, still one `stripe_events` row.
- Send the same body with a changed byte to `/webhooks/stripe` with `curl`: `400`.

## Manual walkthrough (README)
Add a "Try it" section to `README.md`, kept in step with the `postman/` collection (same order, same names). One short block per card, each with the expected result:

| Card | Behaviour | Expected |
|---|---|---|
| `4242 4242 4242 4242` | success | order `paid`, one ledger pair, fulfilment ran once |
| `4000 0025 0000 3155` | 3DS required | `requires_action`, then `paid` after authentication |
| `4000 0000 0000 9995` | insufficient funds | declined, payment stays live, a retry with another card works |
| `4000 0000 0000 0002` | generic decline | same |
| `4000 0000 0000 0259` | dispute | `charge.dispute.created`, dispute row, ledger entries |
| any success card, then refund | partial and full refund | `partially_refunded`, then `refunded`; an over-refund is refused |

Then four "break it" steps, which are the invariants made visible: double-click Pay, replay a webhook with `stripe events resend`, stop `stripe-cli` and pay then run `make reconcile` (from 09), and send a client `amount` that differs from the order. Check the card numbers against the `test-cards` skill before writing them.

## Code and files
- `backend/.golangci.yml` (new), `make lint`.
- `.github/workflows/ci.yml`: lint step, repeated race step.
- `.github/workflows/stripe-contract.yml` (new): manual and weekly.
- `backend/internal/stripetest/` (new): tag `stripe`, one file per concern (`intents_test.go`, `refunds_test.go`, `events_test.go`), shared setup in `helpers_test.go`.
- `Makefile`: `lint`, `test-stripe`.
- `README.md`: the walkthrough.
- Existing test files: only the assertions for cases 4 and 5.

## Done when
- The coverage table has no "verify" row left, and every row names a test that fails if the invariant is broken. (Check by breaking each invariant on purpose, e.g. drop a unique index in a scratch migration, and seeing the named test fail.)
- `golangci-lint` is green in CI, and the repeated race step passes.
- `make test-stripe` passes against a test-mode account, and the weekly workflow has run once.
- A person who only has the README can run every card above and reach the stated result.

## Left for later
- **Coverage targets.** Coverage percent says little here; the invariant table matters more.
- **Fuzzing** the webhook parser and the money parsing.
- **Load tests** of `/pay` and the webhook endpoint.
- **Frontend tests**: feature 11 (Vitest) and 11b (Playwright, in CI on every PR).
- **Mutation testing** of the state-transition code.

## Implementation notes
- **Audit:** case 4 was already fully covered. Case 5 had one gap: nothing sent an amount to `/pay`. `TestPayIgnoresAmountSentByClient` closes it (the handler never reads the body). No bug found.
- **Lint:** `golangci-lint` v2.15.0 (pinned in CI and in the Makefile text; v2.6.2 is built with Go 1.24 and cannot lint a Go 1.26 module). The first run had 24 findings and none was a real bug. Fixed: two best-effort calls (`idempotency.release`, `RunLoop`) now discard their result on purpose. Configured away: `Rollback`/`Close` in `defer` (errcheck), De Morgan style advice, and `bodyclose`/`rowserrcheck`/`sqlclosecheck`/`noctx` in test files. Kept with a `//nolint` and a reason: four `fmt.Errorf("%w: %v", sentinel, cause)` calls that deliberately do not wrap the cause, and two `rows.Close()` calls that must run before the transaction's next query. `build-tags: [stripe]` makes lint cover the contract tests too.
- **Contract tests:** 8 tests in `internal/stripetest` (tag `stripe`), all green against test mode. Stripe behaved like the fake in every case; one test failed on first run because the test retried a refund with a different `order_id` in its metadata, which Stripe rightly refuses as a changed request under the same key. Test objects carry `contract-test-` in `metadata.order_id`. The plan's idea of capturing stripe-go's logger was dropped: its logger writes to a stderr handle made at package init, so a test cannot capture it. The `LevelNull` setting is covered by the error-text test and by 09's note.
- **Workflows:** `stripe-contract.yml` is `workflow_dispatch` plus weekly, and reads the repository secret `STRIPE_TEST_SECRET_KEY`. **That secret must be created in the repo settings; the workflow has not run in GitHub yet.** CI's new lint and repeated-race steps have not run in GitHub either, only their commands locally (without `-race`: this machine has no C compiler).
- **Not built:** `stripe trigger` / `stripe events resend` are documented as manual steps in the README, not automated.
