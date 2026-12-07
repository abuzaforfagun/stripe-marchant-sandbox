# 11 - React Frontend

## Objective
A separate React project in `frontend/` that drives the payment flow against the Go API. It holds no secrets and no business rules: the backend decides prices, totals and order state, and the UI shows what it returns.

## Stack
Vite + React + TypeScript, `react-router`, `@stripe/stripe-js`, `@stripe/react-stripe-js`, `@tanstack/react-query` for fetching and polling. Vitest + Testing Library + MSW for tests.

## Out of scope
Auth, refunds/disputes UI, an admin view, styling beyond plain CSS. Refunds and disputes are shown read-only on the order page only because `GET /orders/{id}` already returns them.

## API the frontend uses
| Call | Request | Response |
|---|---|---|
| `GET /products?limit&offset` | `limit` 1-100 (default 50) | `{ products: [{ id, name, price_amount, currency }] }` |
| `POST /orders` | `Idempotency-Key`, `{ customer_id, items: [{ product_id, quantity }] }` | `201` order: `id, status, payment_status, total_amount, currency, items[]` with `unit_amount` |
| `POST /orders/{id}/pay` | `Idempotency-Key`, no body | `{ client_secret, publishable_key }` |
| `GET /orders/{id}` | | order + `refunded_amount`, `refunds[]`, `dispute` |

Errors are RFC 7807 (`{ type, title, status, detail }`). `customer_id` is the static `VITE_CUSTOMER_ID` (no auth in this project).

## Pages
1. **`/` products**: paged list from `GET /products`, add to cart. The cart (`product_id` + `quantity` only) lives in `localStorage`. Prices shown here are for browsing only.
2. **`/checkout`**:
   - Creates the order (`POST /orders`) and shows the **server's** `items`, `total_amount` and `currency`, not the cart's sums.
   - Calls `POST /orders/{id}/pay`, then `loadStripe(publishable_key)` (once per key) and renders `<Elements options={{ clientSecret }}>` with `<PaymentElement>`.
   - Submit calls `stripe.confirmPayment({ elements, redirect: 'if_required', confirmParams: { return_url: <origin>/orders/{id} } })`.
   - No error: navigate to `/orders/{id}`. Error: stay, show `error.message`, and let the user try again on the **same** PaymentIntent (no new order, no new `/pay` call). A declined PaymentIntent stays payable.
3. **`/orders/:id`**: the `return_url` target and the result page.
   - Polls `GET /orders/{id}` every 1.5s. It stops on a final status: `paid`, `partially_refunded`, `refunded`, `cancelled`, `expired`. There is no `failed` order status.
   - After 60s without a final status, stop and show "still processing, refresh later" with a refresh button. Webhook delay is normal.
   - Redirect methods come back with `?payment_intent=…&redirect_status=…`. Use `redirect_status` only for the first message ("confirming…" / "payment failed"); the backend status is the truth. If `redirect_status=failed` and the order is not paid, show "payment didn't go through" and a link back to `/checkout` (see Implementation notes: `payment_status` is only `unpaid`/`paid`).
   - Shows `status`, `payment_status`, the total, and any refunds/dispute.

## Idempotency keys
- **One key per POST, per intent.** `POST /orders` and `POST /orders/{id}/pay` each get their own UUID (`crypto.randomUUID()`).
- Keys and the created order id are kept in `localStorage` under a hash of the cart. A retry, double-click, page reload or second tab reuses them, so the server replays the same order and the same client secret.
- When the cart changes, drop both keys and the order id. The next checkout creates a new order. The old order is abandoned and left for the backend to expire.
- Never send amounts or currency; the server ignores them and the UI must not imply otherwise.

## Error handling
| Response | Meaning | UI does |
|---|---|---|
| `400` | bad input | show `detail` |
| `404` | order not found | "order not found" page |
| `409` "still in progress" | same key in flight | retry the same key after 1s (max 3 times) |
| `409` "cannot be paid" | order already paid/cancelled/expired | go to `/orders/{id}` |
| `409` "payment was replaced" | PaymentIntent was superseded | new `/pay` key, call `/pay` once more |
| `422` key reused with different body | client bug (cart changed, key kept) | new keys, show "cart changed, try again" |
| `502` + `Retry-After` | Stripe unreachable | retry the same key after `Retry-After`, then show a retry button |
| network error / `5xx` | unknown | retry button that reuses the same key |

Submit is disabled while any request or `confirmPayment` is in flight, and until Stripe and Elements have loaded.

## Money display
Amounts are integer minor units. Format with `Intl.NumberFormat(…, { style: 'currency', currency })`, dividing by `10 ** fractionDigits` from the formatter's `resolvedOptions()` (zero-decimal currencies like JPY work). Never do money arithmetic in the UI beyond the cart preview.

