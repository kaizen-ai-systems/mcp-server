package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Server struct {
	reader *bufio.Reader
	writer *bufio.Writer
	logger *slog.Logger
	client *kaizenAPIClient
}

const interactiveTool = "akuma.query_interactive"

func (s *Server) tenantOnly() bool {
	return s.client != nil && strings.HasPrefix(strings.TrimSpace(s.client.apiKey), "kzt_v1.")
}

func (s *Server) tools() []toolDefinition {
	tools := toolDefinitions()
	if !s.tenantOnly() {
		return tools
	}
	for _, tool := range tools {
		if tool.Name == interactiveTool {
			tool.Description = "Ask a question about your organization's data. Supply a prompt and the dialect of your data source: postgres, or mysql for MySQL and MariaDB. The server fixes the source and enforces tenant isolation. If the server abstains, present no answer."
			props := tool.InputSchema["properties"].(map[string]interface{})
			delete(props, "sourceId")
			delete(props, "guardrails")
			delete(props, "maxRows")
			props["dialect"] = map[string]interface{}{"type": "string", "enum": []string{"postgres", "mysql"}}
			for _, shape := range tool.InputSchema["anyOf"].([]map[string]interface{}) {
				if required := shape["required"].([]string); !slices.Contains(required, "dialect") {
					shape["required"] = append(required, "dialect")
				}
			}
			return []toolDefinition{tool}
		}
	}
	return []toolDefinition{}
}

func NewServer() *Server {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	return &Server{
		reader: bufio.NewReader(os.Stdin),
		writer: bufio.NewWriter(os.Stdout),
		logger: logger,
		client: newKaizenAPIClient(),
	}
}

func (s *Server) Serve() error {
	for {
		payload, err := readMessage(s.reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			if errors.Is(err, errMessageTooLarge) {
				if writeErr := writeMessage(s.writer, jsonRPCResponse{
					JSONRPC: "2.0",
					Error:   &jsonRPCError{Code: -32600, Message: "invalid request"},
				}); writeErr != nil {
					return fmt.Errorf("failed to write response: %w", writeErr)
				}
			}
			return fmt.Errorf("failed to read message: %w", err)
		}

		req, rpcErr := decodeRequest(payload)
		if rpcErr != nil {
			s.logger.Warn("invalid json-rpc payload", "code", rpcErr.Code)
			if err := writeMessage(s.writer, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Error: rpcErr}); err != nil {
				return fmt.Errorf("failed to write response: %w", err)
			}
			continue
		}

		if len(req.ID) == 0 {
			continue
		}

		var result interface{}

		switch req.Method {
		case "initialize":
			result = map[string]interface{}{
				"protocolVersion": protocol,
				"capabilities": map[string]interface{}{
					"tools": map[string]interface{}{},
				},
				"serverInfo": map[string]string{
					"name":    serverName,
					"version": serverVersion,
				},
			}
		case "ping":
			result = map[string]interface{}{}
		case "tools/list":
			result = map[string]interface{}{"tools": s.tools()}
		case "tools/call":
			result, rpcErr = s.handleToolCall(req.Params)
		default:
			rpcErr = &jsonRPCError{Code: -32601, Message: "method not found", Data: req.Method}
		}

		resp := jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  result,
			Error:   rpcErr,
		}
		if err := writeMessage(s.writer, resp); err != nil {
			return fmt.Errorf("failed to write response: %w", err)
		}
	}
}

func decodeRequest(payload []byte) (jsonRPCRequest, *jsonRPCError) {
	var req jsonRPCRequest
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return req, &jsonRPCError{Code: -32700, Message: "parse error"}
	}
	err := json.Unmarshal(payload, &req)
	if len(req.ID) != 0 && !validRequestID(req.ID) {
		req.ID = nil
		return req, &jsonRPCError{Code: -32600, Message: "invalid request"}
	}
	if err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		return req, &jsonRPCError{Code: -32600, Message: "invalid request"}
	}
	return req, nil
}

// validRequestID receives a JSON-valid token. Bound the exponent before Rat
// can allocate its power of ten; the input limit already bounds the mantissa.
func validRequestID(raw json.RawMessage) bool {
	if raw[0] == '"' {
		return true
	}
	if raw[0] != '-' && (raw[0] < '0' || raw[0] > '9') {
		return false
	}
	token := string(raw)
	if i := strings.IndexAny(token, "eE"); i >= 0 {
		exponent := strings.TrimLeft(token[i+1:], "+-")
		magnitude, err := strconv.ParseUint(exponent, 10, 64)
		if err != nil || magnitude > maxMessageBytes {
			return false
		}
	}
	value, ok := new(big.Rat).SetString(token)
	return ok && value.IsInt()
}

