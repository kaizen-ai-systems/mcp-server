package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

const receiptSQL = "SELECT id FROM app.orders LIMIT 1000"

// testReceipt has no real signature, which only Kaizen could check.
func testReceipt(sqlText string, expires time.Time) string {
	return contractReceipt(sqlText, `"rc":""`, expires)
}

// contractReceipt has the claims rc and tz as they are given.
func contractReceipt(sqlText, contract string, expires time.Time) string {
	sum := sha256.Sum256([]byte(sqlText))
	claims := fmt.Sprintf(`{"v":1,"typ":"qr","uid":"owner-id","sid":"source-id",%s,"sql":%q,"exp":%d}`, contract, hex.EncodeToString(sum[:]), expires.Unix())
	return "kzr_v1." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." + strings.Repeat("A", 43)
}

func receiptReply(receipt string) string {
	encoded, _ := json.Marshal(receipt)
	return `{"status":"completed","result":{"sql":"` + receiptSQL + `"},"tenantScope":` + tenantReceipt +
		`,"rowBound":{"cap":1000,"sqlLimit":1000,"source":"saved","probe":false,"probeRequested":false},"scopeSummary":{"version":1,"text":"Reads app.orders."},"receipt":` + string(encoded) + `}`
}

// tenantAPI answers every request with reply and records the bodies.
func tenantAPI(t *testing.T, key string, reply func(path, body string) (int, string)) (*Server, *[]string) {
	t.Helper()
	sent := &[]string{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*sent = append(*sent, r.URL.Path+" "+string(body))
		status, text := reply(r.URL.Path, string(body))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, text)
	}))
	t.Cleanup(api.Close)
	return &Server{client: &kaizenAPIClient{baseURL: api.URL, apiKey: key, httpClient: api.Client()}}, sent
}

