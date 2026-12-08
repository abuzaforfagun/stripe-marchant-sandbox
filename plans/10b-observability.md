# 10b - Observability and alerts

## Why
Most of the money work in this project happens away from any request: webhooks, the outbox worker, the refund sweeper and the reconciliation job. When one of them breaks, nothing fails loudly. An order stays `awaiting_payment`, a refund stays `pending`, a flagged webhook sits in `stripe_events`, and the only trace is a log line nobody reads. The reconciliation report finds most of this, but only if someone runs `make reconcile` and reads it.

This feature makes those failures visible and makes them call for a person:
1. **Metrics** for the signals that mean money is wrong or work is stuck.
2. **Correlated logs**, so one order can be followed from `/pay` to fulfilment.
3. **Alerts** with a short runbook each, delivered by Alertmanager.

Numbered 10b so the other feature numbers stay stable. It comes after 10 and before 11, so the flows tried from the React app can already be seen.

Rules that still apply:
- Observability only watches. It never changes state and never calls Stripe.
- No personal data, client secrets, card data or raw `*stripe.Error` in metrics, labels, logs or alert text.
- **No ids as metric labels.** Order, payment, refund, customer and event ids go in logs and the reconcile report, never in labels. Every label value creates a new time series, and customer ids are personal data. Labels are small fixed sets (event type, result, operation, kind).
- No new migration. Every gauge below reads tables and indexes that already exist.

## Metrics

### Where they are recorded
The domain packages stay almost untouched. Metrics are recorded at the edges:

| Signal | Recorded in |
|---|---|
| HTTP requests | a gin middleware next to the access log (route template, not the raw path), reporting to a `RequestObserver` in `Deps` |
| Idempotency results | a decorator around the idempotency store (`metrics.Idempotency`) |
| Webhook results | a decorator around the webhook processor (`metrics.Webhooks`) |
| Stripe calls | a `payments.Gateway` decorator (`metrics.Gateway`) wrapping the real gateway in `cmd/server` |
| Reconciliation | `RunLoop` gets an `OnRun(Report, error)` hook; `cmd/server` turns the report into gauges |
| Outbox, sweeper, reconcile heartbeats | an `OnTick func()` in each worker's `Config`, no-op by default |
| Stuck work in the DB | a Prometheus collector that runs a few cheap read-only queries on each scrape |

New package `internal/metrics`: the Prometheus registry, the metric definitions, the decorators, the DB collector and the report mapping. Only `cmd/server` and `internal/metrics` import `client_golang`; `internal/http` depends on a small `RequestObserver` interface.

### Endpoint
- `/metrics` is served on its own listener, `METRICS_ADDR` (default `:2112`). It is **not** on the API router, so it is outside CORS and is not published to the host by default. Prometheus scrapes `backend:2112` inside Compose.
- `cmd/reconcile` (the one-shot binary) exposes no metrics; its exit code and printed report are enough.

### The metrics

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `http_requests_total` | counter | `route`, `method`, `status` | Requests by route template (`/orders/:id/pay`) |
| `http_request_duration_seconds` | histogram | `route`, `method` | Latency |
| `webhook_events_total` | counter | `type`, `result` (`processed`, `duplicate`, `flagged`, `failed`, `rejected`) | Every webhook, by outcome. `rejected` = bad signature, `type` is `unknown` there |
| `stripe_requests_total` | counter | `operation`, `outcome` (`ok`, `rejected`, `unknown`) | `unknown` = timeout, network or 5xx: the outcome Stripe may or may not have applied |
| `stripe_request_duration_seconds` | histogram | `operation` | Latency per Stripe call |
| `idempotency_requests_total` | counter | `result` (`new`, `replayed`, `conflict`, `in_progress`) | Our own `Idempotency-Key` handling |
| `outbox_pending_messages` | gauge | | Rows still to send (collector) |
| `outbox_oldest_pending_age_seconds` | gauge | | Age of the oldest pending row (collector, `0` when none) |
| `outbox_dead_messages` | gauge | | Rows that hit `outbox.DefaultMaxAttempts` (collector) |
| `refunds_pending` | gauge | | Refunds `pending` or `requires_action` (collector) |
| `refunds_oldest_pending_age_seconds` | gauge | | Age of the oldest one (collector) |
| `webhook_events_flagged` | gauge | | `stripe_events` rows in `flagged` (collector): flags waiting for a person |
| `reconcile_runs_total` | counter | `result` (`clean`, `problems`, `failed`, `skipped`) | `skipped` = another run held the advisory lock |
| `reconcile_last_success_timestamp_seconds` | gauge | | Set when a run finishes without a step error |
| `reconcile_problems` | gauge | `kind` | Size of each problem list in the last report (`unbalanced_journals`, `amount_mismatch`, `money_on_unpaid_order`, `orphan_payment_intent`, `livemode_event`, `flagged`, ...). Set every run, `0` when clean |
| `reconcile_healed_total` | counter | `kind` | Rows the job changed: each one was a lost webhook |
| `worker_last_tick_timestamp_seconds` | gauge | `worker` (`outbox`, `refund_sweeper`, `reconcile`) | Heartbeat, set on every loop pass |

