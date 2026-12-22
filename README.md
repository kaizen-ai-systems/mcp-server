# Kaizen MCP Server

Model Context Protocol (MCP) server for Kaizen APIs over stdio.

## Examples

The [tenant-only guide](examples/tenant-only-mcp/README.md) covers owner and tenant modes.
Start with the [Claude Desktop](examples/tenant-only-mcp/claude_desktop_config.json)
or [Cursor](examples/tenant-only-mcp/cursor_mcp.json) config, run the
[offline smoke test](examples/tenant-only-mcp/smoke_tenant_mcp.py), or
[mint a token and launch the server](examples/tenant-only-mcp/run-tenant-mcp.sh)
on a trusted backend. The server and examples use the [MIT license](LICENSE).

## Available tools

An owner API key exposes the following catalog. A tenant token selects [tenant-only MCP](#tenant-scoping).

- `akuma.query`
- `akuma.query_interactive`
- `akuma.explain`
- `akuma.schema`
- `enzan.summary`
- `enzan.costs_by_model`
- `enzan.optimize`
- `enzan.routing`
- `enzan.set_routing` (requires a Pro or Enterprise plan; for Builder accounts the API returns HTTP 403 and the tool result has `isError: true` with the API body `{error, code: "plan_upgrade_required"}` in `structuredContent`. `enzan.routing` stays readable on every plan, but stored routing is ignored at query time on Builder.)
- `enzan.routing_savings`
- `enzan.alerts`
- `enzan.create_alert`
- `enzan.update_alert`
- `enzan.delete_alert`
- `enzan.alert_events`
- `enzan.alert_deliveries`
- `enzan.alert_endpoints`
- `enzan.create_alert_endpoint`
- `enzan.update_alert_endpoint`
- `enzan.delete_alert_endpoint`
- `enzan.chat`
- `enzan.pricing_models`
- `enzan.set_model_pricing`
- `enzan.pricing_gpus`
- `enzan.pricing_search`
- `enzan.set_gpu_pricing`
- `enzan.pricing_refresh_trigger`
- `enzan.pricing_refresh_log`
- `enzan.pricing_providers`
- `enzan.pricing_offers_upsert`
- `enzan.burn`
- `sozo.generate`
- `sozo.schemas`

`enzan.summary` and `enzan.burn` scope GPU fleet data to the authenticated user for database-backed API keys, or the key itself for in-memory API keys. Holders of the same in-memory key, including the demo key, share a fleet. Fleet GPU usage ingestion is currently unavailable, so GPU summary rows are empty and GPU totals are zero; database-backed API cost reporting is unchanged.

`akuma.query_interactive` returns HTTP 200 interactive envelopes as structured tool content. The known statuses are `completed`, `needs_clarification`, `rejected`, and `abstained`; future statuses pass through as semantic tool errors with the full envelope mirrored into `structuredContent`. `rejected` envelopes must include a non-empty `result.error`, `completed` envelopes must not carry `result.error`, `rejected` and `abstained` envelopes must not carry a non-empty `confirmedSemantics`, and `abstained` envelopes must not carry a `clarification` or `provenance` member (even `null`) or any `result` other than an absent or `null` one or exactly the oversized-replay placeholder (only the keys `sql`, which must be `""`, and `warnings`, a non-empty array of non-blank strings). Typed non-2xx Akuma bodies are also MCP tool errors with decoded `structuredContent` so clients can inspect fields such as `sql`, `warnings`, and `tables`.

Both query tools accept `guardrails.allowTables` in every mode. A nonempty list
requires every physical name in generated SQL to match an entry, including comma
joins, subqueries and CTE bodies. An empty or omitted list disables this check
except on sample sources. Orders Sample always limits queries to `public.orders`
and `public.order_statuses`. A nonempty list can only narrow that set. API
extraction supports the `postgres`/`mysql` SELECT subset only; other dialects,
invalid/unclassified SQL, multiple statements, SQL over 128 KiB, Postgres locking
clauses, and MySQL backslashes or version comments (`/*!`) are rejected with the
existing SQL-validation HTTP 400 error. Ordinary CTE aliases are excluded;
forward references to later recursive CTE siblings are conservatively treated
as physical references and may be rejected.

MySQL allowlist extraction conservatively rejects any backtick-quoted identifier
named `dual` (case-insensitive), including columns, aliases, CTE names and
qualified names. Implicit `SELECT 1` and unquoted dummy `FROM DUAL` remain
supported; qualified unquoted `app.dual` is a physical reference. String literals
and ordinary comments containing that spelling do not independently trigger this
refusal.

Entries are not trimmed and must match canonical spelling and qualification:
`allowed` differs from `public.allowed`. Postgres entries without double quotes
are lowercased; any entry containing double quotes is entirely byte-exact
(`"MixedCase"`, `public."Order"`). MySQL entries are case-sensitive: use
``App.`Order` `` for SQL `` `App`.`Order` ``. Redundant quoting does not match:
`"orders"` and MySQL `` `orders` `` entries differ from canonical `orders`.
This checks statement names, not privileges, tables behind views/functions, or
runtime search-path resolution. See the [API documentation](https://www.kaizenaisystems.com/docs) for the full spelling policy.

`completed` envelopes that carry executed SQL also include a `provenance` object: structured, server-derived facts about how the answer was produced — `provenanceFidelity` (`full` when parser-backed extraction succeeded for `postgres`/`mysql`, else `limited`), plus `tables`, `joins`, `filters`, `projections`, `aggregations`, and enumerated `warnings` (categories such as `parser_extraction_failed`). Hosts must not present `limited` provenance as equivalent to `full`.

`needs_clarification` envelopes carry a `clarification` object instead of `result`. Each clarification includes a server-issued `clarificationToken`, a short `question`, an `expiresAt` timestamp, and a list of `options` (each with `id`, `label`, and optional `description`). This is a normal follow-up result without `isError`: the full envelope appears in both text and `structuredContent` so the host LLM can present the choices and obtain the user's selection.

When confirmed decodes (lookup tables or inline dictionaries, default-off) were enabled as the query executed, `completed`, `rejected`, and `abstained` envelopes carry `confirmedSemantics` and `driftedSemantics` arrays, possibly empty. Both are value-free: `confirmedSemantics` lists owner-confirmed decodes the final executed SQL was proven to apply (non-empty only on `completed`), and `driftedSemantics` lists confirmed decodes that were not used, each with a fixed `reason`. `abstained` is a normal result without `isError`: the server could not prove a required meaning or tenant scope, so the envelope has no `result`, `clarification`, or `provenance`, and the host must present no answer. The one exception is the oversized-replay placeholder: a clarification replay whose persisted `abstained` envelope exceeded the replay cap returns `{"status":"abstained","result":{"sql":"","warnings":["..."]}}` (empty `sql`, a truncation warning, no answer data, and neither array), which is also a normal result without `isError`. The full envelope appears in both text and `structuredContent`. A `confirmedSemantics` entry must carry all nine fields (`id`, `version` of at least 1, `sourceSchema`, `sourceTable`, `sourceColumn`, `proofKind`, `confirmedBy`, `confirmedAt`, `promotionRecordDigest`), and a `driftedSemantics` entry a non-empty `reason` plus, when present, a non-empty `id`, a `version` of at least 1, and a complete `target`; anything else is a tool error. Arrays follow the flag state when the query executed: a clarification replay returns the persisted envelope even if the flag has since changed. Inline CASE proofs use `proven_inline_case` or `proven_inline_case_and_literal`. Managing confirmed decodes (check, confirm, revoke, list) is HTTP-only; there are no MCP tools for it.

To consume a clarification, call `akuma.query_interactive` again with `clarificationToken`, `optionId`, and `idempotencyKey` arguments (no `dialect`/`prompt` needed; the token identifies the pending clarification). The MCP forwards `idempotencyKey` to the API as the `Idempotency-Key` header. Same token + same `optionId` + same `idempotencyKey` replays the persisted result; a different `idempotencyKey`, or a different `optionId` with the same key, is rejected (409). A change to the source schema after issuance is rejected with 409 and the user must restart the query flow. Unconsumed tokens expire at their `expiresAt` timestamp (410); after a consume, the result is retained for replay for 24 hours, after which replays return 404.

The `akuma.query` tool remains supported for existing clients with its flat success response and text-only MCP error surface. Use `akuma.query_interactive` for new MCP integrations that need interactive statuses, the clarification flow, or typed non-2xx Akuma error bodies in `structuredContent`.

Non-JSON HTTP error bodies report the HTTP status without including the raw body. Where a tool preserves typed error bodies, a non-JSON or null body becomes an empty `structuredContent` object.

## Tenant scoping

On your backend, use a database-backed owner API key with tenant scoping
enabled. For a connected source with one schema per tenant, configure the
policy once. Mint a token for the authenticated organization's schema.

```http
PUT /v1/akuma/sources/{id}/tenant-policy
Authorization: Bearer YOUR_OWNER_API_KEY
Content-Type: application/json

{"mode":"schema_per_tenant","tenantSchemaPrefix":"org_"}

POST /v1/akuma/sources/{id}/tenant-tokens
Authorization: Bearer YOUR_OWNER_API_KEY
Content-Type: application/json

{"tenantSchema":"org_a","ttlSeconds":3600}
```

Set the embedded server's `KAIZEN_API_KEY` to the returned `kzt_v1.` token.
Keep the owner key on the backend. Tenant-only MCP lists and accepts only
`akuma.query_interactive`. The token binds the source and tenant. Omit
`sourceId`, `guardrails` and `maxRows`. A call that supplies one is refused
with JSON-RPC error `-32602`.

```json
{"name":"akuma.query_interactive","arguments":{"dialect":"postgres","prompt":"How many orders did we receive this week?","mode":"sql-and-results"}}
```

Every tenant call must name its `dialect`, `postgres` or `mysql`, even a
clarification consume. Any other value is refused before a request is sent.

Tenant-only MCP returns a completed answer only with a verified, value-free
`tenantScope` receipt from the checker for the requested dialect:
`sql_parser_mysql` for `mysql`, otherwise a PostgreSQL checker. Without one, the
tool returns an error and no answer.
It removes `confirmedBy`, `confirmedAt` and `promotionRecordDigest` from
`confirmedSemantics`. A `rejected` result returns only its status, without SQL
or error text. An unrecognized status returns `unsupported`, and a failed
request returns no upstream detail. If the result is `abstained` with
`code: tenant_scope_unproven`, present no answer.

### Run Kai behind your VPC

To keep a PostgreSQL, MySQL or MariaDB database private, register it as a manual
source. Run `kai schema export` inside your VPC with `--dialect postgres`,
`--dialect mysql` or `--dialect mariadb`, then set the tenant policy. Neither
Kaizen nor this server connects to the database, so send `"mode":"sql-only"` or
`"explain"`. Use `"dialect":"mysql"` for both MySQL and MariaDB.

```json
{"name":"akuma.query_interactive","arguments":{"dialect":"mysql","prompt":"How many orders did we receive this week?","mode":"sql-only"}}
```

To run the SQL inside your network, use an SDK's verified runner:
`executeVerified` in TypeScript, `execute_verified` in Python or
`ExecuteVerified` in Go. Each runner requires the complete verified interactive
response, including its `tenantScope` receipt, not the SQL alone. See the SDK
examples for [TypeScript](https://github.com/kaizen-ai-systems/sdk-typescript#run-kai-behind-your-vpc),
[Python](https://github.com/kaizen-ai-systems/sdk-python#run-kai-behind-your-vpc)
and [Go](https://github.com/kaizen-ai-systems/sdk-go#run-kai-behind-your-vpc).

## Unanswered questions

Owners can review recurring refusals for any source they own through
`GET /v1/akuma/sources/{id}/unanswered-questions?window=7d&scope=scoped`.
Groups containing tenant events have `samplePrompt: null`. These owner
operations are available only over HTTP.

## Required environment variables

```bash
export KAIZEN_API_BASE_URL=https://api.kaizenaisystems.com
export KAIZEN_API_KEY=your-platform-key
```

## Run from the repository root

```bash
go run .
```

## Install (public repo)

```bash
go install github.com/kaizen-ai-systems/mcp-server@latest
```

Then run:

```bash
mcp-server
```

## Claude Desktop config

```json
{
  "mcpServers": {
    "kaizen": {
      "command": "mcp-server",
      "env": {
        "KAIZEN_API_BASE_URL": "https://api.kaizenaisystems.com",
        "KAIZEN_API_KEY": "your-platform-key"
      }
    }
  }
}
```

## Cursor config

```json
{
  "mcpServers": {
    "kaizen": {
      "command": "mcp-server",
      "env": {
        "KAIZEN_API_BASE_URL": "https://api.kaizenaisystems.com",
        "KAIZEN_API_KEY": "your-platform-key"
      }
    }
  }
}
```

## Local validation

```bash
go test ./...
```

## Protocol details

- Transport: stdio
- Framing: newline-delimited UTF-8 JSON-RPC messages; each response ends with LF.
- Input limit: 1 MiB (1,048,576 bytes) per message, excluding LF or CRLF. Blank lines are skipped. A final non-blank line at EOF is accepted without a terminator; a lone CR at EOF counts toward the limit.
- Oversized input receives one invalid-request error (`-32600`, `id: null`), then the session terminates without draining the line or processing later messages. The limit applies only to input.
- IDs: strings or exact integer numeric values, including decimal/exponent spellings such as `1.0` and `1e3`; IDs are echoed without numeric rounding. Numeric exponent magnitude must not exceed 1,048,576, checked before allocating the numeric value. Extreme values outside the standard numeric parser's supported range are also rejected.
- Protocol version: `2025-06-18`; initialization always returns this supported version.
