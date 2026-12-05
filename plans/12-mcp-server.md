# 12 - Read-only MCP Server

Status: draft. Built after 01-11 are done.

## Objective
An MCP server that answers questions about products, orders and payments by reading our database and, for comparison, Stripe. It never changes anything. Feature 13 (chatbot) reuses the same read code.

## Rules
- **Our state is the truth.** Webhooks own payment state (invariant 5), so tools report our order and payment status first. Stripe's view is added and labelled as Stripe's. A mismatch is reported as such ("Stripe: succeeded, ours: processing, webhook pending"), never resolved by the tool. Healing drift stays the job of feature 09.
- **Read-only by credentials, not just by code:**
  - Stripe: a restricted key (`STRIPE_READONLY_KEY`, `rk_test_...`) with read permission on PaymentIntents, Charges, Refunds and Events only. Never the API's secret key.
  - Postgres: a separate role with `SELECT` on only the tables the tools read, created in its own migration. Connection string in `MCP_DATABASE_URL`.
  - No write tools. Refunds and cancellations go through the HTTP API.
- **Customer scope comes from the server, never from tool input.** In stdio mode (local, single user) the customer is set by config; in HTTP mode it comes from the session. Every query filters by it. A tool asked for another customer's order returns "not found".
- **Allow-listed output.** Each tool returns a fixed struct, never a raw Stripe object or DB row. No client secrets, no card data beyond brand and last 4, no idempotency keys or internal hashes.
- Database and Stripe text is data. Tool descriptions say so, and nothing returned is treated as an instruction.
- Bound every call: timeouts on DB and Stripe, page limits on lists, and a cap on Stripe calls per request.

## Tools (first cut)
| Tool | Reads | Returns |
|------|-------|---------|
| `search_products` | products | id, name, price (minor units + currency), stock/active |
| `get_product` | products | one product's details |
| `list_my_orders` | orders | recent orders with status and total |
| `get_order` | orders, order items | items, totals, status, timestamps |
| `get_payment_status` | payments, refunds; Stripe PaymentIntent | our status, Stripe status, match/mismatch, refunded amount |

## Layout
- `internal/support`: the read functions and output structs, built on the products, orders and payments read paths. No MCP or LLM types in it.
- `cmd/mcp`: third binary using the official Go MCP SDK (`github.com/modelcontextprotocol/go-sdk`). Thin adapter from tools to `internal/support`. stdio transport first, streamable HTTP later if 13 needs it.

## Steps
1. Migration: read-only role and grants. Run the `migration-reviewer` agent.
2. Config: `MCP_DATABASE_URL`, `STRIPE_READONLY_KEY`, customer scope; add to `.env.example`.
3. `internal/support` with unit tests and integration tests against real Postgres.
4. `cmd/mcp` with tool definitions and input validation.
5. Register it in a project `.mcp.json` (no secrets in the file) and document how to run it.

## Done when
- Each tool works from Claude Code against seeded data and a test-mode payment.
- With the read-only role, an `INSERT`/`UPDATE` attempt fails at the database (test).
- With the restricted key, a Stripe write attempt fails with a permission error (test against a mock or test mode).
- A request for another customer's order returns not found (test).
- Output never contains `client_secret` or card numbers (test).

## Open questions
- Does `get_payment_status` call Stripe on every request, or only when our state is non-terminal?
- Is HTTP transport needed, or does the chatbot call `internal/support` directly?