func (s *Server) handleToolCall(raw json.RawMessage) (interface{}, *jsonRPCError) {
	var params toolsCallParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return nil, &jsonRPCError{Code: -32602, Message: "invalid tool call params", Data: err.Error()}
	}
	if s.tenantOnly() {
		if params.Name != interactiveTool {
			return nil, &jsonRPCError{Code: -32602, Message: "tool unavailable"}
		}
		for _, name := range []string{"sourceId", "guardrails", "maxRows"} {
			if _, supplied := params.Arguments[name]; supplied {
				return nil, &jsonRPCError{Code: -32602, Message: "query override unavailable"}
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var (
		data map[string]interface{}
		err  error
	)

	switch params.Name {
	case "akuma.query":
		data, err = s.callAkumaQuery(ctx, params.Arguments)
	case "akuma.query_interactive":
		data, err = s.callAkumaQueryInteractive(ctx, params.Arguments)
	case "akuma.explain":
		data, err = s.callAkumaExplain(ctx, params.Arguments)
	case "akuma.schema":
		data, err = s.callAkumaSchema(ctx, params.Arguments)
	case "enzan.summary":
		data, err = s.callEnzanSummary(ctx, params.Arguments)
	case "enzan.costs_by_model":
		data, err = s.callEnzanCostsByModel(ctx, params.Arguments)
	case "enzan.routing":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/routing", nil)
	case "enzan.set_routing":
		data, err = s.callEnzanSetRouting(ctx, params.Arguments)
	case "enzan.routing_savings":
		data, err = s.callEnzanRoutingSavings(ctx, params.Arguments)
	case "enzan.pricing_models":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/pricing/models", nil)
	case "enzan.set_model_pricing":
		data, err = s.callEnzanSetModelPricing(ctx, params.Arguments)
	case "enzan.pricing_gpus":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/pricing/gpus", nil)
	case "enzan.pricing_search":
		data, err = s.client.call(ctx, "POST", "/v1/enzan/pricing/search", params.Arguments)
	case "enzan.set_gpu_pricing":
		data, err = s.callEnzanSetGPUPricing(ctx, params.Arguments)
	case "enzan.pricing_refresh_trigger":
		// Preserve 429 {status:"dropped",triggeredBy:...} body so MCP
		// callers can branch on the typed shape, matching the SDK contract.
		data, err = s.callPreservingTypedBody(ctx, "POST", "/v1/enzan/pricing/refresh", nil, []int{http.StatusTooManyRequests})
	case "enzan.pricing_refresh_log":
		data, err = s.callEnzanPricingRefreshLog(ctx, params.Arguments)
	case "enzan.pricing_providers":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/pricing/providers", nil)
	case "enzan.pricing_offers_upsert":
		data, err = s.callEnzanPricingOffersUpsert(ctx, params.Arguments)
	case "enzan.optimize":
		data, err = s.callEnzanOptimize(ctx, params.Arguments)
	case "enzan.alerts":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/alerts", nil)
	case "enzan.create_alert":
		data, err = s.callEnzanCreateAlert(ctx, params.Arguments)
	case "enzan.update_alert":
		data, err = s.callEnzanUpdateAlert(ctx, params.Arguments)
	case "enzan.delete_alert":
		data, err = s.callEnzanDeleteAlert(ctx, params.Arguments)
	case "enzan.alert_events":
		data, err = s.callEnzanAlertEvents(ctx, params.Arguments)
	case "enzan.alert_deliveries":
		data, err = s.callEnzanAlertDeliveries(ctx, params.Arguments)
	case "enzan.alert_endpoints":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/alerts/endpoints", nil)
	case "enzan.create_alert_endpoint":
		data, err = s.callEnzanCreateAlertEndpoint(ctx, params.Arguments)
	case "enzan.update_alert_endpoint":
		data, err = s.callEnzanUpdateAlertEndpoint(ctx, params.Arguments)
	case "enzan.delete_alert_endpoint":
		data, err = s.callEnzanDeleteAlertEndpoint(ctx, params.Arguments)
	case "enzan.chat":
		data, err = s.callEnzanChat(ctx, params.Arguments)
	case "enzan.burn":
		data, err = s.client.call(ctx, "GET", "/v1/enzan/burn", nil)
	case "sozo.generate":
		data, err = s.callSozoGenerate(ctx, params.Arguments)
	case "sozo.schemas":
		data, err = s.client.call(ctx, "GET", "/v1/sozo/schemas", nil)
	default:
		return nil, &jsonRPCError{Code: -32602, Message: "unknown tool", Data: params.Name}
	}

	if err != nil {
		// typedBodyError carries a meaningful response body alongside a
		// transport failure status or semantic failure state. Thread BOTH
		// signals: isError=true so generic MCP clients see the failure,
		// AND structuredContent with the typed body so callers that want
		// to branch on the body shape can read it directly.
		var typedErr *typedBodyError
		if errors.As(err, &typedErr) {
			pretty, _ := json.MarshalIndent(typedErr.Body, "", "  ")
			return map[string]interface{}{
				"content":           []map[string]string{{"type": "text", "text": fmt.Sprintf("%s:\n%s", typedErr.Error(), pretty)}},
				"structuredContent": typedErr.Body,
				"isError":           true,
			}, nil
		}
		return map[string]interface{}{
			"content": []map[string]string{{"type": "text", "text": err.Error()}},
			"isError": true,
		}, nil
	}

	pretty, _ := json.MarshalIndent(data, "", "  ")
	return map[string]interface{}{
		"content":           []map[string]string{{"type": "text", "text": string(pretty)}},
		"structuredContent": data,
	}, nil
}

func (s *Server) callAkumaQuery(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	payload, err := buildAkumaQueryPayload(args)
	if err != nil {
		return nil, err
	}
	return s.client.call(ctx, http.MethodPost, "/v1/akuma/query", payload)
}

func (s *Server) callAkumaQueryInteractive(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	clarificationToken, _ := args["clarificationToken"].(string)
	optionID, _ := args["optionId"].(string)
	idempotencyKey, _ := args["idempotencyKey"].(string)
	consume := strings.TrimSpace(clarificationToken) != ""

	// The dialect selects the checker the receipt must name, so a tenant call
	// always states it, consumes included. The API matches it to the source.
	dialect, _ := args["dialect"].(string)
	if s.tenantOnly() {
		dialect = strings.ToLower(strings.TrimSpace(dialect))
		if dialect != "postgres" && dialect != "mysql" {
			return nil, errors.New("dialect must be postgres or mysql")
		}
		args["dialect"] = dialect
	}

	var (
		payload map[string]interface{}
		headers map[string]string
		err     error
	)
	if consume {
		// Consume request: dialect/prompt are not required (the persisted token
		// owns those); validation here mirrors the API server's enforcement so
		// MCP callers get a coherent error before the network round-trip.
		if strings.TrimSpace(optionID) == "" {
			return nil, fmt.Errorf("optionId is required when clarificationToken is set")
		}
		if strings.TrimSpace(idempotencyKey) == "" {
			return nil, fmt.Errorf("idempotencyKey is required when clarificationToken is set")
		}
		payload = map[string]interface{}{
			"clarificationToken": clarificationToken,
			"optionId":           optionID,
		}
		if s.tenantOnly() {
			payload["dialect"] = dialect
		}
		headers = map[string]string{"Idempotency-Key": idempotencyKey}
	} else {
		// Fresh query path: idempotencyKey/optionId are not allowed without a
		// token (server returns 400 too, but catching here gives a better
		// error message and avoids a wasted call).
		if strings.TrimSpace(optionID) != "" {
			return nil, fmt.Errorf("optionId is only valid with a clarificationToken")
		}
		if strings.TrimSpace(idempotencyKey) != "" {
			return nil, fmt.Errorf("idempotencyKey is only valid with a clarificationToken")
		}
		payload, err = buildAkumaQueryPayload(args)
		if err != nil {
			return nil, err
		}
	}

	// Owner clients can inspect typed error bodies. Tenant clients must never
	// receive upstream diagnostics, even in the text version of a tool error.
	data, err := s.callPreservingTypedBodyWithHeaders(ctx, http.MethodPost, "/v1/akuma/queries/interactive", payload, headers, []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusMethodNotAllowed,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusGone,
		http.StatusUnprocessableEntity,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusInternalServerError,
	})
	if s.tenantOnly() {
		if err != nil {
			return nil, errors.New("tenant query failed")
		}
		return tenantInteractiveResponse(data, dialect)
	}
	if err != nil {
		return nil, err
	}
	if err := validateAkumaInteractiveResponse(data); err != nil {
		return nil, err
	}
	if data["status"] != "completed" && data["status"] != "needs_clarification" && data["status"] != "abstained" {
		return nil, &typedBodyError{Status: http.StatusOK, Body: data, Msg: fmt.Sprintf("interactive query %s", data["status"])}
	}
	return data, nil
}

// Filter once, before handleToolCall builds both text and structuredContent.
func tenantInteractiveResponse(data map[string]any, dialect string) (map[string]any, error) {
	status, _ := data["status"].(string)
	switch status {
	case "completed":
		scope, _ := data["tenantScope"].(map[string]any)
		code, hasCode := data["code"]
		if (hasCode && code != "") || !validTenantScope(scope, dialect) {
			return nil, errors.New("tenant scope could not be verified")
		}
		// Validate the full claims before removing owner-only fields.
		if err := validateAkumaInteractiveResponse(data); err != nil {
			return nil, err
		}
		claims, _ := data["confirmedSemantics"].([]any)
		for _, claim := range claims {
			entry := claim.(map[string]any)
			delete(entry, "confirmedBy")
			delete(entry, "confirmedAt")
			delete(entry, "promotionRecordDigest")
		}
		return data, nil
	case "needs_clarification":
		if err := validateAkumaInteractiveResponse(data); err != nil {
			return nil, err
		}
		return map[string]any{"status": status, "clarification": data["clarification"]}, nil
	case "abstained":
		reply := map[string]any{"status": status}
		if code, ok := data["code"].(string); ok {
			reply["code"] = code
		}
		return reply, nil
	default:
		if status != "rejected" {
			status = "unsupported"
		}
		return nil, &typedBodyError{Status: http.StatusOK, Body: map[string]any{"status": status}, Msg: "tenant query " + status}
	}
}

// validTenantScope checks a receipt against the requested dialect.
func validTenantScope(scope map[string]any, dialect string) bool {
	if scope["verified"] != true || !validTableCount(scope["scopedTables"]) || !validTableCount(scope["sharedReferenceTables"]) {
		return false
	}
	mysql := scope["checker"] == "sql_parser_mysql"
	if mysql != (dialect == "mysql") {
		return false
	}
	switch scope["mode"] {
	case "column_ast", "schema_per_tenant":
		return scope["rlsArmed"] == false && (mysql || scope["checker"] == "sql_parser_pg")
	case "column_ast_and_rls":
		return scope["rlsArmed"] == true && scope["checker"] == "sql_parser_pg+db_txn"
	default:
		return false
	}
}

func validTableCount(value any) bool {
	switch v := value.(type) {
	case float64:
		return v >= 0 && math.Trunc(v) == v
	case int:
		return v >= 0
	default:
		return false
	}
}

// nonEmptyStrings reports whether every named member is a non-blank string.
func nonEmptyStrings(entry map[string]interface{}, fields ...string) bool {
	for _, field := range fields {
		value, ok := entry[field].(string)
		if !ok || strings.TrimSpace(value) == "" {
			return false
		}
	}
	return true
}

// positiveInteger reports whether value is a JSON integer of at least 1.
func positiveInteger(value interface{}) bool {
	number, ok := value.(float64)
	return ok && number >= 1 && number == math.Trunc(number)
}

// validateAkumaConfirmedDecodeArrays requires every confirmedSemantics entry
// to carry all nine claim fields, and every driftedSemantics entry a reason
// plus a well-formed id, version and target whenever present.
func validateAkumaConfirmedDecodeArrays(data map[string]interface{}) error {
	for _, field := range []string{"confirmedSemantics", "driftedSemantics"} {
		value, present := data[field]
		if !present || value == nil {
			continue
		}
		entries, ok := value.([]interface{})
		if !ok {
			return fmt.Errorf("interactive query response %s must be an array", field)
		}
		for _, raw := range entries {
			entry, ok := raw.(map[string]interface{})
			if !ok {
				return fmt.Errorf("interactive query response %s entries must be objects", field)
			}
			if field == "confirmedSemantics" {
				if !positiveInteger(entry["version"]) || !nonEmptyStrings(entry, "id", "sourceSchema", "sourceTable", "sourceColumn",
					"proofKind", "confirmedBy", "confirmedAt", "promotionRecordDigest") {
					return fmt.Errorf("interactive query response confirmedSemantics entry incomplete")
				}
				continue
			}
			valid := nonEmptyStrings(entry, "reason")
			if entry["id"] != nil && !nonEmptyStrings(entry, "id") {
				valid = false
			}
			if entry["version"] != nil && !positiveInteger(entry["version"]) {
				valid = false
			}
			if entry["target"] != nil {
				target, ok := entry["target"].(map[string]interface{})
				if !ok || !nonEmptyStrings(target, "sourceSchema", "sourceTable", "sourceColumn") {
					valid = false
				}
				if kind, present := target["kind"]; present {
					_, scoped := target["categoryOrScope"]
					if kind != "lookup_table" && (kind != "inline_dictionary" || scoped) {
						valid = false
					}
				}
			}
			if !valid {
				return fmt.Errorf("interactive query response driftedSemantics entry malformed")
			}
		}
	}
	return nil
}

// isAkumaAbstainedReplayPlaceholder reports whether an abstained result is
// exactly the backend's oversized-replay placeholder: the two exact,
// case-sensitive keys sql (the empty string) and warnings (a non-empty array
// of non-blank strings), and no other member.
func isAkumaAbstainedReplayPlaceholder(result map[string]interface{}) bool {
	if sql, ok := result["sql"].(string); len(result) != 2 || !ok || sql != "" {
		return false
	}
	warnings, ok := result["warnings"].([]interface{})
	if !ok || len(warnings) == 0 {
		return false
	}
	for _, warning := range warnings {
		if text, ok := warning.(string); !ok || strings.TrimSpace(text) == "" {
			return false
		}
	}
	return true
}

func buildAkumaQueryPayload(args map[string]interface{}) (map[string]interface{}, error) {
	dialect, _ := args["dialect"].(string)
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(dialect) == "" {
		return nil, fmt.Errorf("dialect is required")
	}
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	payload := map[string]interface{}{
		"dialect": dialect,
		"prompt":  prompt,
	}
	if v, ok := args["mode"]; ok {
		payload["mode"] = v
	}
	if v, ok := args["maxRows"]; ok {
		payload["maxRows"] = v
	}
	if v, ok := args["sourceId"]; ok {
		payload["sourceId"] = v
	}
	if v, ok := args["guardrails"]; ok {
		payload["guardrails"] = v
	}

	return payload, nil
}

func validateAkumaInteractiveResponse(data map[string]interface{}) error {
	status, ok := data["status"].(string)
	if !ok || strings.TrimSpace(status) == "" {
		return fmt.Errorf("interactive query response missing status")
	}

	result, hasResult := data["result"]
	var resultMap map[string]interface{}
	if hasResult {
		// `result: null` is malformed for any status that uses result; allow
		// `result` to be absent entirely (e.g. needs_clarification carries
		// `clarification` instead) but never present-and-null, except on
		// abstained, which withholds the answer.
		if result == nil && status == "abstained" {
			hasResult = false
		} else {
			var ok bool
			resultMap, ok = result.(map[string]interface{})
			if !ok {
				return fmt.Errorf("interactive query response result must be an object")
			}
		}
	}
	if (status == "completed" || status == "rejected") && !hasResult {
		return fmt.Errorf("interactive query response missing result")
	}
	// Validate confirmed-decode arrays on the statuses that define them.
	if status == "completed" || status == "rejected" || status == "abstained" {
		if err := validateAkumaConfirmedDecodeArrays(data); err != nil {
			return err
		}
	}
	// The server attaches confirmed claims only to completed executions.
	if confirmed, _ := data["confirmedSemantics"].([]interface{}); len(confirmed) > 0 && status == "rejected" {
		return fmt.Errorf("interactive query rejected response must not include confirmedSemantics")
	}
	// abstained withholds the answer: no confirmed claim, clarification,
	// provenance (not even null) or answer-bearing result. Its one result is
	// the oversized-replay placeholder: exactly an empty sql plus the
	// truncation warnings.
	if status == "abstained" {
		if confirmed, _ := data["confirmedSemantics"].([]interface{}); len(confirmed) > 0 {
			return fmt.Errorf("interactive query abstained response must not include confirmedSemantics")
		}
		_, hasClarification := data["clarification"]
		_, hasProvenance := data["provenance"]
		if hasClarification || hasProvenance {
			return fmt.Errorf("interactive query abstained response must not include clarification or provenance")
		}
		if hasResult && !isAkumaAbstainedReplayPlaceholder(resultMap) {
			return fmt.Errorf("interactive query abstained response must not include an answer")
		}
	}
	if status == "rejected" {
		errorText, _ := resultMap["error"].(string)
		if strings.TrimSpace(errorText) == "" {
			return fmt.Errorf("interactive query rejected response missing error")
		}
	}
	if status == "completed" {
		errorText, _ := resultMap["error"].(string)
		if strings.TrimSpace(errorText) != "" {
			return fmt.Errorf("interactive query completed response must not include error")
		}
		// Only completed results define the shape of provenance.
		if provenance, hasProvenance := data["provenance"]; hasProvenance && provenance != nil {
			provenanceMap, ok := provenance.(map[string]interface{})
			if !ok {
				return fmt.Errorf("interactive query response provenance must be an object")
			}
			// provenanceFidelity is the load-bearing field — without it a host
			// cannot tell full from limited provenance. Distinguish missing
			// from mistyped so the error points at the actual defect.
			fidelityRaw, hasFidelity := provenanceMap["provenanceFidelity"]
			if !hasFidelity {
				return fmt.Errorf("interactive query response provenance missing provenanceFidelity")
			}
			fidelity, isString := fidelityRaw.(string)
			if !isString {
				return fmt.Errorf("interactive query response provenance provenanceFidelity must be a string")
			}
			if strings.TrimSpace(fidelity) == "" {
				return fmt.Errorf("interactive query response provenance missing provenanceFidelity")
			}
		}
	}
	if status == "needs_clarification" {
		clarification, hasClarification := data["clarification"]
		if !hasClarification {
			return fmt.Errorf("interactive query needs_clarification response missing clarification")
		}
		clarificationMap, ok := clarification.(map[string]interface{})
		if !ok {
			return fmt.Errorf("interactive query needs_clarification response clarification must be an object")
		}
		token, _ := clarificationMap["clarificationToken"].(string)
		if strings.TrimSpace(token) == "" {
			return fmt.Errorf("interactive query needs_clarification response missing clarificationToken")
		}
		question, _ := clarificationMap["question"].(string)
		if strings.TrimSpace(question) == "" {
			return fmt.Errorf("interactive query needs_clarification response missing question")
		}
		options, ok := clarificationMap["options"].([]interface{})
		if !ok || len(options) < 2 || len(options) > 4 {
			return fmt.Errorf("interactive query needs_clarification response requires 2-4 options")
		}
		for _, opt := range options {
			optMap, ok := opt.(map[string]interface{})
			if !ok {
				return fmt.Errorf("interactive query needs_clarification option must be an object")
			}
			id, _ := optMap["id"].(string)
			label, _ := optMap["label"].(string)
			if strings.TrimSpace(id) == "" || strings.TrimSpace(label) == "" {
				return fmt.Errorf("interactive query needs_clarification option missing id or label")
			}
		}
		expiresAt, _ := clarificationMap["expiresAt"].(string)
		if strings.TrimSpace(expiresAt) == "" {
			return fmt.Errorf("interactive query needs_clarification response missing expiresAt")
		}
	}

	return nil
}

func (s *Server) callEnzanCreateAlertEndpoint(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	targetURL, _ := args["targetUrl"].(string)
	if strings.TrimSpace(targetURL) == "" {
		return nil, fmt.Errorf("targetUrl is required")
	}
	payload := map[string]interface{}{
		"targetUrl": targetURL,
	}
	if signingSecret, ok := args["signingSecret"]; ok {
		payload["signingSecret"] = signingSecret
	}
	return s.client.call(ctx, "POST", "/v1/enzan/alerts/endpoints", payload)
}

func (s *Server) callEnzanSetRouting(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	enabled, ok := args["enabled"]
	if !ok {
		return nil, fmt.Errorf("enabled is required")
	}
	payload := map[string]interface{}{
		"enabled": enabled,
	}
	if value, ok := args["simple_model"]; ok {
		payload["simple_model"] = value
	}
	if value, ok := args["moderate_model"]; ok {
		payload["moderate_model"] = value
	}
	if value, ok := args["complex_model"]; ok {
		payload["complex_model"] = value
	}
	// Preserve the 403 {error, code:"plan_upgrade_required"} body so MCP
	// callers can branch on the plan gate, matching the SDK contract.
	return s.callPreservingTypedBody(ctx, "POST", "/v1/enzan/routing", payload, []int{http.StatusForbidden})
}

func (s *Server) callEnzanRoutingSavings(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	path := "/v1/enzan/routing/savings"
	if window, ok := args["window"].(string); ok && strings.TrimSpace(window) != "" {
		path += "?window=" + url.QueryEscape(window)
	}
	return s.client.call(ctx, "GET", path, nil)
}

func (s *Server) callEnzanCreateAlert(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	name, _ := args["name"].(string)
	alertType, _ := args["type"].(string)
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("name is required")
	}
	if strings.TrimSpace(alertType) == "" {
		return nil, fmt.Errorf("type is required")
	}
	payload := map[string]interface{}{
		"name": name,
		"type": alertType,
	}
	if id, ok := args["id"]; ok {
		payload["id"] = id
	}
	if threshold, ok := args["threshold"]; ok {
		payload["threshold"] = threshold
	}
	if window, ok := args["window"]; ok {
		payload["window"] = window
	}
	if labels, ok := args["labels"]; ok {
		payload["labels"] = labels
	}
	if enabled, ok := args["enabled"]; ok {
		payload["enabled"] = enabled
	}
	return s.client.call(ctx, "POST", "/v1/enzan/alerts", payload)
}

