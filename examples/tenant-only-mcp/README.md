# Tenant-only MCP

## 1. Pick a starting point

Use an owner key only in a trusted personal client that should see the full tool catalog. For a customer session, use a short-lived `kzt_v1.` token. It binds one source and tenant and exposes only `akuma.query_interactive` and `akuma.verify_tenant_sql`. The second tool needs a token minted with `"allowSqlVerify":true` and an API that supports SQL verification. The hosted API does not support it yet, so the tool returns an error there.

## 2. Install

```sh
go install github.com/kaizen-ai-systems/mcp-server@latest
```

Make sure `mcp-server` is on your PATH. If your desktop app cannot find it, put the absolute path to the binary in its `command` field.

## 3. Set your key

For owner mode, use your dashboard key. For tenant mode, set a `column_scope` policy on your PostgreSQL source once from your backend. This example assumes every tenant table has a text `org_id` column.

```http
PUT /v1/akuma/sources/{id}/tenant-policy
Authorization: Bearer YOUR_OWNER_API_KEY
Content-Type: application/json

{"mode":"column_scope","tenantColumn":"org_id","tenantValueType":"text"}
```

Then mint a token for the organization from the authenticated session by sending `{"tenantValue":"org_a","ttlSeconds":300}` to `POST /v1/akuma/sources/{id}/tenant-tokens`. [The wrapper](run-tenant-mcp.sh) does this for you. See [tenant scoping](../../README.md#tenant-scoping) for the token rules. Hosted Kaizen requires an internet-reachable, read-only PostgreSQL connection such as Neon, Supabase or RDS. It rejects `localhost` and `127.0.0.1`.

## 4. Run an example

Merge [Claude Desktop's config](claude_desktop_config.json) into `claude_desktop_config.json` or [Cursor's config](cursor_mcp.json) into your personal `~/.cursor/mcp.json`. Replace the **entire** placeholder with the tenant token, including its prefix, or with the owner key for owner mode. Keep the file private and restart the client. Refresh expired tokens and restart before asking another question.

## 5. Read the output

In this directory, run `python3 smoke_tenant_mcp.py` for an offline check. It starts the binary with a demo token, verifies the two tenant tools and checks that `enzan.summary` returns JSON-RPC error `-32602`. With a real token, ask “How many orders?” Show an answer only for `completed`, and withhold answers on `abstained` or `rejected`. Ask the user to choose on `needs_clarification`. A tenant token gets one only when the call allows it with `"allowClarification":true` and the API supports tenant clarifications. The hosted API does not support them yet and answers without one. In tenant mode the server returns a completed answer only with a verified `tenantScope` receipt, and only the status for `rejected`.

## 6. Take the next step

For a trusted backend using the `column_scope` policy above, launch [the wrapper](run-tenant-mcp.sh) as the MCP subprocess. It needs Bash, curl and Python 3.

```sh
export KAIZEN_API_KEY='your-owner-key'
export KAIZEN_SOURCE_ID='your-source-uuid'
export KAIZEN_TENANT_VALUE='org_a'
./run-tenant-mcp.sh
```

The wrapper mints a five-minute token and replaces the owner key before starting the server. It accepts only a UUID source ID and an `https://` API URL, and keeps the owner key and tenant value out of command lines. It starts the server only with a well-formed `kzt_v1.` token minted for that source. To test against a local mock server over plain HTTP, set `KAIZEN_ALLOW_INSECURE_HTTP=true`.

The server waits for JSON-RPC on stdin. Start a new process for a fresh token. Keep the wrapper and owner credentials off customer devices. On 403 or 404, check ownership, tenant policy and feature availability.