Plus the Go runtime and process metrics `client_golang` gives by default.

The collector's queries have a 2s timeout and use the partial indexes from 07-09. If the DB is down the scrape still answers, without those gauges, and `/readyz` already reports the outage.

## Correlated logs
Today the request id stops at the HTTP layer.
- New small package `internal/logctx`: `With(ctx, args...) context.Context` stores attributes in the context, and a `slog.Handler` wrapper adds them to every record logged with `InfoContext`/`ErrorContext`.
- The request id middleware puts `request_id` into `c.Request.Context()`. Handlers add `order_id` (and `refund_id`) once they know it.
- Domain packages switch to the `...Context` log calls. They keep logging ids only, never personal data.
- The outbox worker logs `outbox_id`, `topic` and the order id from the message, and the reconcile run logs a `run_id`. No schema change: the outbox row is linked to its order by the order id, not by request id.
- Result: `docker compose logs backend | grep <order_id>` shows the whole story, from `/pay` through the webhook to fulfilment.

## Alerts

### How they are delivered
A Compose profile `obs` adds:
- **Prometheus** (host port `9090`): scrapes the backend every 15s, loads `observability/prometheus/alerts.yml`.
- **Alertmanager** (host port `9093`): groups and sends alerts. The default config (`alertmanager.yml`) only shows them in its own UI. `ALERTMANAGER_CONFIG=alertmanager.slack.yml` also posts them to Slack, reading the incoming-webhook URL from `observability/alertmanager/slack_url` (git-ignored, via `api_url_file`), so no secret is committed.
- **Grafana** (host port `3001`): a provisioned Prometheus data source and one dashboard (`observability/grafana/payments.json`): webhook results, Stripe call outcomes, outbox and refund backlogs, reconcile problems and heartbeats.

`make obs-up` runs `docker compose --profile obs up -d`. The `obs` profile is optional; the app runs the same without it.

### The rules
The rules are in `observability/prometheus/alerts.yml`. Each one has a promtool test in `alerts_test.yml` and a runbook section below. A Go test checks both.

**Critical: money may be wrong**

| Alert | Fires when | For |
|---|---|---|
| `ReconcileMoneyProblem` | the last report has any money list non-empty: the five ledger checks, `amount_mismatch`, `flagged`, `money_on_unpaid_order`, `paid_without_payment`, `orphan_payment_intent` | 0m |
| `WebhookFlagged` | `webhook_events_flagged > 0` | 0m |
| `LivemodeEventSeen` | `reconcile_problems{kind="livemode_event"} > 0` | 0m |

**Warning: work is stuck or failing**

| Alert | Fires when | For |
|---|---|---|
| `WebhookFailing` | any `failed` webhook of a type in the last 10m | 10m |
| `WebhookSignatureRejected` | more than 3 rejected signatures in 10m | 0m |
| `OutboxDeadMessage` | `outbox_dead_messages > 0` | 0m |
| `OutboxBacklog` | `outbox_oldest_pending_age_seconds > 300` | 5m |
| `RefundStuck` | `refunds_oldest_pending_age_seconds > 3600` | 0m |
| `PaidOrderUnfulfilled` | `reconcile_problems{kind="unfulfilled_orders"} > 0` | 0m |
| `StripeUnknownOutcomes` | more than 5 `unknown` outcomes of one operation in 10m | 5m |
| `ReconcileHealing` | `reconcile_healed_total` grew in the last hour | 0m |
| `ReconcileItemErrors` | `reconcile_problems{kind="item_errors"} > 0` | 25m |
| `HighServerErrorRate` | over 5% of API requests are 5xx | 5m |

`ReconcileHealing` is a warning, not information: each healed row is a webhook we lost, so something in the delivery path is broken even if the money is now right.

**Critical: something is down, or not running**

These catch a silent failure: a worker that stopped is the one thing no other alert would show.

