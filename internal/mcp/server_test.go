package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

const tenantReceipt = `{"verified":true,"mode":"column_ast","rlsArmed":false,"checker":"sql_parser_pg",
	"scopedTables":1,"sharedReferenceTables":0}`

type tenantTestTransport struct{ requests []*http.Request }

func (tr *tenantTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	tr.requests = append(tr.requests, r)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
		`{"status":"completed","result":{"sql":""},"tenantScope":` + tenantReceipt + `}`))}, nil
}

func TestTenantTokenTools(t *testing.T) {
	list := func(s *Server) []toolDefinition {
		t.Helper()
		output, err := serveForTest(t, s, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result struct{ Tools []toolDefinition }
		}
		if err := json.Unmarshal([]byte(output), &reply); err != nil {
			t.Fatal(err)
		}
		return reply.Result.Tools
	}
	const token = "kzt_v1.test.signature"
	t.Setenv("KAIZEN_API_KEY", " \t"+token+"\n")
	s := NewServer()
	tr := &tenantTestTransport{}
	s.client.httpClient.Transport = tr
	tools := list(s)
	if len(tools) != 1 || tools[0].Name != "akuma.query_interactive" ||
		!strings.Contains(tools[0].Description, "tenant isolation") || strings.Contains(tools[0].Description, "management") ||
		strings.Contains(strings.ToLower(tools[0].Description), "clarification") {
		t.Fatalf("unexpected tenant tools: %+v", tools)
	}
	props := tools[0].InputSchema["properties"].(map[string]any)
	if props["sourceId"] != nil || props["guardrails"] != nil || props["maxRows"] != nil || props["prompt"] == nil || props["clarificationToken"] == nil ||
		fmt.Sprint(props["dialect"].(map[string]any)["enum"]) != "[postgres mysql]" ||
		strings.Count(fmt.Sprint(tools[0].InputSchema["anyOf"]), "dialect") != 2 {
		t.Fatalf("unexpected tenant properties: %v", tools[0].InputSchema)
	}
	for _, tool := range append(toolDefinitions(), toolDefinition{Name: "unknown.private.tool"}) {
		if tool.Name == "akuma.query_interactive" {
			continue
		}
		input := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q}}`, tool.Name)
		output, err := serveForTest(t, s, strings.NewReader(input))
		var reply jsonRPCResponse
		if err != nil || json.Unmarshal([]byte(output), &reply) != nil || reply.Error == nil ||
			reply.Error.Code != -32602 || reply.Error.Data != nil || reply.Result != nil ||
			strings.Contains(output, token) || strings.Contains(output, tool.Name) || len(tr.requests) != 0 {
			t.Fatalf("refusal for %s: %q, err %v, requests %d", tool.Name, output, err, len(tr.requests))
		}
	}
	for _, override := range []string{`"sourceId":"other"`, `"sourceId":null`, `"guardrails":{}`, `"maxRows":1`, `"guardrails":null`, `"maxRows":null`} {
		input := `{"name":"akuma.query_interactive","arguments":{"dialect":"postgres","prompt":"count sales",` + override + `}}`
		result, rpcErr := s.handleToolCall(json.RawMessage(input))
		if result != nil || rpcErr == nil || rpcErr.Code != -32602 || len(tr.requests) != 0 {
			t.Fatalf("tenant override %s: %v %v, requests %d", override, result, rpcErr, len(tr.requests))
		}
	}
	// Without a known dialect, the receipt's checker could not be checked.
	for _, dialect := range []string{``, `"dialect":"",`, `"dialect":" ",`, `"dialect":null,`, `"dialect":1,`, `"dialect":"snowflake",`,
		`"dialect":"mariadb",`, `"dialect":"PostgreSQL",`} {
		for _, args := range []string{`"prompt":"count sales"`, `"clarificationToken":"issued","optionId":"all","idempotencyKey":"retry"`} {
			result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"akuma.query_interactive","arguments":{` + dialect + args + `}}`))
			if rpcErr != nil || result.(map[string]any)["isError"] != true || !strings.Contains(fmt.Sprint(result), "dialect must be postgres or mysql") || len(tr.requests) != 0 {
				t.Fatalf("dialect %s: %v %v, requests %d", dialect, result, rpcErr, len(tr.requests))
			}
		}
	}
	for _, args := range []string{`{"dialect":" Postgres ","prompt":"count sales"}`,
		`{"dialect":"POSTGRES","clarificationToken":"issued","optionId":"all","idempotencyKey":"retry"}`} {
		result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"akuma.query_interactive","arguments":` + args + `}`))
		if rpcErr != nil || result == nil || result.(map[string]any)["isError"] == true {
			t.Fatalf("interactive: %v %v", result, rpcErr)
		}
	}
	if len(tr.requests) != 2 || tr.requests[1].Header.Get("Idempotency-Key") != "retry" {
		t.Fatalf("unexpected interactive requests: %v", tr.requests)
	}
	for _, req := range tr.requests {
		body, err := io.ReadAll(req.Body)
		if err != nil || !strings.Contains(string(body), `"dialect":"postgres"`) {
			t.Fatalf("dialect not sent as the API spells it: %s, %v", body, err)
		}
		if req.Method != "POST" || req.URL.Path != "/v1/akuma/queries/interactive" || req.Header.Get("Authorization") != "Bearer "+token {
			t.Fatal("wrong tenant request")
		}
	}
	t.Setenv("KAIZEN_API_KEY", "kz_owner")
	owner := NewServer()
	got, err := json.Marshal(list(owner))
	want, wantErr := json.Marshal(toolDefinitions())
	if err != nil || wantErr != nil || !bytes.Equal(got, want) {
		t.Fatal("owner tool catalog changed")
	}
}

func TestTenantInteractiveResponse(t *testing.T) {
	const private = `"result":{"sql":"private SQL","rows":[{"value":"private row"}]}`
	const rejected = `"result":{"sql":"private SQL","error":"private error"}`
	const completed = `{"status":"completed","tenantScope":` + tenantReceipt + `,`
	const verified = completed + `"result":{"sql":"SELECT 1"},
		"confirmedSemantics":[{"id":"c1","version":1,"sourceSchema":"public","sourceTable":"orders",
		"sourceColumn":"status","proofKind":"proven_join","confirmedBy":"private owner",
		"confirmedAt":"private timestamp","promotionRecordDigest":"private digest"}]}`
	const rlsReceipt = `{"verified":true,"mode":"column_ast_and_rls","rlsArmed":true,"checker":"sql_parser_pg+db_txn",
		"scopedTables":1,"sharedReferenceTables":0}`
	withRLS := strings.Replace(verified, tenantReceipt, rlsReceipt, 1)
	withMySQL := strings.Replace(verified, "sql_parser_pg", "sql_parser_mysql", 1)
	const mysqlArgs = `{"dialect":"mysql","prompt":"orders?"}`
	const consumeArgs = `{"clarificationToken":"issued","optionId":"all","idempotencyKey":"retry","dialect":`
	invalid := func(field, replacement string) string {
		return strings.Replace(completed, field, replacement, 1) + private + `}`
	}
	for _, tc := range []struct {
		name, body string
		httpStatus int
		wantError  bool
		wantStatus string
	}{
		{"verified", verified, 200, false, "completed"},
		{"verified with RLS", withRLS, 200, false, "completed"},
		{"verified schema", strings.Replace(verified, "column_ast", "schema_per_tenant", 1), 200, false, "completed"},
		{"missing receipt", `{"status":"completed",` + private + `}`, 200, true, ""},
		{"incomplete receipt", `{"status":"completed","tenantScope":{"verified":true},` + private + `}`, 200, true, ""},
		{"unverified", invalid(`"verified":true`, `"verified":false`), 200, true, ""},
		{"wrong type", invalid(`"verified":true`, `"verified":"true"`), 200, true, ""},
		{"unknown mode", invalid("column_ast", "unknown"), 200, true, ""},
		{"missing RLS flag", invalid(`"rlsArmed":false,`, ""), 200, true, ""},
		{"unexpected RLS", invalid(`"rlsArmed":false`, `"rlsArmed":true`), 200, true, ""},
		{"mode requires RLS", strings.Replace(withRLS, `"rlsArmed":true`, `"rlsArmed":false`, 1), 200, true, ""},
		{"wrong RLS checker", strings.Replace(withRLS, "+db_txn", "", 1), 200, true, ""},
		{"wrong non-RLS checker", invalid("sql_parser_pg", "sql_parser_pg+db_txn"), 200, true, ""},
		{"fractional count", invalid(`"scopedTables":1`, `"scopedTables":0.5`), 200, true, ""},
		{"negative count", invalid(`"sharedReferenceTables":0`, `"sharedReferenceTables":-1`), 200, true, ""},
		{"missing count", invalid(`"scopedTables":1,`, ""), 200, true, ""},
		{"unproven code", completed + `"code":"tenant_scope_unproven",` + private + `}`, 200, true, ""},
		{"other error code", completed + `"code":"other",` + private + `}`, 200, true, ""},
		{"rejected", `{"status":"rejected",` + rejected + `}`, 200, true, "rejected"},
		{"future", `{"status":"private future",` + rejected + `}`, 200, true, "unsupported"},
		{"abstained", `{"status":"abstained","code":"tenant_scope_unproven","explanation":"private",` + private + `}`, 200, false, "abstained"},
		{"upstream error", `{"error":"private error",` + private + `}`, 403, true, ""},
		{"MySQL", withMySQL, 200, false, "completed"},
		{"MySQL schema", strings.Replace(withMySQL, "column_ast", "schema_per_tenant", 1), 200, false, "completed"},
		{"MySQL consume", withMySQL, 200, false, "completed"},
		{"PostgreSQL consume", verified, 200, false, "completed"},
		{"MySQL receipt for PostgreSQL consume", withMySQL, 200, true, ""},
		{"PostgreSQL receipt for MySQL consume", verified, 200, true, ""},
		{"MySQL receipt for PostgreSQL", withMySQL, 200, true, ""},
		{"PostgreSQL receipt for MySQL", verified, 200, true, ""},
		{"PostgreSQL RLS receipt for MySQL", withRLS, 200, true, ""},
		{"MySQL with RLS flag", strings.Replace(withMySQL, `"rlsArmed":false`, `"rlsArmed":true`, 1), 200, true, ""},
		{"MySQL with RLS mode", strings.Replace(withRLS, "sql_parser_pg+db_txn", "sql_parser_mysql", 1), 200, true, ""},
		{"MySQL with reserved checker", strings.Replace(withMySQL, "sql_parser_mysql", "sql_parser_mysql+db_txn", 1), 200, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := `{"dialect":"postgres","prompt":"orders?"}`
			name, consume := strings.CutSuffix(tc.name, " consume")
			mysql := strings.HasPrefix(name, "MySQL") && !strings.HasSuffix(name, "PostgreSQL") || strings.HasSuffix(name, "for MySQL")
			switch {
			case consume && mysql:
				args = consumeArgs + `"MySQL"}`
			case consume:
				args = consumeArgs + `"postgres"}`
			case mysql:
				args = mysqlArgs
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.httpStatus)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer api.Close()
			s := &Server{client: &kaizenAPIClient{baseURL: api.URL, apiKey: "kzt_v1.test.signature", httpClient: api.Client()}}
			result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"akuma.query_interactive","arguments":` + args + `}`))
			if rpcErr != nil {
				t.Fatal(rpcErr)
			}
			reply := result.(map[string]any)
			encoded, err := json.Marshal(reply)
			if err != nil || bytes.Contains(encoded, []byte("private")) || (reply["isError"] == true) != tc.wantError {
				t.Fatalf("unsafe or unexpected tool result: %s, %v", encoded, err)
			}
			content, _ := reply["structuredContent"].(map[string]any)
			if tc.wantStatus == "" {
				if content != nil {
					t.Fatalf("unexpected structured content: %v", content)
				}
				return
			}
			if content["status"] != tc.wantStatus {
				t.Fatalf("unexpected status: %v", content)
			}
			switch tc.wantStatus {
			case "completed":
				claim := content["confirmedSemantics"].([]any)[0].(map[string]any)
				if claim["proofKind"] != "proven_join" || content["result"].(map[string]any)["sql"] != "SELECT 1" {
					t.Fatalf("missing verified answer or proof: %v", content)
				}
				for _, field := range []string{"confirmedBy", "confirmedAt", "promotionRecordDigest"} {
					if bytes.Contains(encoded, []byte(field)) {
						t.Fatalf("exposed %s: %s", field, encoded)
					}
				}
			case "abstained":
				if len(content) != 2 || content["code"] != "tenant_scope_unproven" {
					t.Fatalf("unexpected abstention: %v", content)
				}
			default:
				if len(content) != 1 {
					t.Fatalf("expected only status: %v", content)
				}
			}
		})
	}
}

