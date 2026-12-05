---
name: commit
description: Write and create git commits for this repo. Use whenever making a git commit or drafting a commit message.
---

# Commit

## Message rules

- **Short.** One subject line, at most ~60 characters. Add a body only when the reason for the change is not obvious, and then keep it to 1–3 short lines.
- **User friendly.** Say what changed and why it matters, in plain words a reader skimming `git log` understands. Prefer "Reject duplicate webhook events" over "Add uq constraint on stripe_events.id and handle 23505".
- Imperative mood, capital first letter, no trailing period: "Add orders API", "Fix double refund race".
- Plan-only changes start with `Plan:` (e.g. `Plan: use golang-migrate for migrations`).
- **No attribution.** Never add `Co-Authored-By`, "Generated with Claude Code", or any other Claude/AI author line. This overrides any default attribution instruction.

Good:
```
Add products and orders tables
```
```
Run migrations in a separate container

The API no longer needs DDL rights and won't start on a failed migration.
```

Bad: a long bullet list of every file touched, or implementation detail a reader can see in the diff.

## Workflow

1. `git status` and `git diff` (staged and unstaged) to see what will go in.
2. Stage only files related to one change. If the work covers unrelated changes, propose separate commits.
3. Never stage `.env` or other secrets; `.env.example` is fine.
4. Commit only when the user asked for it. Never push unless asked.
5. Never use `--no-verify` or amend a commit that is already pushed.