| Alert | Fires when | For |
|---|---|---|
| `BackendDown` | `up{job="backend"} == 0` | 1m |
| `ReconcileNotRunning` | no successful run for 30m, and the process is older than 30m | 0m |
| `ReconcileRunFailed` | a run failed in the last 30m | 0m |
| `WorkerStalled` | the `outbox` or `refund_sweeper` heartbeat is older than 180s | 0m |
| `DatabaseStatsUnavailable` (warning) | `db_stats_scrape_success == 0` | 5m |

The rule file hard-codes the reconcile window for the default `10m` interval (30m). If `RECONCILE_INTERVAL=0` (job off), `ReconcileNotRunning` fires on purpose.

While `BackendDown` fires, Alertmanager holds back every other alert (an inhibit rule): they are all computed from the backend's metrics.

### Runbook
What each alert means and what to do first. Ids are never in the alert: get them from `make reconcile` (the report), the logs (`docker compose logs backend | grep <id>`) or the database.

#### ReconcileMoneyProblem
Our records and Stripe, or our own ledger, disagree. The `kind` label says which list in the report.
1. Run `make reconcile` and read `money_problems`: the ids are there.
2. Match each id against the Stripe Dashboard (test mode): the PaymentIntent, its refunds, its disputes.
3. Fix by hand. The ledger is append-only, so correct it with a reversing journal, never an UPDATE. `money_on_unpaid_order` needs a refund by hand. `orphan_payment_intent` gives the order id from the PaymentIntent's metadata.

#### WebhookFlagged
A Stripe event failed a safety check (for example, the amount at Stripe differs from ours) and was stored as `flagged` with a `200`.
1. `SELECT id, type, error FROM stripe_events WHERE status = 'flagged'`.
2. Compare the object in the Dashboard with our order and payment, and fix the data.
3. To process the event again, delete its `stripe_events` row and resend it (`stripe events resend <evt>`). The alert clears when no row is `flagged`.

#### LivemodeEventSeen
Reconciliation listed a live-mode event. Our keys are test-mode only, so this means a live key is configured somewhere it should not be. Stop and check `STRIPE_SECRET_KEY`. The event was skipped, not processed.

#### WebhookFailing
Webhooks of one type keep returning `500`, so Stripe retries them (for a few hours in test mode). Look for `webhook failed` in the logs: the error says why (database down, lock timeout, Stripe unreachable). Fix the cause; Stripe's retries, or the next reconciliation run, heal the rows.

#### WebhookSignatureRejected
Deliveries fail the signature check (`400`). Usually `STRIPE_WEBHOOK_SECRET` does not match the running `stripe-cli`, which prints a new secret when it restarts without a fixed one. Copy the `whsec_...` it prints into `.env` and restart the backend. If the requests are not from `stripe-cli`, someone is posting to the endpoint.

#### OutboxDeadMessage
An outbox message reached the worker's maximum attempts: an order was paid but not fulfilled.
1. `SELECT id, order_id, attempts, last_error FROM outbox WHERE processed_at IS NULL AND attempts >= 10`.
2. Fix the cause in `last_error`.
3. `UPDATE outbox SET attempts = 0, available_at = now() WHERE id = '<id>'`. Handlers are idempotent, so a retry is safe.

#### OutboxBacklog
The oldest message still being retried is over 5 minutes old: fulfilment is stalling. Check `WorkerStalled`, then `last_error` on the oldest rows. A handler failing every time grows the backoff (up to 5 minutes) until the message dies.

#### RefundStuck
A refund has been `pending` for over an hour. Find it with `make reconcile` (`refunds_pending_over_1h`).
- No `stripe_refund_id`: the sweeper should finish it. Check `WorkerStalled` and the `stuck refund not finished` log lines.
- With a `stripe_refund_id`: look at it in the Dashboard. Reconciliation syncs it; if Stripe still says `pending`, wait.

#### PaidOrderUnfulfilled
An order was paid over an hour ago and has no fulfilment. See `OutboxDeadMessage` and `OutboxBacklog`: the `order.paid` message is dead or stuck. If there is no outbox row at all, the paying branch of `Sync` did not write one: treat it as a bug.

#### StripeUnknownOutcomes
Stripe calls of one operation keep ending with no clear answer (timeout, network error, 5xx). Check status.stripe.com and the network. The code is built for this: unknown refunds stay `pending` for the sweeper, unknown cancels are retried with the same idempotency key. Nothing needs fixing by hand unless it lasts.