func TestToolDefinitionsIncludesAkumaSchema(t *testing.T) {
	tools := toolDefinitions()
	found := false
	for _, tool := range tools {
		if tool.Name == "akuma.schema" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected akuma.schema tool in tools/list response")
	}
}

func TestToolDefinitionsIncludesAkumaQueryInteractive(t *testing.T) {
	tools := toolDefinitions()
	found := false
	for _, tool := range tools {
		if tool.Name == "akuma.query_interactive" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected akuma.query_interactive tool in tools/list response")
	}
}

func TestToolDefinitionsIncludesEnzanCostsByModel(t *testing.T) {
	tools := toolDefinitions()
	found := false
	for _, tool := range tools {
		if tool.Name == "enzan.costs_by_model" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected enzan.costs_by_model tool in tools/list response")
	}
}

func TestToolDefinitionsIncludeEnzanPricingTools(t *testing.T) {
	tools := toolDefinitions()
	required := map[string]bool{
		"enzan.pricing_models":          false,
		"enzan.set_model_pricing":       false,
		"enzan.pricing_gpus":            false,
		"enzan.pricing_search":          false,
		"enzan.set_gpu_pricing":         false,
		"enzan.pricing_refresh_trigger": false,
		"enzan.pricing_refresh_log":     false,
		"enzan.pricing_providers":       false,
		"enzan.pricing_offers_upsert":   false,
		"enzan.routing":                 false,
		"enzan.set_routing":             false,
		"enzan.routing_savings":         false,
		"enzan.alerts":                  false,
		"enzan.create_alert":            false,
		"enzan.update_alert":            false,
		"enzan.delete_alert":            false,
		"enzan.alert_events":            false,
		"enzan.alert_deliveries":        false,
		"enzan.alert_endpoints":         false,
		"enzan.create_alert_endpoint":   false,
		"enzan.update_alert_endpoint":   false,
		"enzan.delete_alert_endpoint":   false,
	}
	for _, tool := range tools {
		if _, ok := required[tool.Name]; ok {
			required[tool.Name] = true
		}
		if tool.Name == "enzan.pricing_search" {
			// Frozen wire policy: docs/plans/enzan-phase-8-live-pricing.md:1260-1266.
			properties := tool.InputSchema["properties"].(map[string]interface{})
			limit := properties["limit"].(map[string]interface{})
			if limit["default"] != 20 {
				t.Fatalf("pricing search limit default = %v, want 20", limit["default"])
			}
		}
	}
	for name, found := range required {
		if !found {
			t.Fatalf("expected %s tool in tools/list response", name)
		}
	}
}