func (s *Server) callEnzanUpdateAlert(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id is required")
	}
	payload := map[string]interface{}{}
	if name, ok := args["name"]; ok {
		payload["name"] = name
	}
	if threshold, ok := args["threshold"]; ok {
		payload["threshold"] = threshold
	}
	if window, ok := args["window"]; ok {
		payload["window"] = window
	}
	if labels, ok := args["labels"]; ok {
		payload["labels"] = labels
	}
	if enabled, ok := args["enabled"]; ok {
		payload["enabled"] = enabled
	}
	return s.client.call(ctx, "PATCH", "/v1/enzan/alerts/"+url.PathEscape(id), payload)
}

func (s *Server) callEnzanAlertEvents(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	path := "/v1/enzan/alerts/events"
	if limit, ok := numericToolArg(args, "limit"); ok && limit > 0 {
		path = fmt.Sprintf("%s?limit=%d", path, limit)
	}
	return s.client.call(ctx, "GET", path, nil)
}

func (s *Server) callEnzanAlertDeliveries(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	path := "/v1/enzan/alerts/deliveries"
	if limit, ok := numericToolArg(args, "limit"); ok && limit > 0 {
		path = fmt.Sprintf("%s?limit=%d", path, limit)
	}
	return s.client.call(ctx, "GET", path, nil)
}

