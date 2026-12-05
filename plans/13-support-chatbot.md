# 13 - Support Chatbot

Status: draft. Built after 12.

## Objective
A chat panel in the React app where a customer asks about products and their own orders ("is my order paid?", "what does product X cost?"). The answers come from our database and Stripe through the read-only functions from feature 12. The bot can explain things; it cannot change anything.

## Flow
```
React chat panel -> POST /chat (Go API) -> Claude API (tool use)
                                           -> tools = internal/support read functions
                                           <- tool results (allow-listed fields)
                 <- answer (streamed)
```
The API calls `internal/support` directly as tools; the MCP server from 12 is for using the same tools from Claude Desktop/Code. Revisit if keeping one tool definition in two places becomes a problem.

## Rules
- Everything from 12 applies: read-only credentials, our state over Stripe's, allow-listed output.
- **Customer from the session only.** `POST /chat` takes the message, not a customer ID. The handler sets the scope before any tool runs. The static `customer_id` stands in until auth exists; this feature is where its absence matters most.
- **No actions.** For a refund or cancellation the bot points to the right page or support contact. No write tools, even "confirmed" ones.
- **No made-up facts.** Prices, totals and statuses come only from tool results. The system prompt says to answer "I don't know" otherwise.
- **Treat input as untrusted.** User messages and product text can try to steer the model; scoping and read-only credentials are what make that safe, not the prompt.
- `POST /chat` follows the API rules: Idempotency-Key, RFC 7807 errors, rate limit per customer, cap on tool calls per turn and on tokens.
- Log tool names, latencies and token counts; never log full messages that could contain personal data, and never the API key.
- `ANTHROPIC_API_KEY` via `.env` only, added to `.env.example` as a placeholder.

## Steps
1. Pick the model and estimate cost per conversation (use the `claude-api` skill; do not decide from memory).
2. `internal/chat`: conversation loop with tool use over `internal/support`, limits, system prompt.
3. `POST /chat` handler in `internal/http/chat.go`, streaming the answer.
4. Tests: a fake model client that returns scripted tool calls, so the loop, scoping and limits are tested without the real API.
5. Frontend: chat panel component, streaming display, error states.

## Done when
- Asking "is my last order paid?" returns our status, and says "processing" when Stripe and our webhook disagree.
- A prompt asking for another customer's order gets nothing about it (test with the fake client issuing that tool call).
- A prompt asking the bot to refund gets a pointer, and no write happens.
- Limits stop a runaway tool loop (test).

## Open questions
- Conversation history: kept in the browser only, or stored? (Storing means a table and a retention rule.)
- Anonymous visitors: product questions only, or no chat until there is a customer?
