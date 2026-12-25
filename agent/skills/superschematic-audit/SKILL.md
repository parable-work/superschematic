---
name: superschematic-audit
description: Audit a superschematic project before a pull request. Finds check warnings, raw SQL and fetch calls that bypass generated code, unlimited public routes, unsafe retries, MCP tool sprawl and declarations nothing uses, then fixes them or says why they stay. Use before opening a pull request in a project with a superschematic.toml, when asked to review or audit its schemas, handlers or MCP server, or when check --strict or audit code fails.
---

# Auditing before a pull request

Work down the list. Fix what you find, and report what you left and why.

## 1. Run the tools

```sh
superschematic check --strict      # every warning fails
superschematic build-all schemas/services
superschematic audit code --strict # handlers, jobs and pages
superschematic queries verify schemas/services/<db>   # when a @query or its table changed
```

- Commit what the build changed. A generated file that differs fails CI.
- Fix a warning in the schema. Accept one only when it is wrong for this project, with the reason, in `accepted-warnings.json` at the schemas root.
- `audit code` takes `// superschematic-audit-ignore <rule>: <reason>` on the line above. A reason says why this code is right, not that it is hard to change.
- Do not add an acceptance or an ignore to make a run pass without telling the user which and why.

## 2. Read the routes

No command decides these. Look at each operation that the change adds or edits:

- [ ] Every `@publicRoute` has `@rateLimit`. It has no caller to hold to account.
- [ ] A `POST` that would do harm twice (a payment, a message, a row) has `@idempotent`.
- [ ] Every other operation has the permission it needs, and a table whose rows are not for everyone has `@audience` or `@tenantScoped`.
- [ ] `@linkAccess()` is only on operations that may answer whoever has a share link, and an `@audience` with `public` or `links` was meant to open rows to people outside.
- [ ] A list has `@paginated`.
- [ ] A row that people edit has `@optimistic`, and its view `_version`.
- [ ] A secret is an `@envVars` secret or `Encrypted<T>`, and no view shows it.

## 3. Read the MCP server

Skip this when no API has `outputs.api.mcp`.

- [ ] At most 25 visible tools. Each takes room in an agent's context on every turn, so hide what no task needs: `@mcp({ hidden: true, reason: "..." })`.
- [ ] Each visible tool has `@docs`: what it does, when to use it, and when not to, in plain sentences with no capitals for emphasis.
- [ ] A tool that writes asks first: `invocationPolicy: "ask"`, or `@mcp({ reads: "auto", writes: "ask" })` on the class.
- [ ] People sign in with OAuth 2.1 (`@userSessions({ oauth: ... })`), not a key they paste.

## 4. Look for what nothing uses

- [ ] No `Workflow` whose states no code or caller moves. `audit code` reports them.
- [ ] No table, queue, permission or `@envVars` field that nothing reads. Search for its name outside `schemas/dist`.
- [ ] No behavior taken "in case". Each adds columns, operations and MCP tools.

## 5. Look at the data

- [ ] `superschematic migrate plan schemas/services/<db> --from-ref origin/main` for a table that holds rows. Show the user each `destructive` or `data-dependent` hazard before you go on.

## Report

Say what you ran and what it printed, what you fixed, and each warning you left with its reason. Do not say the audit passed when a step was skipped.