func TestHandleToolCallUnknownTool(t *testing.T) {
	s := &Server{}
	raw, err := json.Marshal(toolsCallParams{
		Name:      "nope.tool",
		Arguments: map[string]interface{}{},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if result != nil {
		t.Fatalf("expected nil result, got %#v", result)
	}
	if rpcErr == nil {
		t.Fatalf("expected rpc error")
	}
	if rpcErr.Code != -32602 {
		t.Fatalf("expected -32602, got %d", rpcErr.Code)
	}
}

func TestHandleToolCallMissingPromptReturnsToolError(t *testing.T) {
	s := &Server{}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}

	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveDispatchesToInteractiveEndpoint(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/akuma/queries/interactive" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		var payload map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode payload: %v", err)
			http.Error(w, "bad payload", http.StatusBadRequest)
			return
		}
		if payload["sourceId"] != "src_123" {
			t.Errorf("expected sourceId to round-trip, got %#v", payload["sourceId"])
			http.Error(w, "bad source id", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"select 1"}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect":  "postgres",
			"prompt":   "show one row",
			"sourceId": "src_123",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	content, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structured content, got %#v", response["structuredContent"])
	}
	if content["status"] != "completed" {
		t.Fatalf("unexpected status: %#v", content["status"])
	}
	resultContent, ok := content["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected nested result content, got %#v", content["result"])
	}
	if resultContent["sql"] != "select 1" {
		t.Fatalf("unexpected sql: %#v", resultContent["sql"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectedEnvelope(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/akuma/queries/interactive" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"rejected","result":{"sql":"select * from users","error":"unsafe query"}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "unsafe query",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	content, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structured content, got %#v", response["structuredContent"])
	}
	if content["status"] != "rejected" {
		t.Fatalf("unexpected status: %#v", content["status"])
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected rejected envelope to set isError=true, got %#v", response["isError"])
	}
	textContent, ok := response["content"].([]map[string]string)
	if !ok || len(textContent) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if !strings.HasPrefix(textContent[0]["text"], "interactive query rejected:\n") {
		t.Fatalf("expected semantic error text, got %#v", textContent[0]["text"])
	}
	resultContent, ok := content["result"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected nested result content, got %#v", content["result"])
	}
	if resultContent["error"] != "unsafe query" {
		t.Fatalf("unexpected error: %#v", resultContent["error"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsRejectedEnvelopeWithoutError(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"rejected","result":{"sql":"select * from users"}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "unsafe query",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query rejected response missing error" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsCompletedEnvelopeWithError(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"select *","error":"unsafe query"}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "unsafe query",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query completed response must not include error" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveMalformedEnvelopeReturnsToolError(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"completed"}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show one row",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query response missing result" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

// Completed answers preserve provenance in structuredContent.
func TestHandleToolCallAkumaQueryInteractiveProvenance(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"SELECT u.name FROM users u"},"provenance":{"provenanceFidelity":"full","dialect":"postgres","tables":["users"],"joins":[],"filters":[],"projections":[{"expression":"u.name"}],"aggregations":{"groupBy":[],"functions":[]},"warnings":[]}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "active users",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, _ := response["isError"].(bool); isError {
		t.Fatalf("completed envelope with provenance must not be a tool error: %#v", response)
	}
	structured, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structuredContent map, got %#v", response["structuredContent"])
	}
	provenance, ok := structured["provenance"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected provenance mirrored into structuredContent, got %#v", structured["provenance"])
	}
	if provenance["provenanceFidelity"] != "full" {
		t.Fatalf("unexpected fidelity: %#v", provenance["provenanceFidelity"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsNonObjectProvenance(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"select 1"},"provenance":"not-an-object"}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show one row",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query response provenance must be an object" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

// Codex round-1 F3: an empty provenance object on a completed envelope is a
// tool error — provenanceFidelity is the load-bearing field.
func TestHandleToolCallAkumaQueryInteractiveRejectsProvenanceWithoutFidelity(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"select 1"},"provenance":{}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show one row",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query response provenance missing provenanceFidelity" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsNullResult(t *testing.T) {
	// A rejected query requires a non-null result.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"rejected","result":null}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show one row",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	content, ok := response["content"].([]map[string]string)
	if !ok || len(content) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if content[0]["text"] != "interactive query response result must be an object" {
		t.Fatalf("unexpected tool error: %#v", content[0]["text"])
	}
}

func TestHandleToolCallAkumaQueryInteractiveAllowsFutureStatusWithoutResult(t *testing.T) {
	// Owner mode preserves future envelopes as structured tool errors.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"deferred"}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show one row",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	content, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structured content, got %#v", response["structuredContent"])
	}
	if content["status"] != "deferred" {
		t.Fatalf("unexpected status: %#v", content["status"])
	}
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected future non-completed envelope to set isError=true, got %#v", response["isError"])
	}
	textContent, ok := response["content"].([]map[string]string)
	if !ok || len(textContent) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if !strings.HasPrefix(textContent[0]["text"], "interactive query deferred:\n") {
		t.Fatalf("expected semantic error text, got %#v", textContent[0]["text"])
	}
	if _, ok := content["result"]; ok {
		t.Fatalf("future status without result should pass through without result, got %#v", content)
	}
}

func TestHandleToolCallAkumaQueryInteractiveNeedsClarification(t *testing.T) {
	// A validated clarification is a normal follow-up result in both formats.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"status":"needs_clarification",
			"clarification":{
				"clarificationToken":"tok-123",
				"question":"Which time window?",
				"options":[
					{"id":"7d","label":"Last 7 days"},
					{"id":"30d","label":"Last 30 days"}
				],
				"expiresAt":"2030-01-01T00:00:00Z"
			}
		}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"dialect": "postgres",
			"prompt":  "show me usage",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}

	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	if _, present := response["isError"]; present {
		t.Fatalf("expected isError to be absent, got %#v", response["isError"])
	}
	content, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structured content, got %#v", response["structuredContent"])
	}
	if content["status"] != "needs_clarification" {
		t.Fatalf("unexpected status: %#v", content["status"])
	}
	clarification, ok := content["clarification"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected clarification object in structured content, got %#v", content["clarification"])
	}
	if token, _ := clarification["clarificationToken"].(string); token != "tok-123" {
		t.Fatalf("expected token in clarification, got %#v", clarification["clarificationToken"])
	}
	textContent, ok := response["content"].([]map[string]string)
	if !ok || len(textContent) != 1 || !strings.Contains(textContent[0]["text"], `"clarificationToken": "tok-123"`) {
		t.Fatalf("expected token in text content, got %#v", response["content"])
	}
	var decodedText map[string]interface{}
	if err := json.Unmarshal([]byte(textContent[0]["text"]), &decodedText); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodedText, content) {
		t.Fatalf("text and structured content differ: %#v vs %#v", decodedText, content)
	}
}

func TestHandleToolCallAkumaQueryInteractiveConsumeRequiresIdempotencyKey(t *testing.T) {
	// Catch the missing Idempotency-Key argument before the network round-trip.
	s := &Server{client: &kaizenAPIClient{
		baseURL:    "http://nonexistent.invalid",
		apiKey:     "test",
		httpClient: http.DefaultClient,
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"clarificationToken": "tok-123",
			"optionId":           "7d",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response := result.(map[string]interface{})
	if isError, ok := response["isError"].(bool); !ok || !isError {
		t.Fatalf("expected isError=true, got %#v", response["isError"])
	}
	textContent, ok := response["content"].([]map[string]string)
	if !ok || len(textContent) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	if !strings.Contains(textContent[0]["text"], "idempotencyKey is required") {
		t.Fatalf("expected idempotencyKey error text, got %#v", textContent[0]["text"])
	}
}

// Regression: human review #3 M1 — the consume/fresh argument-shape
// validation branches in callAkumaQueryInteractive must stay covered so they
// don't regress silently. Each case asserts the error fires before any
// network round-trip (baseURL points at an unreachable host).
func TestHandleToolCallAkumaQueryInteractiveArgumentShapeValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    map[string]interface{}
		wantSub string
	}{
		{
			name:    "consume missing optionId",
			args:    map[string]interface{}{"clarificationToken": "tok-123", "idempotencyKey": "k"},
			wantSub: "optionId is required when clarificationToken is set",
		},
		{
			name:    "fresh with optionId rejected",
			args:    map[string]interface{}{"dialect": "postgres", "prompt": "show users", "optionId": "7d"},
			wantSub: "optionId is only valid with a clarificationToken",
		},
		{
			name:    "fresh with idempotencyKey rejected",
			args:    map[string]interface{}{"dialect": "postgres", "prompt": "show users", "idempotencyKey": "k"},
			wantSub: "idempotencyKey is only valid with a clarificationToken",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{client: &kaizenAPIClient{
				baseURL:    "http://nonexistent.invalid",
				apiKey:     "test",
				httpClient: http.DefaultClient,
			}}
			raw, err := json.Marshal(toolsCallParams{Name: "akuma.query_interactive", Arguments: tc.args})
			if err != nil {
				t.Fatalf("marshal params: %v", err)
			}
			result, rpcErr := s.handleToolCall(raw)
			if rpcErr != nil {
				t.Fatalf("expected no rpc error, got %+v", rpcErr)
			}
			response := result.(map[string]interface{})
			if isError, ok := response["isError"].(bool); !ok || !isError {
				t.Fatalf("expected isError=true, got %#v", response["isError"])
			}
			textContent, ok := response["content"].([]map[string]string)
			if !ok || len(textContent) != 1 {
				t.Fatalf("expected one text content item, got %#v", response["content"])
			}
			if !strings.Contains(textContent[0]["text"], tc.wantSub) {
				t.Fatalf("expected %q in error text, got %#v", tc.wantSub, textContent[0]["text"])
			}
		})
	}
}