func callTool(t *testing.T, s *Server, name, args string) (content map[string]any, encoded []byte, failed bool) {
	t.Helper()
	result, rpcErr := s.handleToolCall(json.RawMessage(`{"name":"` + name + `","arguments":` + args + `}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	reply := result.(map[string]any)
	encoded, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	content, _ = reply["structuredContent"].(map[string]any)
	return content, encoded, reply["isError"] == true
}

const askArgs, verifyArgs = `{"dialect":"postgres","prompt":"How many orders?"}`, `{"dialect":" MySQL ","sql":"` + receiptSQL + `","execution":{"rowProbe":true},"receipts":"x"}`

func TestTenantReceiptStaysInTheProcess(t *testing.T) {
	receipt := testReceipt(receiptSQL, time.Now().Add(24*time.Hour))
	s, sent := tenantAPI(t, "kzt_v1.test.test", func(path, _ string) (int, string) {
		reply := receiptReply(receipt)
		if path == "/v1/akuma/queries/verify" {
			reply = strings.Replace(reply, "sql_parser_pg", "sql_parser_mysql", 1)
		}
		return 200, reply
	})
	var handles []string
	for _, tc := range []struct{ tool, args, question string }{{interactiveTool, askArgs, "How many orders?"}, {tenantSQLVerifyTool, verifyArgs, ""}} {
		content, encoded, failed := callTool(t, s, tc.tool, tc.args)
		handle, _ := content["contextId"].(string)
		if failed || len(handle) != 36 || content["receipt"] != nil || content["scopeSummary"] == nil || content["result"].(map[string]any)["sql"] != receiptSQL {
			t.Fatalf("%s: %s", tc.tool, encoded)
		}
		payload := strings.Split(receipt, ".")[1]
		for _, hidden := range []string{"kzr_v1.", payload, payload[:20], "owner-id", "source-id"} {
			if bytes.Contains(encoded, []byte(hidden)) {
				t.Errorf("%s shows %q: %s", tc.tool, hidden, encoded)
			}
		}
		held, ok := s.contexts.get(handle, time.Now())
		if want := (queryContext{Question: tc.question, SQL: receiptSQL, Receipt: receipt}); !ok || held != want {
			t.Errorf("%s: held %+v", tc.tool, held)
		}
		handles = append(handles, handle)
	}
	if handles[0] == handles[1] {
		t.Error("two replies share a handle")
	}
	want := []string{`/v1/akuma/queries/interactive {"dialect":"postgres","prompt":"How many orders?","receipts":"signed"}`,
		`/v1/akuma/queries/verify {"dialect":"mysql","sql":"` + receiptSQL + `"}`}
	if !slices.Equal(*sent, want) {
		t.Errorf("sent %q", *sent)
	}
	// An owner key gets no receipts, and its clarification consume is unchanged.
	owner, ownerSent := tenantAPI(t, "kz_owner", func(string, string) (int, string) { return 200, `{"status":"abstained"}` })
	_, _, _ = callTool(t, owner, interactiveTool, askArgs)
	_, _, _ = callTool(t, owner, interactiveTool, `{"clarificationToken":"issued","optionId":"all","idempotencyKey":"retry"}`)
	want = []string{`/v1/akuma/queries/interactive {"dialect":"postgres","prompt":"How many orders?"}`,
		`/v1/akuma/queries/interactive {"clarificationToken":"issued","optionId":"all"}`}
	if !slices.Equal(*ownerSent, want) {
		t.Errorf("an owner sent %q", *ownerSent)
	}
}

func TestTenantReceiptMismatch(t *testing.T) {
	for name, receipt := range map[string]any{
		"other SQL": testReceipt("SELECT 1", time.Now().Add(time.Hour)), "clarification token": "kzc_v1.test.test",
		"a contract":  contractReceipt(receiptSQL, `"rc":"`+strings.Repeat("2", 64)+`"`, time.Now().Add(time.Hour)),
		"a time zone": contractReceipt(receiptSQL, `"rc":"","tz":"Europe/Paris"`, time.Now().Add(time.Hour)),
		"no claims":   "kzr_v1.test.test", "empty": "", "null": nil, "number": 5,
	} {
		encodedReceipt, _ := json.Marshal(receipt)
		body := strings.Replace(receiptReply("RECEIPT"), `"RECEIPT"`, string(encodedReceipt), 1)
		s, _ := tenantAPI(t, "kzt_v1.test.test", func(string, string) (int, string) { return 200, body })
		content, encoded, failed := callTool(t, s, interactiveTool, askArgs)
		if !failed || content != nil || len(s.contexts.held) != 0 || bytes.Contains(encoded, []byte("kzr_v1.")) || bytes.Contains(encoded, []byte("SELECT")) {
			t.Errorf("%s: %s", name, encoded)
		}
	}
}

// An API that issues no receipts still answers, and is asked only once.
func TestTenantReceiptsUnavailable(t *testing.T) {
	for _, refusal := range []string{"receipts are not enabled", `invalid JSON`} {
		s, sent := tenantAPI(t, "kzt_v1.test.test", func(_, body string) (int, string) {
			if strings.Contains(body, "receipts") {
				return 400, `{"error":"` + refusal + `"}`
			}
			return 200, `{"status":"completed","result":{"sql":"SELECT 1"},"tenantScope":` + tenantReceipt + `}`
		})
		for range []int{0, 1} {
			if content, encoded, failed := callTool(t, s, interactiveTool, askArgs); failed || content["status"] != "completed" || content["contextId"] != nil {
				t.Fatalf("%s: %s", refusal, encoded)
			}
		}
		if len(*sent) != 3 {
			t.Errorf("%s: sent %q", refusal, *sent)
		}
	}
	// A question that fails without receipts too says nothing about them.
	s, sent := tenantAPI(t, "kzt_v1.test.test", func(string, string) (int, string) { return 400, `{"error":"invalid JSON"}` })
	for range []int{0, 1} {
		if _, encoded, failed := callTool(t, s, interactiveTool, askArgs); !failed || len(s.refusedMembers) != 0 {
			t.Errorf("invalid JSON: %s", encoded)
		}
	}
	if len(*sent) != 4 {
		t.Errorf("invalid JSON: sent %q", *sent)
	}
	// Any other refusal is final and shows nothing.
	for _, status := range []int{400, 403, 500} {
		s, sent := tenantAPI(t, "kzt_v1.test.test", func(string, string) (int, string) { return status, `{"error":"private"}` })
		for _, tool := range []string{interactiveTool, tenantSQLVerifyTool} {
			args := askArgs
			if tool == tenantSQLVerifyTool {
				args = verifyArgs
			}
			if content, encoded, failed := callTool(t, s, tool, args); !failed || content != nil || bytes.Contains(encoded, []byte("private")) {
				t.Errorf("%d: %s", status, encoded)
			}
		}
		if len(*sent) != 2 {
			t.Errorf("%d: sent %q", status, *sent)
		}
	}
}

func TestVerifyTenantSQLTool(t *testing.T) {
	reply := `{"status":"abstained","code":"tenant_scope_unproven","detail":"private"}`
	s, sent := tenantAPI(t, "kzt_v1.test.test", func(string, string) (int, string) { return 200, reply })
	content, encoded, failed := callTool(t, s, tenantSQLVerifyTool, `{"dialect":"postgres","sql":"SELECT 1"}`)
	if failed || len(content) != 2 || content["code"] != "tenant_scope_unproven" || bytes.Contains(encoded, []byte("private")) {
		t.Errorf("abstained: %s", encoded)
	}
	// An abstention that carries SQL contradicts itself, and is refused.
	reply = `{"status":"abstained","code":"tenant_scope_unproven","result":{"sql":"private"},"detail":"private"}`
	if content, encoded, failed := callTool(t, s, tenantSQLVerifyTool, `{"dialect":"postgres","sql":"SELECT 1"}`); !failed || content != nil || errorText(t, encoded) != "tenant reply is not valid" {
		t.Errorf("abstained with SQL: %s", encoded)
	}
	// The same checks as a query reply: the checker of the dialect, and no probe.
	proven := strings.Replace(receiptReply("RECEIPT"), `,"receipt":"RECEIPT"`, "", 1)
	args := `{"dialect":"postgres","sql":"` + receiptSQL + `"}`
	reply = proven
	if content, encoded, failed := callTool(t, s, tenantSQLVerifyTool, args); failed || content["status"] != "completed" || content["contextId"] != nil {
		t.Errorf("proven: %s", encoded)
	}
	for _, change := range [][2]string{
		{`"sql_parser_pg"`, `"sql_parser_mysql"`}, {`"sql_parser_pg"`, `"sql_parser_pg+row_probe"`}, {`"sql_parser_pg"`, `"sql_parser_pg+session_tz"`},
		// A verification runs nothing, so it has no transaction.
		{`"sql_parser_pg"`, `"sql_parser_pg+db_txn"`}, {`"sql_parser_pg"`, `"sql_parser_pg+db_txn+session_tz"`},
		{`"mode":"column_ast","rlsArmed":false,"checker":"sql_parser_pg"`, `"mode":"column_ast_and_rls","rlsArmed":true,"checker":"sql_parser_pg+db_txn"`},
		// A completed reply for another request.
		{receiptSQL, "SELECT id FROM app.refunds LIMIT 1000"}, {receiptSQL, receiptSQL + " "},
		{`"cap":1000`, `"cap":10`}, {`"cap":1000`, `"cap":"1000"`}, {`"saved"`, `"injected"`}, {`"probeRequested":false`, `"probeRequested":true`},
		// A completed reply without the proof.
		{`"rowBound"`, `"other"`}, {`"scopeSummary"`, `"other"`}, {`"tenantScope"`, `"other"`}, {`"result"`, `"other"`},
	} {
		if strings.Count(proven, change[0]) != 1 {
			t.Fatalf("%q is not in the reply once", change[0])
		}
		reply = strings.Replace(proven, change[0], change[1], 1)
		if content, encoded, failed := callTool(t, s, tenantSQLVerifyTool, args); !failed || content != nil || bytes.Contains(encoded, []byte("SELECT")) {
			t.Errorf("%q: %s", change, encoded)
		}
	}
	before := len(*sent)
	for _, args := range []string{`{"dialect":"postgres"}`, `{"dialect":"postgres","sql":" "}`, `{"dialect":"postgres","sql":5}`} {
		if _, encoded, failed := callTool(t, s, tenantSQLVerifyTool, args); !failed || !bytes.Contains(encoded, []byte("sql is required")) || len(*sent) != before {
			t.Errorf("%s: %s", args, encoded)
		}
	}
}

func TestContextStoreLimits(t *testing.T) {
	var s artifactStore[queryContext]
	now := time.Unix(1_800_000_000, 0)
	put := func(name string, expires time.Time) string {
		t.Helper()
		id, err := s.put("ctx_", queryContext{SQL: name}, expires, now)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first, second := put("first", now.Add(time.Hour)), put("second", now.Add(time.Hour))
	for i := 2; i < 64; i++ {
		put("filler", now.Add(time.Hour))
	}
	if c, ok := s.get(first, now); !ok || c.SQL != "first" || len(s.held) != 64 {
		t.Fatalf("a full store lost its first entry: %+v, %d", c, len(s.held))
	}
	put("one more", now.Add(time.Hour))
	if _, ok := s.get(second, now); ok || len(s.held) != 64 {
		t.Errorf("the least recently used entry stayed among %d", len(s.held))
	}
	if _, ok := s.get(first, now); !ok {
		t.Error("the entry used last is gone")
	}
	if _, ok := s.get(first, now.Add(time.Hour-1)); !ok {
		t.Error("expired early")
	}
	if _, ok := s.get(first, now.Add(time.Hour)); ok || len(s.held) != 0 {
		t.Errorf("%d entries outlive their receipts", len(s.held))
	}
	if _, ok := s.get("", now); ok {
		t.Error("found a context without a handle")
	}
}