func (s *Server) callEnzanDeleteAlert(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id is required")
	}
	return s.client.call(ctx, "DELETE", "/v1/enzan/alerts/"+url.PathEscape(id), nil)
}

func (s *Server) callEnzanUpdateAlertEndpoint(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id is required")
	}
	payload := map[string]interface{}{}
	if targetURL, ok := args["targetUrl"]; ok {
		payload["targetUrl"] = targetURL
	}
	if signingSecret, ok := args["signingSecret"]; ok {
		payload["signingSecret"] = signingSecret
	}
	if enabled, ok := args["enabled"]; ok {
		payload["enabled"] = enabled
	}
	return s.client.call(ctx, "PATCH", "/v1/enzan/alerts/endpoints/"+url.PathEscape(id), payload)
}

func (s *Server) callEnzanDeleteAlertEndpoint(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	id, _ := args["id"].(string)
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id is required")
	}
	return s.client.call(ctx, "DELETE", "/v1/enzan/alerts/endpoints/"+url.PathEscape(id), nil)
}

func numericToolArg(args map[string]interface{}, key string) (int, bool) {
	switch value := args[key].(type) {
	case float64:
		return int(value), true
	case int:
		return value, true
	case int64:
		return int(value), true
	default:
		return 0, false
	}
}

func (s *Server) callAkumaExplain(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	sql, _ := args["sql"].(string)
	if strings.TrimSpace(sql) == "" {
		return nil, fmt.Errorf("sql is required")
	}
	return s.client.call(ctx, "POST", "/v1/akuma/explain", map[string]interface{}{"sql": sql})
}

