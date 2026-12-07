# 11b - Browser end-to-end tests

## Objective
Prove the whole payment flow in a real browser on every pull request: the React app, the Go API, Postgres, Stripe test mode and the webhook, together. A PR cannot merge unless the e2e job passes. Each run posts a recording of every test as a comment on the PR, so a reviewer can watch what the browser did.

Numbered 11b because it tests feature 11 and keeps the other numbers stable. It needs feature 11 merged.

## Policy change
Until now, tests that call real Stripe never ran on pull requests (`stripe-contract.yml`: "Stripe's uptime should not block a merge"). This feature reverses that for the e2e job on purpose. The Payment Element and the webhook cannot be faked in a browser test, and the owner accepts that a Stripe test-mode outage can block a merge. To soften it:
- The job retries a failed test once (`retries: 1`).
- Anyone can rerun the job from the PR page.
- The contract tests stay off PRs; only the e2e job changes.

## Stack
- `@playwright/test` with Chromium only, in `frontend/` (its own `playwright.config.ts`, tests in `frontend/e2e/`).
- The real stack from `docker-compose.yml`: `db`, `migrate`, `backend`, `frontend`, and `stripe-cli` (profile `dev`) to forward webhooks.
- `ffmpeg` (preinstalled on GitHub's Ubuntu runners) to turn videos into GIFs.

## Tests (`frontend/e2e/`)
Each test starts from an empty cart, adds seeded products through the UI and pays through the Payment Element.

| Test | Card | Expects |
|---|---|---|
| Pays and is fulfilled | `4242 4242 4242 4242` | order page shows "Payment received"; the API reports `paid`, then `fulfilled_at` set |
| Decline, then pay | `4000 0000 0000 0002`, then 4242 | Stripe's decline message on `/checkout`; the second card pays the **same** order |
| 3D Secure | `4000 0025 0000 3155` | the test-mode challenge is completed ("Complete"); order ends `paid` |
| Double-click Pay | 4242 | exactly one `payments` row and one order for this checkout |
| Reload mid-checkout | 4242 | reloading `/checkout` before paying keeps the same order; one order, one payment |
| Server prices win | 4242 | the checkout total is the server's, and the order page total matches it |

Rules:
- **One worker, tests run in order.** They share one database and one Stripe account.
- **DB checks** (`payments`/`orders` counts) go through one helper that runs `docker compose exec -T db psql`. The test reads only counts and statuses, never card or secret data.
- **Payment Element access** (Stripe's iframes, field names, the 3DS challenge frame) lives in one helper, `e2e/stripe.ts`, so a Stripe markup change is fixed in one place.
- **Waiting for the webhook:** the order page polls for 60s; the test waits for "Payment received" with a 90s timeout. No fixed sleeps.
- **Recording:** `video: 'on'` for every test. **No traces and no HAR** in CI: they would hold the PaymentIntent client secret, and artifacts on a public repo can be downloaded by any signed-in user. The video shows the page only, not the address bar.

## CI (`.github/workflows/e2e.yml`)
Runs on `pull_request` to `main` (opened, synchronize, reopened), and by hand (`workflow_dispatch`). `concurrency: e2e-${{ github.event.pull_request.number }}` cancels an older run of the same PR.

1. **Skip for forks:** `if: github.event.pull_request.head.repo.full_name == github.repository`. Forks get no secrets; a skipped job does not block the required check. Never use `pull_request_target`.
2. Write `.env` from `.env.example` plus repository secrets `STRIPE_TEST_SECRET_KEY` and `STRIPE_TEST_PUBLISHABLE_KEY` (test keys; the backend refuses live ones). Get `STRIPE_WEBHOOK_SECRET` with `stripe-cli listen --print-secret` using the same key. Never echo any of them.
3. `make up`, start `stripe-cli`, wait for `/readyz` and for the frontend on :5173, then `make seed`.
4. `npx playwright install --with-deps chromium`, then `npx playwright test`.
5. **Always** (pass or fail):
   - Convert each `video.webm` to a GIF (`ffmpeg`, 8 fps, 800px wide, aiming at ~2 MB each).
   - Upload the webm files and the Playwright HTML report as a workflow artifact (14 days).
   - Publish the GIFs and update the PR comment (below).
   - On failure, upload `docker compose logs backend stripe-cli` as an artifact too.
6. `docker compose down -v`.

Permissions: `contents: write` (media branch) and `pull-requests: write` (comment), at job level only.

## Videos in the PR comment
GitHub's API cannot attach a file to a comment; drag-and-drop uploads exist only in the web UI. So:
- GIFs are pushed to an orphan branch **`e2e-media`** under `pr-<number>/`. Each run replaces that folder, so only the latest run is kept.
- The comment embeds them through `https://github.com/<owner>/<repo>/raw/e2e-media/pr-<n>/<file>.gif` (the repo is public, so they show inline for everyone).
- One comment per PR, found by a hidden marker `<!-- e2e-videos -->` and edited on each run, not a new comment per push. It shows the commit SHA, pass/fail per test with its GIF, and a link to the run and its artifact (full-quality webm).
- When a PR is closed, a small job in the same workflow (`pull_request: closed`) deletes `pr-<n>/` from `e2e-media`. The branch history still grows; if it gets large, recreate the orphan branch (the only branch that may ever be force-pushed, and only by this workflow).
- `e2e-media` is never merged anywhere and must not be protected.

## Local use
- `make e2e`: runs Playwright against a stack you already started (`make up`, `stripe-cli`, `make seed`), with videos in `frontend/test-results/` (git-ignored).
- `make e2e-ui`: Playwright's UI mode for writing and debugging tests.
- Local runs may use traces (`--trace on`); traces are never uploaded.

## Steps
1. Add `@playwright/test`, `playwright.config.ts` (baseURL `http://localhost:5173`, Chromium, 1 worker, `retries: process.env.CI ? 1 : 0`, `video: 'on'`, trace off in CI), `e2e/` with the helpers and the tests above. Keep Playwright out of Vitest (`vite.config.ts` excludes `e2e/`) and out of the Docker image (`.dockerignore`).
2. `make e2e` / `make e2e-ui`; ignore `test-results/` and `playwright-report/`.
3. `.github/workflows/e2e.yml` with the steps above, including the GIF, media-branch and comment steps and the cleanup on close.
4. Add repository secrets `STRIPE_TEST_SECRET_KEY` (exists for contract tests) and `STRIPE_TEST_PUBLISHABLE_KEY`.
5. Make `e2e` a required status check on `main` (branch protection, together with the `backend` and `frontend` CI jobs).
6. Docs: README (Testing table, Commands, how to watch a run), `CLAUDE.md` (the e2e rules: one helper for Stripe's iframes, no traces in CI, Stripe can block a merge), `plans/10-testing.md` (new layer row; the "double POST /pay" invariant also covered end to end), and the comment at the top of `stripe-contract.yml` (contract tests stay off PRs, e2e does not).

## Done when
- A PR from a branch of this repo runs `e2e`; all six tests pass against Stripe test mode.
- The PR has one comment with a GIF per test that plays inline, and a second push updates the same comment instead of adding one.
- Breaking the checkout on purpose (for example removing the double-submit guard) fails the job, and the PR cannot be merged.
- Closing the PR removes its folder from `e2e-media`.
- No client secret, card number other than Stripe test cards, or key appears in logs, artifacts or the comment.

## Implementation notes
- **Built as planned:** six tests in `frontend/e2e/checkout.spec.ts`; Stripe markup only in `e2e/stripe.ts`; DB counts only in `e2e/db.ts`; `e2e.yml` with the `e2e` and `cleanup` jobs; `.github/scripts/e2e-report.mjs` (GIFs and comment text) and `e2e-media.sh` (publish and remove on `e2e-media`); `make e2e` and `make e2e-ui`.
- **Stripe's Payment Element lists several methods** (card, bank, wallets), so the card fields appear only after clicking "Card". The helper does that.
- **3D Secure:** the test page is an iframe inside `iframe[src*="three-ds-2-challenge"]`, named `stripe-challenge-frame`. An early click on Complete does nothing, so the helper clicks until the challenge frame is gone.
- **Recording is per test, in `test-results/`.** GIFs are named by test title and stored under `pr-<n>/<sha7>/`; the sha in the path keeps GitHub's image cache from showing an old run. Each run replaces the whole `pr-<n>/` folder. Passing tests are collapsed in the comment, failed ones open.
- **Checked locally** (2026-12-08, real Stripe test mode): all six pass (about 1.7 min). Breaking key reuse on purpose (a new attempt on every load) makes the reload test fail with two orders instead of one. The report script made real GIFs from real videos (about 0.9 MB each), and the publish/remove script was tested against a local bare repository (replace, a second PR untouched, remove, nothing-to-change).
- **Not checked until the first PR run:** the workflow itself on GitHub's runners (Docker, the webhook-secret step, `ffmpeg`), pushing to `e2e-media`, and the comment. Making `e2e` a required check is a branch-protection setting, done after the first green run, because a required check that has never run blocks every PR.
