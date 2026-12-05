# 11 - React Frontend

## Objective
A separate React project in `frontend/` that drives the payment flow against the Go API. It holds no secrets and no business rules.

## Stack
Vite + React + TypeScript, `react-router`, `@stripe/stripe-js`, `@stripe/react-stripe-js`, `@tanstack/react-query` for fetching and polling.

## Pages
1. `/` product list (`GET /products`), add to cart (client state only).
2. `/checkout` creates the order (`POST /orders`), then calls `POST /orders/{id}/pay` and renders `<Elements>` with the `client_secret` and `<PaymentElement>`.
3. `/orders/:id` is the `return_url` target. It polls `GET /orders/{id}` every 1-2s until status is `paid`/`cancelled`/failed, or until a timeout with a "still processing" message. Webhook delay is normal and the UI must tolerate it.

## Rules
- Generate one `Idempotency-Key` (UUID) per user intent (per checkout attempt) and reuse it on retries; create a new one only when the cart changes.
- Disable submit while a request is in flight.
- Never send prices or totals as trusted input; show server-returned values.
- Config via `VITE_API_URL`; the publishable key comes from the API response.
- Show Stripe's `error.message` for declines; show order status from the backend as the truth.

## Steps
1. `npm create vite@latest frontend -- --template react-ts`.
2. API client module with typed responses and error mapping (RFC 7807 JSON).
3. Pages and routing, checkout form, polling hook.
4. `frontend/Dockerfile` and compose service (add `frontend` to `docker-compose.yml`, Vite on 5173); Vite proxy or CORS to the backend.
5. Add Vitest + Testing Library for the polling hook and checkout states.

## Done when
From the browser, a test card completes payment, the order page flips to paid after the webhook, and double-clicking pay creates one payment.