func TestHandleToolCallAkumaQueryInteractiveConsumeForwardsHeader(t *testing.T) {
	var (
		gotHeader string
		gotPath   string
	)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("Idempotency-Key")
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"status":"completed","result":{"sql":"SELECT 1 LIMIT 1000"}}`))
	}))
	defer api.Close()

	s := &Server{client: &kaizenAPIClient{
		baseURL:    api.URL,
		apiKey:     "test",
		httpClient: api.Client(),
	}}
	raw, err := json.Marshal(toolsCallParams{
		Name: "akuma.query_interactive",
		Arguments: map[string]interface{}{
			"clarificationToken": "tok-123",
			"optionId":           "7d",
			"idempotencyKey":     "consume-key-1",
		},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response := result.(map[string]interface{})
	if isError, _ := response["isError"].(bool); isError {
		t.Fatalf("expected isError=false, got %#v", response)
	}
	if gotPath != "/v1/akuma/queries/interactive" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if gotHeader != "consume-key-1" {
		t.Fatalf("expected Idempotency-Key header to be forwarded, got %q", gotHeader)
	}
}

func TestHandleToolCallAkumaQueryInteractiveNonOKReturnsToolError(t *testing.T) {
	for _, status := range []int{
		http.StatusMethodNotAllowed,
		http.StatusUnprocessableEntity,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"error":"bad sql","sql":"select *","warnings":["blocked"]}`))
			}))
			defer api.Close()

			s := &Server{client: &kaizenAPIClient{
				baseURL:    api.URL,
				apiKey:     "test",
				httpClient: api.Client(),
			}}
			raw, err := json.Marshal(toolsCallParams{
				Name: "akuma.query_interactive",
				Arguments: map[string]interface{}{
					"dialect": "postgres",
					"prompt":  "show one row",
				},
			})
			if err != nil {
				t.Fatalf("marshal params: %v", err)
			}

			result, rpcErr := s.handleToolCall(raw)
			if rpcErr != nil {
				t.Fatalf("expected no rpc error, got %+v", rpcErr)
			}
			response, ok := result.(map[string]interface{})
			if !ok {
				t.Fatalf("expected result map, got %T", result)
			}
			if isError, ok := response["isError"].(bool); !ok || !isError {
				t.Fatalf("expected isError=true, got %#v", response["isError"])
			}
			structured, ok := response["structuredContent"].(map[string]interface{})
			if !ok {
				t.Fatalf("expected structured error content, got %#v", response["structuredContent"])
			}
			if structured["sql"] != "select *" {
				t.Fatalf("expected structured sql payload, got %#v", structured["sql"])
			}
			warnings, ok := structured["warnings"].([]interface{})
			if !ok || len(warnings) != 1 || warnings[0] != "blocked" {
				t.Fatalf("expected structured warnings, got %#v", structured["warnings"])
			}
			content, ok := response["content"].([]map[string]string)
			if !ok || len(content) != 1 {
				t.Fatalf("expected one text content item, got %#v", response["content"])
			}
			if !strings.Contains(content[0]["text"], `"sql": "select *"`) {
				t.Fatalf("expected structured body in tool text, got %#v", content[0]["text"])
			}
		})
	}
}

// --- enzan.pricing_* dispatch tests ---
//
// These cover the 4 new MCP tools added in 8.2-public so the route
// strings, limit forwarding, and exactly-one-of gpu/llm validation can't
// regress unnoticed. Server is driven by httptest so the dispatcher
// hits a real HTTP path.

type capturedRequest struct {
	Method string
	Path   string
	Query  string
	Body   string
}

func newPricingTestServer(t *testing.T, captured *[]capturedRequest, responses map[string]string) (*Server, func()) {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*captured = append(*captured, capturedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.RawQuery,
			Body:   string(body),
		})
		respBody, ok := responses[r.Method+" "+r.URL.Path]
		if !ok {
			respBody = "{}"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	srv := &Server{
		client: &kaizenAPIClient{
			baseURL:    hs.URL,
			apiKey:     "test-key",
			httpClient: hs.Client(),
		},
	}
	return srv, hs.Close
}

func TestHandleToolCallEnzanPricingRefreshTriggerHitsCorrectRoute(t *testing.T) {
	var captured []capturedRequest
	s, cleanup := newPricingTestServer(t, &captured, map[string]string{
		"POST /v1/enzan/pricing/refresh": `{"status":"queued","triggeredBy":"u1"}`,
	})
	defer cleanup()

	raw, _ := json.Marshal(toolsCallParams{Name: "enzan.pricing_refresh_trigger", Arguments: map[string]interface{}{}})
	if _, rpcErr := s.handleToolCall(raw); rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	if len(captured) != 1 || captured[0].Method != http.MethodPost || captured[0].Path != "/v1/enzan/pricing/refresh" {
		t.Fatalf("unexpected captured request: %+v", captured)
	}
}

func TestHandleToolCallEnzanPricingRefreshLogForwardsLimitVerbatim(t *testing.T) {
	cases := []struct {
		name      string
		args      map[string]interface{}
		wantQuery string
	}{
		{"default omits limit", map[string]interface{}{}, ""},
		{"forwards positive limit", map[string]interface{}{"limit": 25.0}, "limit=25"},
		{"forwards zero so server can 400", map[string]interface{}{"limit": 0.0}, "limit=0"},
		{"forwards negative value so server can 400", map[string]interface{}{"limit": -1.0}, "limit=-1"},
		{"forwards above-cap value so server can clamp", map[string]interface{}{"limit": 500.0}, "limit=500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured []capturedRequest
			s, cleanup := newPricingTestServer(t, &captured, map[string]string{
				"GET /v1/enzan/pricing/refresh/log": `{"entries":[]}`,
			})
			defer cleanup()

			raw, _ := json.Marshal(toolsCallParams{Name: "enzan.pricing_refresh_log", Arguments: tc.args})
			if _, rpcErr := s.handleToolCall(raw); rpcErr != nil {
				t.Fatalf("rpc error: %+v", rpcErr)
			}
			if len(captured) != 1 {
				t.Fatalf("expected 1 request, got %d (%+v)", len(captured), captured)
			}
			if captured[0].Query != tc.wantQuery {
				t.Fatalf("expected query %q, got %q", tc.wantQuery, captured[0].Query)
			}
		})
	}
}

func TestHandleToolCallEnzanPricingProvidersHitsCorrectRoute(t *testing.T) {
	var captured []capturedRequest
	s, cleanup := newPricingTestServer(t, &captured, map[string]string{
		"GET /v1/enzan/pricing/providers": `{"providers":[]}`,
	})
	defer cleanup()

	raw, _ := json.Marshal(toolsCallParams{Name: "enzan.pricing_providers", Arguments: map[string]interface{}{}})
	if _, rpcErr := s.handleToolCall(raw); rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	if len(captured) != 1 || captured[0].Method != http.MethodGet || captured[0].Path != "/v1/enzan/pricing/providers" {
		t.Fatalf("unexpected captured request: %+v", captured)
	}
}

func TestHandleToolCallEnzanPricingRefreshTriggerPreserves429DroppedBody(t *testing.T) {
	// MCP must surface the {status:"dropped",triggeredBy:...} body as tool
	// data so callers can branch on the typed shape, matching the SDK
	// contract. Without callPreservingTypedBody, this would become a
	// generic "tool error" with the body lost.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"status":"dropped","triggeredBy":"u1"}`))
	}))
	defer hs.Close()

	srv := &Server{client: &kaizenAPIClient{baseURL: hs.URL, apiKey: "k", httpClient: hs.Client()}}
	raw, _ := json.Marshal(toolsCallParams{Name: "enzan.pricing_refresh_trigger", Arguments: map[string]interface{}{}})
	result, rpcErr := srv.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	resp, _ := result.(map[string]interface{})
	// Both signals must be present: isError=true so generic MCP clients
	// branching on tool failure correctly see the dropped outcome, AND
	// structuredContent carrying the typed body so callers that want to
	// branch on {status:"dropped", triggeredBy} can read it.
	if resp["isError"] != true {
		t.Fatalf("expected isError=true on 429 dropped, got %+v", resp)
	}
	structured, _ := resp["structuredContent"].(map[string]interface{})
	if got, _ := structured["status"].(string); got != "dropped" {
		t.Fatalf("expected structuredContent.status=\"dropped\", got %q (%+v)", got, structured)
	}
	if got, _ := structured["triggeredBy"].(string); got != "u1" {
		t.Fatalf("expected structuredContent.triggeredBy=\"u1\", got %q", got)
	}
}