func (s *Server) callAkumaSchema(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	tables, ok := args["tables"]
	if !ok {
		return nil, fmt.Errorf("tables is required")
	}
	dialect, _ := args["dialect"].(string)
	if strings.TrimSpace(dialect) == "" {
		return nil, fmt.Errorf("dialect is required")
	}

	payload := map[string]interface{}{
		"dialect": dialect,
		"tables":  tables,
	}
	if sourceID, ok := args["sourceId"]; ok {
		payload["sourceId"] = sourceID
	}
	if name, ok := args["name"]; ok {
		payload["name"] = name
	}
	if version, ok := args["version"]; ok {
		payload["version"] = version
	}
	return s.client.call(ctx, "POST", "/v1/akuma/schema", payload)
}

func (s *Server) callEnzanSummary(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	payload := map[string]interface{}{
		"window": "24h",
	}
	if v, ok := args["window"]; ok {
		payload["window"] = v
	}
	if v, ok := args["groupBy"]; ok {
		payload["groupBy"] = v
	}
	return s.client.call(ctx, "POST", "/v1/enzan/summary", payload)
}

func (s *Server) callEnzanCostsByModel(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	payload := map[string]interface{}{
		"window": "30d",
	}
	if v, ok := args["window"]; ok {
		payload["window"] = v
	}
	return s.client.call(ctx, "POST", "/v1/enzan/costs/by-model", payload)
}