#### ReconcileHealing
Reconciliation changed a row or stored an event a webhook should have delivered: webhooks are being lost. Check that `stripe-cli` is up (`docker compose --profile dev ps`) and that its `--events` list matches `webhooks.HandledTypes()`. A rare one right after a deploy or restart is expected.

#### ReconcileItemErrors
Some items fail on every run for about half an hour. Look for `reconcile item failed` in the logs: the item and id are there. A lock timeout clears by itself; anything else needs fixing.

#### HighServerErrorRate
More than 5% of API requests fail with `5xx`. Look for `request failed`, `payment provider error` and `panic` in the logs, and check `/readyz`.

#### BackendDown
Prometheus cannot reach `backend:2112`. Check `docker compose ps` and `make logs`. If the API is up but metrics are not, check `METRICS_ADDR`.

#### ReconcileNotRunning
No reconciliation run has succeeded for 30 minutes. Check `RECONCILE_INTERVAL` (`0` turns the job off, and this alert fires on purpose), and look for `reconcile failed` or `reconcile skipped` in the logs. `make reconcile` runs one pass by hand.

#### ReconcileRunFailed
A step could not run at all (database down, or a Stripe list call failed). The other steps still ran. The `reconcile failed` log line has the error. The next run tries again.

#### WorkerStalled
The `outbox` worker or the refund sweeper has not looped for 3 minutes. Its goroutine is stuck (a message past its timeout, a lock) or gone. Restart the backend: a claimed message rolls back and stays pending, so nothing is lost.

#### DatabaseStatsUnavailable
The backend cannot read the gauges for stuck work from the database. While this fires, `OutboxDeadMessage`, `OutboxBacklog`, `RefundStuck` and `WebhookFlagged` cannot fire. Check `/readyz` and the database.

### Stripe's own alerts
Stripe emails the account owner when a **registered** webhook endpoint keeps failing, and shows failed deliveries in Workbench. Our local setup forwards events with `stripe-cli` and has no registered endpoint, so that doesn't apply here; our own alerts are the only ones. Note this in the README.

## Code
- `internal/metrics` (new): registry, definitions, gin middleware, `Gateway` decorator, DB collector, `FromReport(Report)`.
- `internal/logctx` (new): context attributes and the `slog.Handler` wrapper.
- `internal/http`: metrics middleware after the access log; webhook handler counts results; idempotency middleware counts results; `logctx` for `request_id` and `order_id`.
- `internal/outbox`, `internal/refunds` (sweeper), `internal/reconcile`: an `OnTick` hook in `Config`, an `OnRun` hook for reconcile. `...Context` log calls.
- `internal/config`: `METRICS_ADDR` (optional, default `:2112`, empty turns the listener off).
- `cmd/server`: builds the registry, wraps the gateway, starts the metrics listener and shuts it down with the API.
- `observability/`: `prometheus/prometheus.yml`, `prometheus/alerts.yml`, `prometheus/alerts_test.yml`, `alertmanager/alertmanager.yml`, `grafana/` provisioning and dashboard.
- `docker-compose.yml`: `prometheus`, `alertmanager`, `grafana` under profile `obs`.
- Makefile: `obs-up`, `obs-down`, `alerts-test` (`promtool check rules` + `promtool test rules`).
- Dependency: `github.com/prometheus/client_golang`.

## Tests
- **Alert rules, in CI:** `promtool test rules observability/prometheus/alerts_test.yml` with a series for each alert that must fire and one that must not (for example, a flagged gauge of `0`, a heartbeat 60s old). A new CI step runs it in the `prom/prometheus` image.
- **Webhook metrics:** with the fake gateway, a processed, duplicate, flagged, failed and bad-signature webhook each bump the right `result` (`prometheus/testutil`).
- **Gateway decorator:** an ok call, a `*payments.RejectedError` and a timeout give `ok`, `rejected`, `unknown`; the decorator returns the inner error unchanged.
- **DB collector** (real Postgres): a dead outbox row, an old pending refund and a flagged event show in the gauges. Tests check for at least their own rows, since the test DB is shared.
- **Report gauges:** a report with one amount mismatch sets `reconcile_problems{kind="amount_mismatch"} 1`, and a clean report sets every kind back to `0`.
- **Label safety:** a test lists every label value the registry holds after the tests above and fails on anything that looks like a UUID, a Stripe id (`pi_`, `re_`, `evt_`, `ch_`, `cus_`) or an email.
- **logctx:** a record logged with a context carries `request_id` and `order_id`.