func TestHandleToolCallEnzanPricingOffersUpsertPreserves409StaleBody(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"status":"stale"}`))
	}))
	defer hs.Close()

	srv := &Server{client: &kaizenAPIClient{baseURL: hs.URL, apiKey: "k", httpClient: hs.Client()}}
	raw, _ := json.Marshal(toolsCallParams{
		Name: "enzan.pricing_offers_upsert",
		Arguments: map[string]interface{}{
			"gpu": map[string]interface{}{"provider": "p", "gpuType": "g", "displayName": "d", "hourlyRateUSD": 1.0},
		},
	})
	result, rpcErr := srv.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	resp, _ := result.(map[string]interface{})
	if resp["isError"] != true {
		t.Fatalf("expected isError=true on 409 stale, got %+v", resp)
	}
	structured, _ := resp["structuredContent"].(map[string]interface{})
	if got, _ := structured["status"].(string); got != "stale" {
		t.Fatalf("expected structuredContent.status=\"stale\", got %q (%+v)", got, structured)
	}
}

func TestHandleToolCallEnzanSetRoutingPreserves403PlanUpgradeBody(t *testing.T) {
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/enzan/routing" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"Smart model routing requires a Pro or Enterprise plan","code":"plan_upgrade_required"}`))
	}))
	defer hs.Close()

	srv := &Server{client: &kaizenAPIClient{baseURL: hs.URL, apiKey: "k", httpClient: hs.Client()}}
	raw, _ := json.Marshal(toolsCallParams{
		Name:      "enzan.set_routing",
		Arguments: map[string]interface{}{"enabled": true, "simple_model": "gpt-4o-mini"},
	})
	result, rpcErr := srv.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	resp, _ := result.(map[string]interface{})
	if resp["isError"] != true {
		t.Fatalf("expected isError=true on 403 plan gate, got %+v", resp)
	}
	structured, _ := resp["structuredContent"].(map[string]interface{})
	if got, _ := structured["code"].(string); got != "plan_upgrade_required" {
		t.Fatalf("expected structuredContent.code=\"plan_upgrade_required\", got %q (%+v)", got, structured)
	}
	if got, _ := structured["error"].(string); got != "Smart model routing requires a Pro or Enterprise plan" {
		t.Fatalf("expected structuredContent.error to carry the API message, got %q", got)
	}
}

func TestHandleToolCallEnzanPricingOffersUpsertRejectsNullOrNonObjectBranches(t *testing.T) {
	// Schema-bypassing MCP callers could send {"gpu": null} or {"llm": 1};
	// both must be rejected at the tool boundary, not forwarded to the API.
	// Crucially, {"gpu": valid, "llm": "oops"} must also be rejected — both
	// branches are "present" so exactly-one fails, even though llm is not
	// a valid object. Anything less would let callers smuggle a second
	// branch as a non-object value.
	cases := []struct {
		name string
		args map[string]interface{}
	}{
		{"gpu null only", map[string]interface{}{"gpu": nil}},
		{"llm null only", map[string]interface{}{"llm": nil}},
		{"both null", map[string]interface{}{"gpu": nil, "llm": nil}},
		{"gpu non-object", map[string]interface{}{"gpu": 1}},
		{"llm non-object", map[string]interface{}{"llm": "string-not-object"}},
		{"valid gpu plus llm non-object",
			map[string]interface{}{"gpu": map[string]interface{}{"provider": "p", "gpuType": "g", "displayName": "d", "hourlyRateUSD": 1.0}, "llm": "x"}},
		{"valid llm plus gpu non-object",
			map[string]interface{}{"gpu": 0, "llm": map[string]interface{}{"provider": "p", "model": "m", "displayName": "d", "inputCostPer1KTokensUSD": 0, "outputCostPer1KTokensUSD": 0}}},
	}
	var captured []capturedRequest
	srv, cleanup := newPricingTestServer(t, &captured, map[string]string{})
	defer cleanup()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(captured)
			raw, _ := json.Marshal(toolsCallParams{Name: "enzan.pricing_offers_upsert", Arguments: tc.args})
			result, rpcErr := srv.handleToolCall(raw)
			if rpcErr != nil {
				t.Fatalf("rpc error: %+v", rpcErr)
			}
			resp, _ := result.(map[string]interface{})
			if resp["isError"] != true {
				t.Fatalf("expected isError=true for %q, got %+v", tc.name, resp)
			}
			if len(captured) != before {
				t.Fatalf("expected no HTTP request for %q, got %+v", tc.name, captured[before:])
			}
		})
	}
}

func TestHandleToolCallEnzanPricingOffersUpsertLLMBranchHitsServer(t *testing.T) {
	// Symmetric coverage: GPU branch is exercised in another test; this
	// verifies the LLM branch's wire body has only the llm key.
	var captured []capturedRequest
	srv, cleanup := newPricingTestServer(t, &captured, map[string]string{
		"POST /v1/enzan/pricing/offers": `{"status":"upserted","llm":{"id":"x"}}`,
	})
	defer cleanup()

	raw, _ := json.Marshal(toolsCallParams{
		Name: "enzan.pricing_offers_upsert",
		Arguments: map[string]interface{}{
			"llm": map[string]interface{}{"provider": "p", "model": "m", "displayName": "d", "inputCostPer1KTokensUSD": 0.001, "outputCostPer1KTokensUSD": 0.002},
		},
	})
	if _, rpcErr := srv.handleToolCall(raw); rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	if len(captured) != 1 || captured[0].Path != "/v1/enzan/pricing/offers" {
		t.Fatalf("expected single POST to /v1/enzan/pricing/offers, got %+v", captured)
	}
	if !strings.Contains(captured[0].Body, `"llm"`) || strings.Contains(captured[0].Body, `"gpu"`) {
		t.Fatalf("expected LLM-only request body, got %s", captured[0].Body)
	}
}

func TestHandleToolCallEnzanPricingSearchHitsServer(t *testing.T) {
	var captured []capturedRequest
	srv, cleanup := newPricingTestServer(t, &captured, map[string]string{
		"POST /v1/enzan/pricing/search": `{"filter":{"gpuTypes":["h100"]},"results":[],"freshness":"unknown","sourceMix":{}}`,
	})
	defer cleanup()

	raw, _ := json.Marshal(toolsCallParams{
		Name: "enzan.pricing_search",
		Arguments: map[string]interface{}{
			"gpuTypes":    []interface{}{"h100"},
			"providers":   []interface{}{"runpod"},
			"rankingMode": "best_training_fit",
			"limit":       5,
		},
	})
	if _, rpcErr := srv.handleToolCall(raw); rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	if len(captured) != 1 || captured[0].Method != http.MethodPost || captured[0].Path != "/v1/enzan/pricing/search" {
		t.Fatalf("captured requests = %+v", captured)
	}
	if !strings.Contains(captured[0].Body, `"gpuTypes":["h100"]`) || !strings.Contains(captured[0].Body, `"providers":["runpod"]`) || !strings.Contains(captured[0].Body, `"limit":5`) {
		t.Fatalf("search request body = %s", captured[0].Body)
	}
}

func TestCallPreservingTypedBodyPassesThroughNonAPICallErrors(t *testing.T) {
	// Network/transport errors (no apiCallError, just a wrapped fmt.Errorf
	// from the http client) must bubble up unchanged — only typed
	// non-2xx bodies in preserveStatuses get rewritten to typedBodyError.
	// Without this test, a future refactor could accidentally swallow
	// transport errors as success.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Don't even respond — close the connection mid-flight.
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		_ = conn.Close()
	}))
	defer hs.Close()

	srv := &Server{client: &kaizenAPIClient{baseURL: hs.URL, apiKey: "k", httpClient: hs.Client()}}
	_, err := srv.callPreservingTypedBody(context.Background(), "POST", "/v1/enzan/pricing/refresh", nil, []int{http.StatusTooManyRequests})
	if err == nil {
		t.Fatalf("expected transport error, got nil")
	}
	var typedErr *typedBodyError
	if errors.As(err, &typedErr) {
		t.Fatalf("transport error should not be rewritten as typedBodyError, got %+v", typedErr)
	}
}