func (s *Server) callEnzanOptimize(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	payload := map[string]interface{}{
		"window": "30d",
	}
	if v, ok := args["window"]; ok {
		payload["window"] = v
	}
	return s.client.call(ctx, "POST", "/v1/enzan/optimize", payload)
}

func (s *Server) callEnzanChat(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	payload := map[string]interface{}{}
	if v, ok := args["message"]; ok {
		payload["message"] = v
	}
	if v, ok := args["conversationId"]; ok {
		payload["conversationId"] = v
	}
	if v, ok := args["window"]; ok {
		payload["window"] = v
	}
	return s.client.call(ctx, "POST", "/v1/enzan/chat", payload)
}

func (s *Server) callEnzanSetModelPricing(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	provider, _ := args["provider"].(string)
	model, _ := args["model"].(string)
	if strings.TrimSpace(provider) == "" {
		return nil, fmt.Errorf("provider is required")
	}
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("model is required")
	}
	if _, ok := args["input_cost_per_1k_tokens_usd"]; !ok {
		return nil, fmt.Errorf("input_cost_per_1k_tokens_usd is required")
	}
	if _, ok := args["output_cost_per_1k_tokens_usd"]; !ok {
		return nil, fmt.Errorf("output_cost_per_1k_tokens_usd is required")
	}
	payload := map[string]interface{}{
		"provider":                      provider,
		"model":                         model,
		"input_cost_per_1k_tokens_usd":  args["input_cost_per_1k_tokens_usd"],
		"output_cost_per_1k_tokens_usd": args["output_cost_per_1k_tokens_usd"],
	}
	for _, key := range []string{"display_name", "currency", "active"} {
		if v, ok := args[key]; ok {
			payload[key] = v
		}
	}
	return s.client.call(ctx, "POST", "/v1/enzan/pricing/models", payload)
}

