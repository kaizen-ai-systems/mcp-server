# Kaizen MCP Server

Model Context Protocol (MCP) server for Kaizen APIs over stdio.

## Available tools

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
joins, subqueries and CTE bodies. Empty or omitted disables this check. API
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

When confirmed lookup decodes (default-off) were enabled as the query executed, `completed`, `rejected`, and `abstained` envelopes carry `confirmedSemantics` and `driftedSemantics` arrays, possibly empty. Both are value-free: `confirmedSemantics` lists owner-confirmed decodes the final executed SQL was proven to apply (non-empty only on `completed`), and `driftedSemantics` lists confirmed decodes that were not used, each with a fixed `reason`. `abstained` is a normal result without `isError`: the answer depended on a confirmed meaning the server could not prove, so the envelope has no `result`, `clarification`, or `provenance`, and the host must present no answer. The one exception is the oversized-replay placeholder: a clarification replay whose persisted `abstained` envelope exceeded the replay cap returns `{"status":"abstained","result":{"sql":"","warnings":["..."]}}` (empty `sql`, a truncation warning, no answer data, and neither array), which is also a normal result without `isError`. The full envelope appears in both text and `structuredContent`. A `confirmedSemantics` entry must carry all nine fields (`id`, `version` of at least 1, `sourceSchema`, `sourceTable`, `sourceColumn`, `proofKind`, `confirmedBy`, `confirmedAt`, `promotionRecordDigest`), and a `driftedSemantics` entry a non-empty `reason` plus, when present, a non-empty `id`, a `version` of at least 1, and a complete `target`; anything else is a tool error. Arrays follow the flag state when the query executed: a clarification replay returns the persisted envelope even if the flag has since changed. Managing confirmed decodes (check, confirm, revoke, list) is HTTP-only; there are no MCP tools for it.

To consume a clarification, call `akuma.query_interactive` again with `clarificationToken`, `optionId`, and `idempotencyKey` arguments (no `dialect`/`prompt` needed; the token identifies the pending clarification). The MCP forwards `idempotencyKey` to the API as the `Idempotency-Key` header. Same token + same `optionId` + same `idempotencyKey` replays the persisted result; a different `idempotencyKey`, or a different `optionId` with the same key, is rejected (409). A change to the source schema after issuance is rejected with 409 and the user must restart the query flow. Unconsumed tokens expire at their `expiresAt` timestamp (410); after a consume, the result is retained for replay for 24 hours, after which replays return 404.

The `akuma.query` tool remains supported for existing clients with its flat success response and text-only MCP error surface. Use `akuma.query_interactive` for new MCP integrations that need interactive statuses, the clarification flow, or typed non-2xx Akuma error bodies in `structuredContent`.

Non-JSON HTTP error bodies report the HTTP status without including the raw body. Where a tool preserves typed error bodies, a non-JSON or null body becomes an empty `structuredContent` object.

## Required environment variables

```bash
export KAIZEN_API_BASE_URL=https://api.kaizenaisystems.com
export KAIZEN_API_KEY=your-platform-key
```

## Run (from source)

```bash
cd cmd/mcp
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
cd cmd/mcp
go test ./...
```

## Protocol details

- Transport: stdio
- Framing: newline-delimited UTF-8 JSON-RPC messages; each response ends with LF.
- Input limit: 1 MiB (1,048,576 bytes) per message, excluding LF or CRLF. Blank lines are skipped. A final non-blank line at EOF is accepted without a terminator; a lone CR at EOF counts toward the limit.
- Oversized input receives one invalid-request error (`-32600`, `id: null`), then the session terminates without draining the line or processing later messages. The limit applies only to input.
- IDs: strings or exact integer numeric values, including decimal/exponent spellings such as `1.0` and `1e3`; IDs are echoed without numeric rounding. Numeric exponent magnitude must not exceed 1,048,576, checked before allocating the numeric value. Extreme values outside the standard numeric parser's supported range are also rejected.
- Protocol version: `2025-06-18`; initialization always returns this supported version.