func TestHandleToolCallEnzanPricingOffersUpsertEnforcesExactlyOne(t *testing.T) {
	// Both gpu and llm set: server must NOT be hit (validation runs in MCP).
	var capturedBoth []capturedRequest
	sBoth, cleanupBoth := newPricingTestServer(t, &capturedBoth, map[string]string{})
	defer cleanupBoth()

	raw, _ := json.Marshal(toolsCallParams{
		Name: "enzan.pricing_offers_upsert",
		Arguments: map[string]interface{}{
			"gpu": map[string]interface{}{"provider": "p", "gpuType": "g", "displayName": "d", "hourlyRateUSD": 1.0},
			"llm": map[string]interface{}{"provider": "p", "model": "m", "displayName": "d", "inputCostPer1KTokensUSD": 0.0, "outputCostPer1KTokensUSD": 0.0},
		},
	})
	result, rpcErr := sBoth.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	resp, ok := result.(map[string]interface{})
	if !ok || resp["isError"] != true {
		t.Fatalf("expected tool error for both gpu+llm, got %+v", result)
	}
	errText, _ := resp["content"].([]map[string]string)
	if len(errText) > 0 && !strings.Contains(errText[0]["text"], "exactly one") {
		t.Fatalf("expected exactly-one-of error message, got %+v", errText)
	}
	if len(capturedBoth) != 0 {
		t.Fatalf("expected no HTTP request when validation rejects, got %+v", capturedBoth)
	}

	// Neither gpu nor llm set: same outcome.
	rawNone, _ := json.Marshal(toolsCallParams{
		Name:      "enzan.pricing_offers_upsert",
		Arguments: map[string]interface{}{},
	})
	resultNone, rpcErrNone := sBoth.handleToolCall(rawNone)
	if rpcErrNone != nil {
		t.Fatalf("rpc error: %+v", rpcErrNone)
	}
	respNone, _ := resultNone.(map[string]interface{})
	if respNone["isError"] != true {
		t.Fatalf("expected tool error for neither gpu nor llm, got %+v", resultNone)
	}

	// Only gpu set: must reach POST /v1/enzan/pricing/offers with gpu key.
	var capturedGPU []capturedRequest
	sGPU, cleanupGPU := newPricingTestServer(t, &capturedGPU, map[string]string{
		"POST /v1/enzan/pricing/offers": `{"status":"upserted","gpu":{"id":"x"}}`,
	})
	defer cleanupGPU()
	rawGPU, _ := json.Marshal(toolsCallParams{
		Name: "enzan.pricing_offers_upsert",
		Arguments: map[string]interface{}{
			"gpu": map[string]interface{}{"provider": "p", "gpuType": "g", "displayName": "d", "hourlyRateUSD": 1.0},
		},
	})
	if _, rpcErr := sGPU.handleToolCall(rawGPU); rpcErr != nil {
		t.Fatalf("rpc error: %+v", rpcErr)
	}
	if len(capturedGPU) != 1 || capturedGPU[0].Path != "/v1/enzan/pricing/offers" {
		t.Fatalf("expected single POST to /v1/enzan/pricing/offers, got %+v", capturedGPU)
	}
	if !strings.Contains(capturedGPU[0].Body, `"gpu"`) || strings.Contains(capturedGPU[0].Body, `"llm"`) {
		t.Fatalf("expected request body to contain gpu but not llm, got %s", capturedGPU[0].Body)
	}
}

func serveForTest(t *testing.T, s *Server, input io.Reader) (string, error) {
	t.Helper()
	var output bytes.Buffer
	s.reader = bufio.NewReader(input)
	s.writer = bufio.NewWriter(&output)
	s.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	err := s.Serve()
	return output.String(), err
}

func TestServeInvalidRequestsDoNotInvokeTools(t *testing.T) {
	const call = `"method":"tools/call","params":{"name":"sozo.schemas"}`
	cases := []struct {
		name, input, id string
		code            int
	}{
		{"not JSON", "not json", "null", -32700},
		{"truncated JSON", `{"jsonrpc":"2.0","id":1,`, "null", -32700},
		{"invalid UTF-8", "{\"jsonrpc\":\"2.0\",\"id\":\"\xff\"," + call + "}", "null", -32700},
		{"empty batch", `[]`, "null", -32600},
		{"batch", `[{"jsonrpc":"2.0","id":1,` + call + `}]`, "null", -32600},
		{"number", `1`, "null", -32600},
		{"string", `"x"`, "null", -32600},
		{"null", `null`, "null", -32600},
		{"wrong method type", `{"jsonrpc":"2.0","method":123,"id":9007199254740993}`, "9007199254740993", -32600},
		{"wrong version", `{"jsonrpc":"1.0","id":"request",` + call + `}`, `"request"`, -32600},
		{"missing version", `{"id":0,` + call + `}`, "0", -32600},
		{"missing method", `{"jsonrpc":"2.0","id":""}`, `""`, -32600},
		{"response object", `{"jsonrpc":"2.0","id":1,"result":{}}`, "1", -32600},
		{"malformed notification", `{"jsonrpc":"1.0",` + call + `}`, "null", -32600},
	}
	for _, id := range []string{`null`, `true`, `false`, `1.5`, `1e-3`, `1.0000000000000001`, `9007199254740993.1`, `{}`, `[]`, fmt.Sprintf("0e%d", testMessageLimit+1), fmt.Sprintf("0e-%d", testMessageLimit+1), `0e999999999999999999999999`, `0e-999999999999999999999999`} {
		cases = append(cases, struct {
			name, input, id string
			code            int
		}{"invalid ID " + id, `{"jsonrpc":"2.0","id":` + id + `,` + call + `}`, "null", -32600})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured []capturedRequest
			s, cleanup := newPricingTestServer(t, &captured, nil)
			defer cleanup()
			output, err := serveForTest(t, s, strings.NewReader(tc.input+"\n"+`{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			message := "invalid request"
			if tc.code == -32700 {
				message = "parse error"
			}
			want := fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":%d,\"message\":%q}}\n", tc.id, tc.code, message) + "{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{}}\n"
			if output != want {
				t.Fatalf("got %q, want %q", output, want)
			}
			if len(captured) != 0 {
				t.Fatalf("invalid message invoked tools: %+v", captured)
			}
		})
	}
}

func TestServePreservesExactIDs(t *testing.T) {
	for _, id := range []string{`9007199254740993`, `0`, `-1`, `""`, `"1"`, `"\u0061"`, `1`, `1.0`, `1e3`, `1E+3`, `1000e-3`, `-0.0`, fmt.Sprintf("0e-%d", testMessageLimit), fmt.Sprintf("0e%d", testMessageLimit)} {
		t.Run(id, func(t *testing.T) {
			input := `{"jsonrpc":"2.0","id":` + id + `,"method":"ping"}`
			output, err := serveForTest(t, &Server{}, strings.NewReader(input))
			if err != nil {
				t.Fatal(err)
			}
			want := `{"jsonrpc":"2.0","id":` + id + `,"result":{}}` + "\n"
			if output != want {
				t.Fatalf("got %q, want %q", output, want)
			}
		})
	}
}

func TestServeNotificationsDoNotInvokeTools(t *testing.T) {
	var captured []capturedRequest
	s, cleanup := newPricingTestServer(t, &captured, nil)
	defer cleanup()
	input := `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"sozo.schemas"}}` + "\n"
	for _, method := range []string{"notifications/initialized", "notifications/cancelled", "initialized", "unknown"} {
		input += fmt.Sprintf("{\"jsonrpc\":\"2.0\",\"method\":%q}\n", method)
	}
	output, err := serveForTest(t, s, strings.NewReader(input))
	if err != nil || output != "" || len(captured) != 0 {
		t.Fatalf("notifications: output %q, error %v, upstream calls %+v", output, err, captured)
	}
}

func TestServeInitializeSupportedProtocol(t *testing.T) {
	for _, requested := range []string{"2025-06-18", "2024-11-05", "1999-01-01"} {
		t.Run(requested, func(t *testing.T) {
			input := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q}}`, requested)
			output, err := serveForTest(t, &Server{}, strings.NewReader(input))
			if err != nil {
				t.Fatal(err)
			}
			var response struct {
				Result struct {
					ProtocolVersion string `json:"protocolVersion"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(output), &response); err != nil {
				t.Fatal(err)
			}
			if response.Result.ProtocolVersion != "2025-06-18" {
				t.Fatalf("unexpected protocol version %q", response.Result.ProtocolVersion)
			}
		})
	}
}

func TestServeOversizeTerminates(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n", ""} {
		input := strings.Repeat("x", testMessageLimit+1) + ending
		if ending != "" {
			input += `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
		}
		output, err := serveForTest(t, &Server{}, strings.NewReader(input))
		if !errors.Is(err, errMessageTooLarge) {
			t.Fatalf("expected terminal oversize error, got %v", err)
		}
		want := "{\"jsonrpc\":\"2.0\",\"id\":null,\"error\":{\"code\":-32600,\"message\":\"invalid request\"}}\n"
		if output != want {
			t.Fatalf("expected only oversize response, got %q", output)
		}
	}
}

func TestServeDispatchResponseShape(t *testing.T) {
	var captured []capturedRequest
	s, cleanup := newPricingTestServer(t, &captured, map[string]string{"GET /v1/sozo/schemas": `{"schemas":[]}`})
	defer cleanup()
	input := "\n \t\r\n" + `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sozo.schemas"}}` + "\n\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"unknown-tool"}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"unknown-method"}`
	output, err := serveForTest(t, s, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(lines) != 3 || len(captured) != 1 {
		t.Fatalf("expected three responses and one upstream call: %q, %+v", output, captured)
	}
	var success map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lines[0]), &success); err != nil {
		t.Fatal(err)
	}
	if success["result"] == nil || success["error"] != nil {
		t.Fatalf("unexpected success shape: %s", lines[0])
	}
	var result map[string]interface{}
	if err := json.Unmarshal(success["result"], &result); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(result["structuredContent"], map[string]interface{}{"schemas": []interface{}{}}) {
		t.Fatalf("unexpected tool result: %#v", result)
	}
	for i, want := range []string{
		`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"unknown tool","data":"unknown-tool"}}`,
		`{"jsonrpc":"2.0","id":3,"error":{"code":-32601,"message":"method not found","data":"unknown-method"}}`,
	} {
		if lines[i+1] != want {
			t.Fatalf("got %q, want %q", lines[i+1], want)
		}
	}
}