func (s *Server) callEnzanSetGPUPricing(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	provider, _ := args["provider"].(string)
	gpuType, _ := args["gpu_type"].(string)
	if strings.TrimSpace(provider) == "" {
		return nil, fmt.Errorf("provider is required")
	}
	if strings.TrimSpace(gpuType) == "" {
		return nil, fmt.Errorf("gpu_type is required")
	}
	if _, ok := args["hourly_rate_usd"]; !ok {
		return nil, fmt.Errorf("hourly_rate_usd is required")
	}
	payload := map[string]interface{}{
		"provider":        provider,
		"gpu_type":        gpuType,
		"hourly_rate_usd": args["hourly_rate_usd"],
	}
	for _, key := range []string{"display_name", "currency", "active"} {
		if v, ok := args[key]; ok {
			payload[key] = v
		}
	}
	return s.client.call(ctx, "POST", "/v1/enzan/pricing/gpus", payload)
}

// callPreservingTypedBody runs an api call. For the listed status codes
// (429 dropped / 409 stale on the 8.2-public surface), it returns the
// typed response body wrapped in a *typedBodyError so handleToolCall can
// surface BOTH (a) `isError: true` — generic MCP clients that branch
// only on tool failure correctly see a dropped/stale outcome — AND
// (b) the typed body in `structuredContent` for callers that want to
// branch on the body shape. Matches the SDK contract that exposes the
// same bodies via err.data.
func (s *Server) callPreservingTypedBody(ctx context.Context, method, path string, payload interface{}, preserveStatuses []int) (map[string]interface{}, error) {
	return s.callPreservingTypedBodyWithHeaders(ctx, method, path, payload, nil, preserveStatuses)
}

