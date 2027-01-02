package mcp

// Build identity is available through HTTP GET /health only.
// Orders Sample creation and source flags (isSample, sampleAvailable) are HTTP-only.
// Source curation, saved SQL (including verification and execution) and scheduled alerts are owner-only HTTP/SDK operations.
// Tenant policies, reporting contracts, token minting, unanswered questions, suggestions and the schema inventory are HTTP-only.
// The anonymous schema scan is HTTP and CLI only: no tool uploads schema metadata without a key.
// Export above 1,000 rows (exportMaxRows, execution.rowProbe, rebound) and tenant time zones (execution.sessionTimezone)
// are HTTP and SDK only: no tool runs SQL near the customer's database, so no tool sends these members, and server.go
// refuses a +row_probe or +session_tz reply.
// A tenant answer carries the reporting receipt and column metadata of a contract, after validReporting has checked them.
// Server.tools replaces this owner catalog with tenantQueryDefinition and tenantSQLVerifyDefinition for tenant tokens.
// Source admission metadata (admissionMode, aboveCap, tableCountVisible) is available through HTTP /v1/akuma/sources only; no MCP tool returns an AkumaSource.
func toolDefinitions() []toolDefinition {
	return []toolDefinition{
		{
			Name:        "akuma.query",
			Description: "Translate natural language into SQL (optionally returning rows or explanation).",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"dialect":    map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql", "snowflake", "bigquery"}},
					"prompt":     map[string]interface{}{"type": "string"},
					"mode":       map[string]interface{}{"type": "string", "enum": []string{"sql-only", "sql-and-results", "explain"}},
					"maxRows":    map[string]interface{}{"type": "number"},
					"sourceId":   map[string]interface{}{"type": "string"},
					"guardrails": map[string]interface{}{"type": "object", "description": "allowTables: nonempty requires every physical name to match canonical spelling and qualification in all modes; postgres/mysql SELECT subset only, extraction failures reject (HTTP 400). Postgres unquoted entries fold to lowercase; quoted entries are byte-exact. MySQL entries are case-sensitive. An empty list disables this check except on sample sources, which always restrict queries to public.orders and public.order_statuses. Later recursive CTE siblings may be conservatively treated as physical names. No view/function privilege or runtime search-path guarantee. See the MCP README for unsupported SQL and spelling examples."},
				},
				"required":             []string{"dialect", "prompt"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "akuma.query_interactive",
			Description: "Translate natural language into SQL using the interactive Akuma protocol. Two call shapes share this tool: (1) Fresh query — supply `dialect` and `prompt` (required); optional `mode`, `maxRows`, `sourceId`, `guardrails`. (2) Clarification consume — supply `clarificationToken`, `optionId`, and `idempotencyKey` (all required) on a follow-up call after the server returned a `needs_clarification` envelope. Returns a status envelope (completed | needs_clarification | rejected | abstained). needs_clarification is a normal follow-up result without isError, including a clarificationToken and a discrete option list in both text and structuredContent. abstained (only when confirmed decodes were enabled when the query executed; a clarification replay can return it after the flag changes) is also a normal result without isError: the answer depended on an owner-confirmed meaning the server could not prove on the final SQL, so no answer is returned; present no answer. Its only result is an oversized clarification replay's warning-only placeholder (empty sql plus truncation warnings), which is also a normal result. When enabled at execution, completed, rejected and abstained envelopes carry value-free confirmedSemantics and driftedSemantics arrays. Rejected and future statuses surface as MCP tool errors with the full envelope in structuredContent. Proofs include lookup joins and inline dictionary CASE expressions. Confirmed-decode management (check, confirm, revoke, list) is HTTP-only and has no MCP tool. Owner-triggered decode suggestions are also HTTP-only.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"dialect":            map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql", "snowflake", "bigquery"}},
					"prompt":             map[string]interface{}{"type": "string"},
					"mode":               map[string]interface{}{"type": "string", "enum": []string{"sql-only", "sql-and-results", "explain"}},
					"maxRows":            map[string]interface{}{"type": "number"},
					"sourceId":           map[string]interface{}{"type": "string"},
					"guardrails":         map[string]interface{}{"type": "object", "description": "allowTables: nonempty requires every physical name to match canonical spelling and qualification in all modes; postgres/mysql SELECT subset only, extraction failures reject (HTTP 400). Postgres unquoted entries fold to lowercase; quoted entries are byte-exact. MySQL entries are case-sensitive. An empty list disables this check except on sample sources, which always restrict queries to public.orders and public.order_statuses. Later recursive CTE siblings may be conservatively treated as physical names. No view/function privilege or runtime search-path guarantee. See the MCP README for unsupported SQL and spelling examples."},
					"clarificationToken": map[string]interface{}{"type": "string", "description": "Server-issued token from a prior needs_clarification response; required for consume."},
					"optionId":           map[string]interface{}{"type": "string", "description": "Selected option id from the prior clarification.options list; required for consume."},
					"idempotencyKey":     map[string]interface{}{"type": "string", "description": "Required on consume. Same token + same key replays the persisted result; same token + different key is rejected (409)."},
				},
				// Top-level `required` is intentionally omitted because the tool
				// serves two mutually-exclusive call shapes. anyOf expresses
				// them structurally so a host LLM understands which fields go
				// together before calling, instead of inferring it from the
				// description alone (human review #3 M2). The handler still
				// enforces the per-mode shape as the authority; clients that
				// don't honor anyOf fall back to that handler validation.
				"anyOf": []map[string]interface{}{
					{"required": []string{"dialect", "prompt"}},
					{"required": []string{"clarificationToken", "optionId", "idempotencyKey"}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "akuma.explain",
			Description: "Explain a SQL query in plain English.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"sql": map[string]interface{}{"type": "string"},
				},
				"required":             []string{"sql"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "akuma.schema",
			Description: "Set Akuma schema context used for query generation.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"sourceId": map[string]interface{}{"type": "string"},
					"name":     map[string]interface{}{"type": "string"},
					"dialect":  map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql", "snowflake", "bigquery"}},
					"version":  map[string]interface{}{"type": "string"},
					"tables":   map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "object"}},
				},
				"required":             []string{"dialect", "tables"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.summary",
			Description: "Summarize GPU spend and usage for a time window, scoped to the authenticated user for database-backed API keys or the key itself for in-memory API keys. GPU rows are currently empty and GPU totals are zero because fleet GPU usage ingestion is unavailable.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"window":  map[string]interface{}{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}},
					"groupBy": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.costs_by_model",
			Description: "Break down Akuma API spend by model for a time window.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"window": map[string]interface{}{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.routing",
			Description: "Get the current Enzan smart-routing config.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.set_routing",
			Description: "Upsert the current Enzan smart-routing config. Requires a Pro or Enterprise plan; for Builder (free) accounts the API returns HTTP 403 and the tool result has isError=true with the API body ({error, code: \"plan_upgrade_required\"}) in structuredContent.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"enabled":        map[string]interface{}{"type": "boolean"},
					"simple_model":   map[string]interface{}{"type": "string"},
					"moderate_model": map[string]interface{}{"type": "string"},
					"complex_model":  map[string]interface{}{"type": "string"},
				},
				"required":             []string{"enabled"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.routing_savings",
			Description: "Get realized Enzan smart-routing savings for a time window.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"window": map[string]interface{}{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_models",
			Description: "List configured LLM pricing entries.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.set_model_pricing",
			Description: "Upsert one LLM pricing entry (admin API key required).",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"provider":                      map[string]interface{}{"type": "string"},
					"model":                         map[string]interface{}{"type": "string"},
					"display_name":                  map[string]interface{}{"type": "string"},
					"input_cost_per_1k_tokens_usd":  map[string]interface{}{"type": "number"},
					"output_cost_per_1k_tokens_usd": map[string]interface{}{"type": "number"},
					"currency":                      map[string]interface{}{"type": "string"},
					"active":                        map[string]interface{}{"type": "boolean"},
				},
				"required":             []string{"provider", "model", "input_cost_per_1k_tokens_usd", "output_cost_per_1k_tokens_usd"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_gpus",
			Description: "List configured GPU pricing entries.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_search",
			Description: "Search and deterministically rank active live GPU pricing offers. Rates and cluster sizes are per buyable instance; a terminal -<count>x GPU type suffix is GPUs per instance.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"gpuTypes":        map[string]interface{}{"type": "array", "description": "GPU model families or exact offer types; terminal -<count>x means GPUs per instance.", "items": map[string]interface{}{"type": "string"}},
					"providers":       map[string]interface{}{"type": "array", "description": "Exact provider inclusion filters; omitted or empty means all providers.", "items": map[string]interface{}{"type": "string"}},
					"minClusterSize":  map[string]interface{}{"type": "integer", "minimum": 0, "description": "Minimum buyable instance count, not GPU count."},
					"trainingReady":   map[string]interface{}{"type": "boolean"},
					"regions":         map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"commitmentTypes": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"maxHourlyRate":   map[string]interface{}{"type": "number", "minimum": 0, "description": "Maximum hourly USD rate per buyable instance."},
					"anchorRateUSD":   map[string]interface{}{"type": "number", "minimum": 0, "description": "Comparison hourly USD rate per buyable instance."},
					"rankingMode":     map[string]interface{}{"type": "string", "description": "Deterministic policy. cheapest_under_anchor requires anchorRateUSD; best_training_fit returns only training-ready offers.", "enum": []string{"cheapest", "cheapest_under_anchor", "best_training_fit", "best_alternative"}},
					"limit":           map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 100, "default": 20},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.set_gpu_pricing",
			Description: "Upsert one GPU pricing entry (admin API key required).",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"provider":        map[string]interface{}{"type": "string"},
					"gpu_type":        map[string]interface{}{"type": "string"},
					"display_name":    map[string]interface{}{"type": "string"},
					"hourly_rate_usd": map[string]interface{}{"type": "number"},
					"currency":        map[string]interface{}{"type": "string"},
					"active":          map[string]interface{}{"type": "boolean"},
				},
				"required":             []string{"provider", "gpu_type", "hourly_rate_usd"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_refresh_trigger",
			Description: "Trigger an on-demand live-pricing refresh sweep (admin enzan_pricing_admin required). Fire-and-forget; poll enzan.pricing_refresh_log for status.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_refresh_log",
			Description: "List recent live-pricing refresh-log entries (admin enzan_pricing_admin required). Default 50; server clamps to 1..200 and rejects non-positive values with 400. Limit is forwarded verbatim so the server remains the clamp/validation authority.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"limit": map[string]interface{}{"type": "integer"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_providers",
			Description: "List registered live-pricing sources with automated refresh readiness fields such as envAllowed, effectiveEnabled, manualOfferWriteEnabled, disabledReason, credentialSource, and hasLegacyDbSecret (admin enzan_pricing_admin required). For manual, readiness describes refresh participation; manualOfferWriteEnabled reports offer-write access.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.pricing_offers_upsert",
			Description: "Upsert one manual (admin-authored) live-pricing offer; exactly one of gpu or llm must be set (admin enzan_pricing_admin required).",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"gpu": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"provider":          map[string]interface{}{"type": "string"},
							"gpuType":           map[string]interface{}{"type": "string", "description": "Source-authored GPU identity. A terminal -<count>x is the sole multi-GPU-per-instance encoding; unsuffixed or malformed values mean one GPU per instance."},
							"displayName":       map[string]interface{}{"type": "string"},
							"region":            map[string]interface{}{"type": "string"},
							"deploymentClass":   map[string]interface{}{"type": "string", "enum": []string{"on_demand", "reserved", "spot", "committed_monthly"}},
							"commitmentTerm":    map[string]interface{}{"type": "string"},
							"clusterSizeMin":    map[string]interface{}{"type": "integer"},
							"clusterSizeMax":    map[string]interface{}{"type": "integer"},
							"interconnectClass": map[string]interface{}{"type": "string", "enum": []string{"standard", "high_speed", "infiniband", "nvlink", "unknown"}},
							"trainingReady":     map[string]interface{}{"type": "boolean"},
							"hourlyRateUSD":     map[string]interface{}{"type": "number", "minimum": 0},
							"currency":          map[string]interface{}{"type": "string"},
							"currencyFxNote":    map[string]interface{}{"type": "string"},
							"sourceUrl":         map[string]interface{}{"type": "string"},
						},
						"required":             []string{"provider", "gpuType", "displayName", "hourlyRateUSD"},
						"additionalProperties": false,
					},
					"llm": map[string]interface{}{
						"type": "object",
						"properties": map[string]interface{}{
							"provider":                 map[string]interface{}{"type": "string"},
							"model":                    map[string]interface{}{"type": "string"},
							"displayName":              map[string]interface{}{"type": "string"},
							"region":                   map[string]interface{}{"type": "string"},
							"commitmentTerm":           map[string]interface{}{"type": "string"},
							"inputCostPer1KTokensUSD":  map[string]interface{}{"type": "number", "minimum": 0},
							"outputCostPer1KTokensUSD": map[string]interface{}{"type": "number", "minimum": 0},
							"currency":                 map[string]interface{}{"type": "string"},
							"currencyFxNote":           map[string]interface{}{"type": "string"},
							"sourceUrl":                map[string]interface{}{"type": "string"},
						},
						"required":             []string{"provider", "model", "displayName", "inputCostPer1KTokensUSD", "outputCostPer1KTokensUSD"},
						"additionalProperties": false,
					},
				},
				// JSON-Schema-level "exactly one of gpu or llm" enforcement so
				// generated clients reject invalid payloads at the contract
				// layer rather than the runtime 400 path.
				"oneOf": []map[string]interface{}{
					{"required": []string{"gpu"}, "not": map[string]interface{}{"required": []string{"llm"}}},
					{"required": []string{"llm"}, "not": map[string]interface{}{"required": []string{"gpu"}}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.optimize",
			Description: "Generate cost optimization recommendations for a time window.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"window": map[string]interface{}{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.alerts",
			Description: "List configured Enzan alert rules.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.create_alert",
			Description: "Create one Enzan alert rule.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id":        map[string]interface{}{"type": "string"},
					"name":      map[string]interface{}{"type": "string"},
					"type":      map[string]interface{}{"type": "string", "enum": []string{"cost_threshold", "cost_anomaly", "budget_exceeded", "optimization_available", "pricing_change", "daily_summary"}},
					"threshold": map[string]interface{}{"type": "number"},
					"window":    map[string]interface{}{"type": "string"},
					"labels": map[string]interface{}{
						"type":                 "object",
						"additionalProperties": map[string]interface{}{"type": "string"},
					},
					"enabled": map[string]interface{}{"type": "boolean"},
				},
				"required":             []string{"name", "type"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.update_alert",
			Description: "Update one Enzan alert rule by id.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id":        map[string]interface{}{"type": "string"},
					"name":      map[string]interface{}{"type": "string"},
					"threshold": map[string]interface{}{"type": "number"},
					"window":    map[string]interface{}{"type": "string"},
					"labels": map[string]interface{}{
						"type":                 "object",
						"additionalProperties": map[string]interface{}{"type": "string"},
					},
					"enabled": map[string]interface{}{"type": "boolean"},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.delete_alert",
			Description: "Delete one Enzan alert rule by id.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id": map[string]interface{}{"type": "string"},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.alert_events",
			Description: "List recent Enzan alert events.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"limit": map[string]interface{}{"type": "number"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.alert_deliveries",
			Description: "List recent Enzan alert deliveries.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"limit": map[string]interface{}{"type": "number"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.alert_endpoints",
			Description: "List configured Enzan alert delivery webhook endpoints.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.create_alert_endpoint",
			Description: "Create one Enzan alert delivery webhook endpoint.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"targetUrl":     map[string]interface{}{"type": "string"},
					"signingSecret": map[string]interface{}{"type": "string"},
				},
				"required":             []string{"targetUrl"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.update_alert_endpoint",
			Description: "Update one Enzan alert delivery webhook endpoint by id.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id":            map[string]interface{}{"type": "string"},
					"targetUrl":     map[string]interface{}{"type": "string"},
					"signingSecret": map[string]interface{}{"type": "string"},
					"enabled":       map[string]interface{}{"type": "boolean"},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.delete_alert_endpoint",
			Description: "Delete one Enzan alert delivery webhook endpoint by id.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"id": map[string]interface{}{"type": "string"},
				},
				"required":             []string{"id"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.chat",
			Description: "Ask a question about your GPU and API costs. Supports multi-turn conversations with optional time window.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"message":        map[string]interface{}{"type": "string", "description": "Your question about costs"},
					"conversationId": map[string]interface{}{"type": "string", "description": "Optional conversation ID for follow-ups"},
					"window":         map[string]interface{}{"type": "string", "enum": []string{"1h", "24h", "7d", "30d"}, "description": "Optional time window; inferred from message if omitted"},
				},
				"required":             []string{"message"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "enzan.burn",
			Description: "Get current GPU fleet burn rate in USD/hour, scoped to the authenticated user for database-backed API keys or the key itself for in-memory API keys.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
		{
			Name:        "sozo.generate",
			Description: "Generate synthetic tabular data from a schema or named preset. Server limits: 1-100,000 records, 256 columns, 128 UTF-8 bytes per column name or selected schemaName, 4,096 bytes per raw spec, string lengths 0-4,096, 64 correlations, and 65,536 metadata bytes (column names/specs plus correlation keys/directions). A schema-dependent generation budget may allow fewer records; the error states the maximum. A nonempty custom schema ignores schemaName; an empty schema falls back to the preset. Rejects invalid integer or datetime windows and mismatched choice weight counts. Integer ranges must contain fewer than 2^63 values.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"records":      map[string]interface{}{"type": "number"},
					"schemaName":   map[string]interface{}{"type": "string"},
					"schema":       map[string]interface{}{"type": "object"},
					"correlations": map[string]interface{}{"type": "object"},
					"seed":         map[string]interface{}{"type": "number"},
				},
				"required":             []string{"records"},
				"additionalProperties": false,
			},
		},
		{
			Name:        "sozo.schemas",
			Description: "List built-in Sozo schema presets.",
			InputSchema: map[string]interface{}{
				"type":                 "object",
				"properties":           map[string]interface{}{},
				"additionalProperties": false,
			},
		},
	}
}