func TestServeReadError(t *testing.T) {
	wantErr := errors.New("read failed")
	output, err := serveForTest(t, &Server{}, iotest.ErrReader(wantErr))
	if !errors.Is(err, wantErr) || output != "" {
		t.Fatalf("got output %q, error %v", output, err)
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsMalformedClarification(t *testing.T) {
	var captured []capturedRequest
	s, cleanup := newPricingTestServer(t, &captured, map[string]string{
		"POST /v1/akuma/queries/interactive": `{"status":"needs_clarification","clarification":{"question":"Which window?","options":[{"id":"7d","label":"Seven days"},{"id":"30d","label":"Thirty days"}],"expiresAt":"2030-01-01T00:00:00Z"}}`,
	})
	defer cleanup()
	result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"akuma.query_interactive","arguments":{"dialect":"postgres","prompt":"show usage"}}`))
	if rpcErr != nil {
		t.Fatalf("unexpected rpc error: %+v", rpcErr)
	}
	response := result.(map[string]interface{})
	if response["isError"] != true || response["content"].([]map[string]string)[0]["text"] != "interactive query needs_clarification response missing clarificationToken" {
		t.Fatalf("malformed clarification must be a tool error: %#v", response)
	}
}

func TestHandleToolCallAkumaQueryInteractiveNonJSONResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		preserved  bool
	}{
		{"HTML 503", "<html>private diagnostic</html>", 503, true},
		{"HTML 502", "<html>private diagnostic</html>", 502, false},
		{"null 503", "null", 503, true},
		{"array 503", "[]", 503, true},
		{"partial object 503", `{"error":"private diagnostic",`, 503, true},
		{"empty 503", "", 503, true},
		{"HTML 200", "<html>private diagnostic</html>", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer api.Close()
			s := &Server{client: &kaizenAPIClient{baseURL: api.URL, apiKey: "test", httpClient: api.Client()}}
			result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"akuma.query_interactive","arguments":{"dialect":"postgres","prompt":"show usage"}}`))
			if rpcErr != nil {
				t.Fatalf("unexpected rpc error: %+v", rpcErr)
			}
			response := result.(map[string]interface{})
			if response["isError"] != true {
				t.Fatalf("expected tool error: %#v", response)
			}
			text := response["content"].([]map[string]string)[0]["text"]
			if tc.status == 200 {
				if !strings.HasPrefix(text, "failed to decode response:") {
					t.Fatalf("expected decode error, got %q", text)
				}
			} else {
				want := fmt.Sprintf("Kaizen API request failed (status=%d)", tc.status)
				if tc.preserved {
					want += ":\n{}"
				}
				if text != want {
					t.Fatalf("got %q, want %q", text, want)
				}
			}
			structured, present := response["structuredContent"]
			if tc.preserved {
				if !present || !reflect.DeepEqual(structured, map[string]interface{}{}) {
					t.Fatalf("expected empty structured object, got %#v", structured)
				}
			} else if present {
				t.Fatalf("unexpected structuredContent: %#v", structured)
			}
			encoded, err := json.Marshal(response)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(encoded, []byte("private diagnostic")) || strings.Contains(text, "<html>") {
				t.Fatalf("raw body leaked into result: %s", encoded)
			}
		})
	}
}

func callAkumaQueryInteractiveFixture(t *testing.T, body string) map[string]interface{} {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer api.Close()
	s := &Server{client: &kaizenAPIClient{baseURL: api.URL, apiKey: "test", httpClient: api.Client()}}
	raw, err := json.Marshal(toolsCallParams{
		Name:      "akuma.query_interactive",
		Arguments: map[string]interface{}{"dialect": "postgres", "prompt": "count active orders", "mode": "sql-and-results"},
	})
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	result, rpcErr := s.handleToolCall(raw)
	if rpcErr != nil {
		t.Fatalf("expected no rpc error, got %+v", rpcErr)
	}
	response, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("expected result map, got %T", result)
	}
	return response
}

func TestHandleToolCallAkumaQueryInteractiveAbstained(t *testing.T) {
	// Owner mode keeps both arrays in the text and structured response.
	response := callAkumaQueryInteractiveFixture(t, `{
		"status":"abstained",
		"confirmedSemantics":[],
		"driftedSemantics":[
			{"id":"d1","version":2,"target":{"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code"},"reason":"lookup_data_drifted"},
			{"id":"d2","reason":"batch_limit_exceeded"}
		]
	}`)
	if _, present := response["isError"]; present {
		t.Fatalf("expected isError to be absent, got %#v", response["isError"])
	}
	content, ok := response["structuredContent"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected structured content, got %#v", response["structuredContent"])
	}
	if content["status"] != "abstained" {
		t.Fatalf("unexpected status: %#v", content["status"])
	}
	if _, ok := content["result"]; ok {
		t.Fatalf("abstained must carry no result, got %#v", content)
	}
	wantConfirmed := []interface{}{}
	wantDrifted := []interface{}{
		map[string]interface{}{"id": "d1", "version": float64(2), "target": map[string]interface{}{"sourceSchema": "public", "sourceTable": "orders", "sourceColumn": "status_code"}, "reason": "lookup_data_drifted"},
		map[string]interface{}{"id": "d2", "reason": "batch_limit_exceeded"},
	}
	if !reflect.DeepEqual(content["confirmedSemantics"], wantConfirmed) || !reflect.DeepEqual(content["driftedSemantics"], wantDrifted) {
		t.Fatalf("structured arrays changed: %#v %#v", content["confirmedSemantics"], content["driftedSemantics"])
	}
	textContent, ok := response["content"].([]map[string]string)
	if !ok || len(textContent) != 1 {
		t.Fatalf("expected one text content item, got %#v", response["content"])
	}
	var decodedText map[string]interface{}
	if err := json.Unmarshal([]byte(textContent[0]["text"]), &decodedText); err != nil {
		t.Fatalf("text content is not the envelope: %v", err)
	}
	if !reflect.DeepEqual(decodedText, content) {
		t.Fatalf("text and structured content differ: %#v vs %#v", decodedText, content)
	}
}

func TestHandleToolCallAkumaQueryInteractivePreservesConfirmedSemantics(t *testing.T) {
	response := callAkumaQueryInteractiveFixture(t, `{
		"status":"completed",
		"result":{"sql":"SELECT 1"},
		"confirmedSemantics":[{"id":"c1","version":3,"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code","proofKind":"proven_join","confirmedBy":"u1","confirmedAt":"2026-12-01T00:00:00Z","promotionRecordDigest":"sha256:p"}],
		"driftedSemantics":[]
	}`)
	if _, present := response["isError"]; present {
		t.Fatalf("expected isError to be absent, got %#v", response["isError"])
	}
	content := response["structuredContent"].(map[string]interface{})
	confirmed, ok := content["confirmedSemantics"].([]interface{})
	if !ok || len(confirmed) != 1 || confirmed[0].(map[string]interface{})["proofKind"] != "proven_join" {
		t.Fatalf("confirmedSemantics=%#v", content["confirmedSemantics"])
	}
}

func TestValidateAkumaInteractiveInlineProofs(t *testing.T) {
	for _, proof := range []string{"proven_inline_case", "proven_inline_case_and_literal"} {
		var body map[string]interface{}
		err := json.Unmarshal([]byte(`{
			"status":"completed","result":{"sql":"SELECT 1"},
			"confirmedSemantics":[{"id":"c1","version":3,"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code",
				"proofKind":"`+proof+`","confirmedBy":"u1","confirmedAt":"2026-12-01T00:00:00Z","promotionRecordDigest":"sha256:p"}],
			"driftedSemantics":[{"reason":"unmapped_source_code"}]
		}`), &body)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateAkumaInteractiveResponse(body); err != nil {
			t.Errorf("%s: %v", proof, err)
		}
	}
}

func TestValidateAkumaDriftedTargetKind(t *testing.T) {
	for members, valid := range map[string]bool{
		``: true, `"kind":"lookup_table",`: true, `"kind":"inline_dictionary",`: true,
		`"kind":null,`: false, `"kind":"",`: false, `"kind":"other",`: false,
		`"kind":"inline_dictionary","categoryOrScope":null,`: false,
		`"kind":"inline_dictionary","categoryOrScope":"x",`:  false,
	} {
		var body map[string]interface{}
		if err := json.Unmarshal([]byte(`{"driftedSemantics":[{"reason":"schema_drifted","target":{`+members+
			`"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code"}}]}`), &body); err != nil {
			t.Fatal(err)
		}
		if err := validateAkumaConfirmedDecodeArrays(body); (err == nil) != valid {
			t.Errorf("drift target %q valid=%t, error=%v", members, valid, err)
		}
	}
}