// callPreservingTypedBodyWithHeaders is identical to callPreservingTypedBody
// but allows attaching custom headers (used by the clarification consume path
// to forward Idempotency-Key).
func (s *Server) callPreservingTypedBodyWithHeaders(ctx context.Context, method, path string, payload interface{}, headers map[string]string, preserveStatuses []int) (map[string]interface{}, error) {
	data, err := s.client.callWithHeaders(ctx, method, path, payload, headers)
	if err != nil {
		var apiErr *apiCallError
		if errors.As(err, &apiErr) {
			for _, code := range preserveStatuses {
				if apiErr.Status == code {
					return nil, &typedBodyError{Status: apiErr.Status, Body: apiErr.Body, Msg: apiErr.Msg}
				}
			}
		}
	}
	return data, err
}

// typedBodyError signals that the underlying API call failed or produced a
// semantic failure envelope AND the body should be surfaced to the MCP client
// as structuredContent alongside `isError: true`. handleToolCall recognises
// this concrete type and threads both signals into the tool result.
type typedBodyError struct {
	Status int
	Body   map[string]interface{}
	Msg    string
}

func (e *typedBodyError) Error() string { return e.Msg }

func (s *Server) callEnzanPricingRefreshLog(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	path := "/v1/enzan/pricing/refresh/log"
	// Forward `limit` verbatim (including 0 and negative) so the server's
	// "limit must be a positive integer" 400 path stays observable from
	// MCP. Matches the SDK contract — server is the clamp/validation
	// authority, clients must not silently drop user-provided values.
	if limit, ok := numericToolArg(args, "limit"); ok {
		path = fmt.Sprintf("%s?limit=%d", path, limit)
	}
	return s.client.call(ctx, "GET", path, nil)
}

func (s *Server) callEnzanPricingOffersUpsert(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	// Resolve each branch into one of three states: absent (key missing or
	// null), valid object, or present-but-malformed. Both "valid" and
	// "present-but-malformed" count as "branch selected" for the
	// exactly-one check — otherwise `{"gpu": valid, "llm": "oops"}` would
	// silently slip through as a GPU-only call. Malformed branches still
	// fail the request at the tool boundary, even when the other branch
	// looks valid.
	gpu, gpuState := classifyOfferBranch(args, "gpu")
	llm, llmState := classifyOfferBranch(args, "llm")
	gpuPresent := gpuState != offerBranchAbsent
	llmPresent := llmState != offerBranchAbsent
	if gpuPresent == llmPresent {
		return nil, fmt.Errorf("exactly one of gpu or llm must be set")
	}
	if gpuPresent && gpuState == offerBranchMalformed {
		return nil, fmt.Errorf("gpu must be an object")
	}
	if llmPresent && llmState == offerBranchMalformed {
		return nil, fmt.Errorf("llm must be an object")
	}
	payload := map[string]interface{}{}
	if gpuPresent {
		payload["gpu"] = gpu
	} else {
		payload["llm"] = llm
	}
	// Preserve 409 {status:"stale"} body so MCP callers can branch on the
	// typed stale shape, matching the SDK contract.
	return s.callPreservingTypedBody(ctx, "POST", "/v1/enzan/pricing/offers", payload, []int{http.StatusConflict})
}

type offerBranchState int

const (
	offerBranchAbsent offerBranchState = iota
	offerBranchValid
	offerBranchMalformed
)

// classifyOfferBranch returns (object, state) for an offer branch under
// `args[key]`. State:
//   - absent: key missing or null
//   - valid: key is a JSON object
//   - malformed: key is present but not null and not an object (e.g.,
//     a number or string). The exactly-one-of check counts both "valid"
//     and "malformed" as "present" so a caller cannot smuggle a second
//     branch as a non-object value.
func classifyOfferBranch(args map[string]interface{}, key string) (map[string]interface{}, offerBranchState) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, offerBranchAbsent
	}
	asMap, ok := raw.(map[string]interface{})
	if !ok {
		return nil, offerBranchMalformed
	}
	return asMap, offerBranchValid
}

func (s *Server) callSozoGenerate(ctx context.Context, args map[string]interface{}) (map[string]interface{}, error) {
	if _, ok := args["records"]; !ok {
		return nil, fmt.Errorf("records is required")
	}
	if _, hasSchema := args["schema"]; !hasSchema {
		if _, hasSchemaName := args["schemaName"]; !hasSchemaName {
			return nil, fmt.Errorf("schema or schemaName is required")
		}
	}

	payload := map[string]interface{}{
		"records": args["records"],
	}
	for _, key := range []string{"schema", "schemaName", "correlations", "seed"} {
		if v, ok := args[key]; ok {
			payload[key] = v
		}
	}
	return s.client.call(ctx, "POST", "/v1/sozo/generate", payload)
}

func (s *Server) LogStartup() {
	s.logger.Info("starting mcp server", "name", serverName, "api_base_url", s.client.baseURL)
}

func (s *Server) LogFatal(err error) {
	s.logger.Error("mcp server stopped with error", "error", err)
}