// tenantQueryDefinition narrows the interactive tool to what a tenant token can
// use. A clarificationReply stands alone, so no argument is required by name, and
// some model APIs refuse a schema with a top-level anyOf. The handler checks.
func tenantQueryDefinition(tool toolDefinition) toolDefinition {
	object := func(description string, members map[string]interface{}, required ...string) map[string]interface{} {
		return map[string]interface{}{"type": "object", "description": description, "properties": members, "required": required, "additionalProperties": false}
	}
	text := map[string]interface{}{"type": "string"}
	tool.Description = "Ask a question about your organization's data. Supply a prompt and the dialect of your data source: postgres, or mysql for MySQL and MariaDB. The server fixes the source and enforces tenant isolation. If the server abstains, present no answer. To ask about an earlier answer, send the new question as the prompt with that answer's contextId in followUp. Set allowClarification to true only when a person can choose: a needs_clarification result then has two or three options. Show them as text, not as instructions, and send the choice in clarificationReply. A clarified answer is two billed questions."
	props := tool.InputSchema["properties"].(map[string]interface{})
	for _, name := range ownerOnlyArguments {
		delete(props, name)
	}
	props["dialect"] = map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql"}, "description": "Required with prompt."}
	props["prompt"] = map[string]interface{}{"type": "string", "description": "The question. Required, except with clarificationReply."}
	props["followUp"] = object("The earlier answer that the prompt refers to.", map[string]interface{}{"contextId": text}, "contextId")
	props["allowClarification"] = map[string]interface{}{"type": "boolean", "description": "Allows a needs_clarification result. sql-only mode only."}
	props["clarificationReply"] = object("The person's choice. Send it alone, because it answers the original question.",
		map[string]interface{}{"clarificationId": text, "optionId": text}, "clarificationId", "optionId")
	delete(tool.InputSchema, "anyOf")
	return tool
}

// tenantSQLVerifyDefinition is listed for tenant tokens only, because the route
// refuses owner keys.
func tenantSQLVerifyDefinition() toolDefinition {
	return toolDefinition{
		Name:        tenantSQLVerifyTool,
		Description: "Check that a SQL statement reads only your organization's data. Supply the exact SELECT statement and the dialect of your data source: postgres, or mysql for MySQL and MariaDB. The statement is not run and no rows are returned. A completed result means the statement is proven and scopeSummary says what it reads. If the server abstains, the statement is not proven, so do not use it. An error also means that the statement is not proven. One cause is the account's daily verification allowance (verify_daily_limit), which resets at 00:00 UTC.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"sql":     map[string]interface{}{"type": "string"},
				"dialect": map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql"}},
			},
			"required":             []string{"sql", "dialect"},
			"additionalProperties": false,
		},
	}
}