func TestHandleToolCallAkumaQueryInteractiveRejectsMalformedConfirmedDecodeArrays(t *testing.T) {
	envelopes := map[string]string{
		"completed": `"status":"completed","result":{"sql":"SELECT 1"}`,
		"rejected":  `"status":"rejected","result":{"sql":"","error":"refused"}`,
		"abstained": `"status":"abstained"`,
	}
	members := map[string]string{
		`"confirmedSemantics":"none"`:        "interactive query response confirmedSemantics must be an array",
		`"confirmedSemantics":{}`:            "interactive query response confirmedSemantics must be an array",
		`"confirmedSemantics":[1]`:           "interactive query response confirmedSemantics entries must be objects",
		`"confirmedSemantics":[null]`:        "interactive query response confirmedSemantics entries must be objects",
		`"driftedSemantics":7`:               "interactive query response driftedSemantics must be an array",
		`"driftedSemantics":["mac_invalid"]`: "interactive query response driftedSemantics entries must be objects",
		// R2: every confirmed claim is complete; every drift well-formed.
		`"confirmedSemantics":[{"id":"c1"}]`: "interactive query response confirmedSemantics entry incomplete",
		`"confirmedSemantics":[{}]`:          "interactive query response confirmedSemantics entry incomplete",
		`"confirmedSemantics":[{"id":"c1","version":1.5,"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code","proofKind":"proven_join","confirmedBy":"u1","confirmedAt":"2026-12-01T00:00:00Z","promotionRecordDigest":"sha256:p"}]`: "interactive query response confirmedSemantics entry incomplete",
		`"driftedSemantics":[{}]`:                                                                                 "interactive query response driftedSemantics entry malformed",
		`"driftedSemantics":[{"id":"","reason":"mac_invalid"}]`:                                                   "interactive query response driftedSemantics entry malformed",
		`"driftedSemantics":[{"reason":"mac_invalid","version":true}]`:                                            "interactive query response driftedSemantics entry malformed",
		`"driftedSemantics":[{"reason":"mac_invalid","target":{"sourceSchema":"public","sourceTable":"orders"}}]`: "interactive query response driftedSemantics entry malformed",
	}
	for status, envelope := range envelopes {
		for member, want := range members {
			t.Run(status+"/"+member, func(t *testing.T) {
				response := callAkumaQueryInteractiveFixture(t, `{`+envelope+`,`+member+`}`)
				if isError, _ := response["isError"].(bool); !isError {
					t.Fatalf("expected isError, got %#v", response)
				}
				textContent := response["content"].([]map[string]string)
				if textContent[0]["text"] != want {
					t.Fatalf("text=%q want %q", textContent[0]["text"], want)
				}
				if _, ok := response["structuredContent"]; ok {
					t.Fatalf("malformed envelope must not pass through: %#v", response["structuredContent"])
				}
			})
		}
	}
	confirmed := `[{"id":"c1","version":1,"sourceSchema":"public","sourceTable":"orders","sourceColumn":"status_code","proofKind":"proven_join","confirmedBy":"u1","confirmedAt":"2026-12-01T00:00:00Z","promotionRecordDigest":"sha256:p"}]`
	for body, want := range map[string]string{
		`{"status":"abstained","result":{"sql":"SELECT 1"},"confirmedSemantics":[],"driftedSemantics":[]}`: "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","rows":[{"n":1}],"warnings":["w"]}}`:                     "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","explanation":"counts","warnings":["w"]}}`:               "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":""}}`:                                                       "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":"SELECT 1"}`:                                                       "interactive query response result must be an object",
		`{"status":"abstained","confirmedSemantics":` + confirmed + `,"driftedSemantics":[]}`:              "interactive query abstained response must not include confirmedSemantics",
		`{"status":"abstained","clarification":{"clarificationToken":"t"}}`:                                "interactive query abstained response must not include clarification or provenance",
		`{"status":"abstained","provenance":{"provenanceFidelity":"full"}}`:                                "interactive query abstained response must not include clarification or provenance",
		// R3: the placeholder is exactly {sql:"",warnings:[...]}; clarification
		// and provenance are refused even when null; rejected carries no claim.
		`{"status":"abstained","result":{"sql":"","warnings":["w"],"answer":"leaked"}}`: "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"SQL":"SELECT 1","sql":"","warnings":["w"]}}`:  "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","warnings":["w"],"error":""}}`:        "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"warnings":["w"]}}`:                            "interactive query abstained response must not include an answer",
		`{"status":"abstained","clarification":null}`:                                   "interactive query abstained response must not include clarification or provenance",
		`{"status":"abstained","provenance":null}`:                                      "interactive query abstained response must not include clarification or provenance",
		// Two-key results that are still not the placeholder: answer SQL, null
		// SQL, empty warnings, and a blank or null warning.
		`{"status":"abstained","result":{"sql":"SELECT 1","warnings":["w"]}}`:                                "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":null,"warnings":["w"]}}`:                                      "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","warnings":[]}}`:                                           "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","warnings":[" "]}}`:                                        "interactive query abstained response must not include an answer",
		`{"status":"abstained","result":{"sql":"","warnings":[null]}}`:                                       "interactive query abstained response must not include an answer",
		`{"status":"rejected","result":{"sql":"","error":"refused"},"confirmedSemantics":` + confirmed + `}`: "interactive query rejected response must not include confirmedSemantics",
	} {
		response := callAkumaQueryInteractiveFixture(t, body)
		if isError, _ := response["isError"].(bool); !isError {
			t.Fatalf("%s must be a tool error, got %#v", body, response)
		}
		if text := response["content"].([]map[string]string)[0]["text"]; text != want {
			t.Fatalf("%s: text=%q want %q", body, text, want)
		}
		if _, ok := response["structuredContent"]; ok {
			t.Fatalf("%s must not pass through: %#v", body, response["structuredContent"])
		}
	}

	// A future status keeps forward-compatible passthrough of reshaped arrays.
	future := callAkumaQueryInteractiveFixture(t, `{"status":"deferred","confirmedSemantics":"reshaped"}`)
	content, ok := future["structuredContent"].(map[string]interface{})
	if !ok || content["confirmedSemantics"] != "reshaped" {
		t.Fatalf("future status must pass through raw arrays, got %#v", future)
	}
}

func TestToolDefinitionsDocumentAbstainedAndHTTPOnlyConfirmedDecodes(t *testing.T) {
	var description string
	for _, tool := range toolDefinitions() {
		if strings.Contains(strings.ToLower(tool.Name), "confirmed") || strings.Contains(strings.ToLower(tool.Name), "decode") {
			t.Fatalf("confirmed-decode management is HTTP-only; unexpected MCP tool %q", tool.Name)
		}
		if tool.Name == "akuma.query_interactive" {
			description = tool.Description
		}
	}
	for _, want := range []string{
		"completed | needs_clarification | rejected | abstained",
		"abstained (only when confirmed decodes were enabled when the query executed; a clarification replay can return it after the flag changes) is also a normal result without isError",
		"Its only result is an oversized clarification replay's warning-only placeholder (empty sql plus truncation warnings), which is also a normal result.",
		"When enabled at execution, completed, rejected and abstained envelopes carry value-free confirmedSemantics and driftedSemantics arrays.",
		"Confirmed-decode management (check, confirm, revoke, list) is HTTP-only and has no MCP tool.",
	} {
		if !strings.Contains(description, want) {
			t.Fatalf("akuma.query_interactive description missing %q:\n%s", want, description)
		}
	}
}

func TestHandleToolCallAkumaQueryInteractiveAbstainedOversizedReplay(t *testing.T) {
	// The backend's oversized abstained replay (empty SQL plus the truncation
	// warning, no arrays) and a null result are normal results.
	for _, body := range []string{
		// buildAkumaOversizedReplayPlaceholderWithSQL("abstained", "", 1048577):
		// one byte over the 1 MiB replay cap, as json.Marshal writes it.
		`{"status":"abstained","result":{"sql":"","warnings":["result too large for idempotent replay (1048577 bytes \u003e 1048576-byte cap); the original consume returned the full result, but replays preserve only the SQL — re-execute it directly to recover the rows."]}}`,
		`{"status":"abstained","result":null,"confirmedSemantics":[],"driftedSemantics":[]}`,
	} {
		response := callAkumaQueryInteractiveFixture(t, body)
		if _, present := response["isError"]; present {
			t.Fatalf("%s: expected isError to be absent, got %#v", body, response)
		}
		content, ok := response["structuredContent"].(map[string]interface{})
		if !ok || content["status"] != "abstained" {
			t.Fatalf("%s: structuredContent=%#v", body, response["structuredContent"])
		}
	}
}