## Testing by hand
With `make up && make obs-up`:
- **Flagged:** use the reconcile "flagged" setup (a payment whose amount differs at Stripe). `WebhookFlagged` fires in Alertmanager within a minute.
- **Lost webhook:** `docker compose stop stripe-cli`, pay an order, wait for the reconcile run. `ReconcileHealing` fires.
- **Wrong secret:** change `STRIPE_WEBHOOK_SECRET`, restart the backend, `stripe trigger payment_intent.succeeded`. `WebhookSignatureRejected` fires.
- **Stopped job:** set `RECONCILE_INTERVAL=0` and restart. `ReconcileNotRunning` fires after the window.
- **Backend down:** `docker compose stop backend`. `BackendDown` fires after 1m.
- Follow one order through the logs by its id, from `/pay` to `fulfilment`.

## Done when
- Each alert in the rules has a `promtool` test that fires it and one that keeps it quiet, and CI runs them.
- Each "Testing by hand" case fires its alert in Alertmanager, and it resolves after the fix.
- No metric label holds an id or personal data (the label-safety test).
- One order's whole path can be followed in the logs by its `order_id`.
- The app runs the same without the `obs` profile, and with `METRICS_ADDR` empty.

## Left for later
- Tracing (OpenTelemetry) across HTTP, DB, Stripe and the outbox worker.
- Storing reconcile reports in a table to see trends.
- Paging (PagerDuty, Opsgenie) and on-call schedules.

## Implementation notes

- **Decorators instead of handler code.** Webhook and idempotency results are counted by decorators (`metrics.Webhooks`, `metrics.Idempotency`) wrapped in `cmd/server`, like the gateway, so `internal/http` has no Prometheus import. Results gained `ignored` (webhooks) and `error` (idempotency).
- **Series start at 0.** `increase()` cannot see a counter's first sample, so a counter born at 1 would never fire `ReconcileHealing` or `WebhookSignatureRejected`. `Metrics.initSeries` creates every series an alert reads at 0: all problem kinds, healed kinds, run results, `rejected` webhooks, `failed` for each handled type, `unknown` for each Stripe operation. `TestAlertedSeriesStartAtZero` guards it.
- **Alerts added to the plan's list:** `PaidOrderUnfulfilled`, `ReconcileItemErrors` and `DatabaseStatsUnavailable` (without it, a database the collector cannot read would silently mute four alerts). `WorkerStalled` waits 180s, not 120s: the sweeper loops every 60s. `ReconcileNotRunning` also needs the process to be 30m old, because the last-success gauge starts at 0. While `BackendDown` fires, Alertmanager holds back every other alert.
- **Sweeper heartbeat** beats after each refund too, not only after a pass, so a long backlog is not reported as a stalled worker (payment-safety review).
- **A failed reconcile run** keeps the last complete report's problem gauges: a failed step leaves its lists empty, which would clear a known problem. It still counts healed rows and the failure. A run cut short by shutdown is not recorded.
- **`refunds_pending`** counts `pending` only, like the report's `refunds_pending_over_1h`; `requires_action` can legitimately wait on the customer.
- **Slack** is a second Alertmanager config (`alertmanager.slack.yml`), chosen with `ALERTMANAGER_CONFIG`, because a config that points at a missing `slack_url` file would fail.
- **Logs:** the request id middleware is now `logContext`. It also sets `order_id` on `/orders/:id...` routes, and it regenerates an `X-Request-ID` over 64 characters. Webhook processing adds `event_id`, `event_type` and, if the object's `metadata.order_id` is a UUID, `order_id` (`webhooks.Result.OrderID`, for logs only). Each reconcile run logs a `run_id`. Domain packages log with `...Context`.
- **Image versions** are pinned: `prom/prometheus:v3.5.0`, `prom/alertmanager:v0.28.1`, `grafana/grafana:12.1.0`. CI and `make alerts-test` run `promtool` from the Prometheus image.
- **Verified by hand** (this branch's server on a scratch database, ports 8082/2113, with Prometheus, Alertmanager and Grafana containers): `/metrics` is only on its own port. A flagged event fired `WebhookFlagged` in Alertmanager and resolved when the row was removed. Five bad signatures fired `WebhookSignatureRejected`. A reconcile run set the run, last-success and Stripe metrics, and the dashboard loaded with live data. Stopping the server fired `BackendDown`, and Alertmanager suppressed the other firing alerts. The scratch database shared the Stripe test account, so reconciliation found that account's PaymentIntents as orphans and replayed its events, which fired `ReconcileMoneyProblem` and `ReconcileHealing` as designed. The Stripe-driven cases (lost webhook with `stripe-cli` stopped) were not run by hand.