## Steps
1. `npm create vite@latest frontend -- --template react-ts`; add ESLint and the `typecheck` script.
2. `src/api/`: typed client (one function per call above), `ApiError` from RFC 7807 bodies, key storage helper.
3. Pages and routing, checkout form, `useOrderPolling` hook, money formatter.
4. `frontend/Dockerfile` (Vite dev server, `--host 0.0.0.0`, port 5173) and a `frontend` service in `docker-compose.yml` (replace the placeholder comment). Browser calls go straight to `VITE_API_URL=http://localhost:8081`; CORS already allows `http://localhost:5173` and the `Idempotency-Key` header, so no Vite proxy. `.env.example` gains `VITE_API_URL` and `VITE_CUSTOMER_ID`.
5. Tests (Vitest + Testing Library, MSW for HTTP, `@stripe/react-stripe-js` mocked):
   - polling stops on each final status and times out with the "still processing" message;
   - checkout: submit disabled in flight; double-click sends one `/pay`; retry reuses the key; a cart change makes new keys; `409` replaced gets a new `/pay` key; a decline shows `error.message` and keeps the form.
6. CI: a `frontend` job in `.github/workflows/ci.yml` running `npm ci`, lint, typecheck, test and build. Add `make fe-test` / `make fe-dev` to the Makefile and the commands to `CLAUDE.md`.

## Done when
From the browser, with `make up` and the Stripe CLI forwarding webhooks:
- `4242 4242 4242 4242` pays and the order page flips from `awaiting_payment` to `paid` after the webhook.
- `4000 0025 0000 3155` (3DS) completes the challenge and ends `paid`.
- `4000 0000 0000 0002` (decline) shows Stripe's message on `/checkout`; paying again with 4242 succeeds on the same order.
- Double-clicking pay and reloading `/checkout` mid-flow leave exactly one row in `payments` for the order (`SELECT count(*) FROM payments WHERE order_id = …`).
- Frontend tests and the CI job pass.

## Implementation notes
- **Versions:** React 19, react-router 8, @stripe/react-stripe-js 8, TanStack Query 5, Vite 8, Vitest 5, MSW 3 (its unhandled-request option is `onUnhandledFrame`), TypeScript 6, Node 24 (Dockerfile and CI).
- **`payment_status` is `unpaid`/`paid` only**, not the PaymentIntent status, so the order page cannot see `requires_payment_method`. "Payment didn't go through" is shown only when Stripe's `redirect_status=failed` is in the URL. After the 60s timeout the page shows "still processing" with Refresh and a link back to checkout. Card declines never reach this page: they stay on `/checkout` with Stripe's message.
- **409s are told apart by `detail` text** (`src/api/payments.ts`, `classifyConflict`), because every problem has `type: about:blank`. If the backend messages change, update that function. A typed `type` URI per problem would be the better fix (a backend change, not done here).
- **The order and `/pay` run in one `useQuery`** keyed by the cart (`retry: false`, `gcTime: 0`). React Query shares one run, so StrictMode's double mount sends one POST of each. The client secret lives only in that query's memory, never in storage. Retries happen inside `runCheckout` with the same keys; the "Try again" button reruns it with the same keys too.
- **The cart and the keys are cleared** by the order page when the order reaches a paid status and it is the order of the current attempt. So a decline, a redirect failure or a timeout keeps the cart, and going back to `/checkout` replays the same order and PaymentIntent.
- **Cart items keep `name`, `price_amount` and `currency`** for display (the checkout table and the cart preview). Only `product_id` and `quantity` are sent.
- **Compose:** `frontend` runs the Vite dev server (not a production build) with `VITE_API_URL=http://localhost:${BACKEND_PORT:-8081}`. The origin must stay `http://localhost:5173` to match `ALLOWED_ORIGIN`.
- **Payment-safety review fixes:**
  - The `POST /orders` body is sorted by product id (`orderItems`). Before this fix, a reordered cart had the same key but a different body, which gave a 422 and then a new order.
  - After `/pay`, the checkout reads the PaymentIntent with `stripe.retrievePaymentIntent`. If it is `processing`, `succeeded` or `requires_capture`, it goes to the order page instead of showing a Pay form, because a replayed `/pay` still returns a confirmed PI until the webhook lands.
  - A `cancelled` or `expired` order frees the attempt's keys but keeps the cart.
  - The order page removes `payment_intent` and `payment_intent_client_secret` from the URL after a redirect.
  - The attempt lives in `localStorage` (not `sessionStorage`), so tabs share it.
- **Checked by hand** (2026-12-07, Stripe test mode, stack in Compose): a replayed `POST /orders` returned the same order. Two concurrent `/pay` calls with the same key returned one `200` and one `409 still in progress` (which the UI retries with the same key). A client-side confirm with the publishable key and `pm_card_visa` succeeded, and the order turned `paid` within 1.5s via the webhook, with one `payments` row. The Payment Element itself (3DS challenge, decline card) still needs a run in a real browser.
