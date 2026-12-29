package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

var tenantKey = testTenantCredential("test")

const (
	queryPath = "/v1/akuma/queries/interactive "
	choiceAsk = `{"dialect":"postgres","prompt":"Show revenue","allowClarification":true}`
)

// testClarificationToken has no real signature, which only Kaizen could check.
var testClarificationToken = "kzc_v1." + base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"typ":"cl","uid":"owner-id","sid":"source-id"}`)) + "." + strings.Repeat("A", 43)

func clarificationReply(expires time.Time) string {
	return `{"status":"needs_clarification","clarification":{"clarificationToken":"` + testClarificationToken + `","kind":"tenant_stateless","question":"Which date should this use?","expiresAt":"` + expires.UTC().Format(time.RFC3339) +
		`","options":[{"id":"o1","label":"app.orders.made_at","ref":{"kind":"time_column","table":"app.orders","column":"made_at"}},{"id":"o2","label":"orders","description":"Your orders","ref":{"kind":"table","table":"orders","tenantSchema":true}}]}}`
}

func handleOf(t *testing.T, content map[string]any) string {
	t.Helper()
	clarification, _ := content["clarification"].(map[string]any)
	id, _ := clarification["clarificationId"].(string)
	if len(id) != 36 || !strings.HasPrefix(id, "clr_") {
		t.Fatalf("no handle in %v", content)
	}
	return id
}

func errorText(t *testing.T, encoded []byte) string {
	t.Helper()
	var reply struct{ Content []struct{ Text string } }
	if err := json.Unmarshal(encoded, &reply); err != nil || len(reply.Content) != 1 {
		t.Fatalf("tool result %s", encoded)
	}
	return reply.Content[0].Text
}

func TestTenantClarification(t *testing.T) {
	receipt := testReceipt(receiptSQL, time.Now().Add(24*time.Hour))
	s, sent := tenantAPI(t, tenantKey, func(_, body string) (int, string) {
		if strings.Contains(body, `"clarifications"`) {
			return 200, clarificationReply(time.Now().Add(15 * time.Minute))
		}
		return 200, receiptReply(receipt)
	})
	// The clarification comes from a follow-up, so its answer repeats that too.
	first, _, _ := callTool(t, s, interactiveTool, askArgs)
	ask := `{"dialect":" Postgres ","prompt":"by month","mode":"sql-only","allowClarification":true,"followUp":{"contextId":"` + first["contextId"].(string) + `"}}`
	content, encoded, failed := callTool(t, s, interactiveTool, ask)
	id := handleOf(t, content)
	want := map[string]any{"status": "needs_clarification", "clarification": map[string]any{
		"clarificationId": id, "kind": "tenant_stateless", "question": "Which date should this use?",
		"expiresAt": content["clarification"].(map[string]any)["expiresAt"],
		"options": []any{
			map[string]any{"id": "o1", "label": "app.orders.made_at", "ref": map[string]any{"kind": "time_column", "table": "app.orders", "column": "made_at"}},
			map[string]any{"id": "o2", "label": "orders", "description": "Your orders", "ref": map[string]any{"kind": "table", "table": "orders", "tenantSchema": true}},
		},
	}}
	if got, wanted := fmt.Sprint(content), fmt.Sprint(want); failed || got != wanted {
		t.Errorf("got %s\nwant %s", got, wanted)
	}
	for _, hidden := range []string{"kzc_v1.", "kzr_v1.", strings.Split(testClarificationToken, ".")[1], "clarificationToken", "owner-id"} {
		if bytes.Contains(encoded, []byte(hidden)) {
			t.Errorf("the tool shows %q: %s", hidden, encoded)
		}
	}
	// A second choice of the same clarification is a new request.
	for _, option := range []string{"o1", "o2"} {
		answer, encoded, failed := callTool(t, s, interactiveTool, `{"clarificationReply":{"clarificationId":"`+id+`","optionId":"`+option+`"},"allowClarification":false,"mode":null}`)
		handle, _ := answer["contextId"].(string)
		if held, ok := s.contexts.get(handle, time.Now()); failed || !ok || held.Question != "by month" {
			t.Errorf("answer %s: %s", encoded, held.Question)
		}
	}
	followUp := `"followUp":{"priorQuestion":"How many orders?","priorSql":"` + receiptSQL + `","receipt":"` + receipt + `"}`
	answer := func(option string) string {
		return queryPath + `{"clarificationReply":{"optionId":"` + option + `","token":"` + testClarificationToken + `"},"dialect":"postgres",` + followUp + `,"mode":"sql-only","prompt":"by month","receipts":"signed"}`
	}
	if want := []string{
		queryPath + `{"dialect":"postgres","prompt":"How many orders?","receipts":"signed"}`,
		queryPath + `{"clarifications":"stateless","dialect":"postgres",` + followUp + `,"mode":"sql-only","prompt":"by month","receipts":"signed"}`,
		answer("o1"), answer("o2"),
	}; !slices.Equal(*sent, want) {
		t.Errorf("sent %s", strings.Join(*sent, "\n"))
	}
}

// An argument that this process cannot use is refused before any request.
func TestTenantTurnArguments(t *testing.T) {
	s, sent := tenantAPI(t, tenantKey, func(_, body string) (int, string) {
		if strings.Contains(body, `"clarifications"`) {
			return 200, clarificationReply(time.Now().Add(time.Hour))
		}
		return 200, receiptReply(testReceipt(receiptSQL, time.Now().Add(time.Hour)))
	})
	content, _, _ := callTool(t, s, interactiveTool, choiceAsk)
	clarification := handleOf(t, content)
	content, _, _ = callTool(t, s, interactiveTool, askArgs)
	answered := content["contextId"].(string)
	verified, err := s.contexts.put("ctx_", queryContext{SQL: receiptSQL, Receipt: "kzr_v1.test.test"}, time.Now().Add(time.Hour), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	reply := func(id, option string) string {
		return `"clarificationReply":{"clarificationId":"` + id + `","optionId":"` + option + `"}`
	}
	before := len(*sent)
	const ask = `"dialect":"postgres","prompt":"by month",`
	for args, contains := range map[string]string{
		reply("clr_other", "o1"):    errClarificationGone.Error(),
		reply(answered, "o1"):       errClarificationGone.Error(),
		`"clarificationReply":{}`:   errClarificationGone.Error(),
		`"clarificationReply":"o1"`: errClarificationGone.Error(),
		reply(clarification, "o3"):  "optionId is not an option",
		reply(clarification, ""):    "optionId is not an option",
		`"clarificationReply":{"clarificationId":"` + clarification + `"}`:          "optionId is not an option",
		`"prompt":"by month",` + reply(clarification, "o1"):                         "takes no other argument",
		`"dialect":"postgres",` + reply(clarification, "o1"):                        "takes no other argument",
		`"allowClarification":true,` + reply(clarification, "o1"):                   "takes no other argument",
		`"followUp":{"contextId":"` + answered + `"},` + reply(clarification, "o1"): "takes no other argument",
		ask + `"followUp":{"contextId":"ctx_other"}`:                                errEarlierAnswerGone.Error(),
		ask + `"followUp":{"contextId":"` + clarification + `"}`:                    errEarlierAnswerGone.Error(),
		ask + `"followUp":{}`:                                      errEarlierAnswerGone.Error(),
		ask + `"followUp":"` + answered + `"`:                      errEarlierAnswerGone.Error(),
		ask + `"followUp":{"contextId":"` + verified + `"}`:        "answers no question",
		ask + `"allowClarification":"true"`:                        "must be true or false",
		ask + `"allowClarification":[]`:                            "must be true or false",
		ask + `"allowClarification":true,"mode":"explain"`:         "requires sql-only mode",
		ask + `"allowClarification":true,"mode":"sql-and-results"`: "requires sql-only mode",
		`"dialect":"postgres","allowClarification":true`:           "prompt is required",
		`"prompt":"by month","allowClarification":true`:            "dialect must be postgres or mysql",
	} {
		if content, encoded, failed := callTool(t, s, interactiveTool, `{`+args+`}`); !failed || content != nil || !strings.Contains(errorText(t, encoded), contains) {
			t.Errorf("%s: %s", args, encoded)
		}
	}
	if len(*sent) != before {
		t.Errorf("sent %q", (*sent)[before:])
	}
	// Members that are null are absent.
	if _, encoded, failed := callTool(t, s, interactiveTool, `{`+ask+`"followUp":null,"clarificationReply":null,"allowClarification":null}`); failed || (*sent)[before] != queryPath+`{"dialect":"postgres","prompt":"by month","receipts":"signed"}` {
		t.Errorf("null members: %s, sent %q", encoded, (*sent)[before:])
	}
}

func TestTenantClarificationForm(t *testing.T) {
	valid := clarificationReply(time.Now().Add(time.Hour))
	for name, change := range map[string][2]string{
		"another kind":     {`"tenant_stateless"`, `"llm"`},
		"a stored token":   {testClarificationToken, "77777777-7777-4777-8777-000000000001"},
		"a receipt":        {testClarificationToken, "kzr_v1.test.test"},
		"no token":         {`"clarificationToken"`, `"other"`},
		"no question":      {`"question"`, `"other"`},
		"no expiry":        {`"expiresAt"`, `"other"`},
		"unknown expiry":   {`"expiresAt":"`, `"expiresAt":"in `},
		"no reference":     {`"ref":{"kind":"table"`, `"other":{"kind":"table"`},
		"text reference":   {`"ref":{"kind":"table","table":"orders","tenantSchema":true}`, `"ref":"orders"`},
		"unknown kind":     {`{"kind":"table"`, `{"kind":"filter"`},
		"one option":       {`{"id":"o1","label":"app.orders.made_at","ref":{"kind":"time_column","table":"app.orders","column":"made_at"}},`, ``},
		"no options":       {`"options"`, `"other"`},
		"no clarification": {`"clarification"`, `"other"`},
		"four options":     {`"options":[`, `"options":[{"id":"o3","label":"c","ref":{"kind":"measure","name":"revenue"}},{"id":"o4","label":"d","ref":{"kind":"measure","name":"cost"}},`},
	} {
		if strings.Count(valid, change[0]) != 1 {
			t.Fatalf("%s: %q is not in the reply once", name, change[0])
		}
		reply := strings.Replace(valid, change[0], change[1], 1)
		s, _ := tenantAPI(t, tenantKey, func(string, string) (int, string) { return 200, reply })
		if content, encoded, failed := callTool(t, s, interactiveTool, choiceAsk); !failed || content != nil || len(s.clarifications.held) != 0 || errorText(t, encoded) != "tenant clarification is not valid" {
			t.Errorf("%s: %s", name, encoded)
		}
	}
	// A member that this version does not know is not shown.
	s, _ := tenantAPI(t, tenantKey, func(string, string) (int, string) {
		return 200, strings.NewReplacer(`"question"`, `"later":"private","question"`, `"label":"orders"`, `"later":"private","label":"orders"`, `"table":"orders"`, `"later":"private","table":"orders"`, `"status"`, `"later":"private","status"`).Replace(valid)
	})
	if content, encoded, _ := callTool(t, s, interactiveTool, choiceAsk); handleOf(t, content) == "" || bytes.Contains(encoded, []byte("private")) {
		t.Errorf("unknown members: %s", encoded)
	}
	// Nobody asked for a choice, and an answer cannot lead to another one.
	s, _ = tenantAPI(t, tenantKey, func(string, string) (int, string) { return 200, valid })
	content, _, _ := callTool(t, s, interactiveTool, choiceAsk)
	for _, args := range []string{askArgs, `{"clarificationReply":{"clarificationId":"` + handleOf(t, content) + `","optionId":"o1"}}`} {
		if content, encoded, failed := callTool(t, s, interactiveTool, args); !failed || content["status"] != "unsupported" || bytes.Contains(encoded, []byte("kzc_v1.")) {
			t.Errorf("%s: %s", args, encoded)
		}
	}
}

func TestTenantClarificationExpires(t *testing.T) {
	expires := time.Now().Add(-time.Second)
	s, sent := tenantAPI(t, tenantKey, func(string, string) (int, string) { return 200, clarificationReply(expires) })
	content, _, _ := callTool(t, s, interactiveTool, choiceAsk)
	_, encoded, failed := callTool(t, s, interactiveTool, `{"clarificationReply":{"clarificationId":"`+handleOf(t, content)+`","optionId":"o1"}}`)
	if !failed || errorText(t, encoded) != errClarificationGone.Error() || len(*sent) != 1 {
		t.Errorf("%s, sent %q", encoded, *sent)
	}
}

// A refusal of the API is repeated in fixed words, and only as far as the model
// can act on it.
func TestTenantTurnRefusals(t *testing.T) {
	for _, tc := range []struct {
		status    int
		body      string
		answering error // to a clarificationReply
		following error // to a followUp
	}{
		{409, `{"error":"private","code":"clarification_stale"}`, errClarificationGone, errClarificationGone},
		{400, `{"error":"private","code":"clarification_token_invalid"}`, errClarificationGone, errClarificationGone},
		{400, `{"error":"clarifications are not available"}`, errClarificationGone, errClarificationGone},
		{409, `{"error":"private","code":"followup_receipt_stale"}`, errEarlierAnswerGone, errEarlierAnswerGone},
		{400, `{"error":"private","code":"followup_receipt_invalid"}`, errEarlierAnswerGone, errEarlierAnswerGone},
		{400, `{"error":"follow-ups are not available"}`, errEarlierAnswerGone, errEarlierAnswerGone},
		{400, `{"error":"followUp.priorSql must be at most 8192 bytes"}`, errEarlierAnswerGone, errEarlierAnswerGone},
		{400, `{"error":"private"}`, nil, nil},
		{500, `{"error":"private","code":"clarification_stale"}`, nil, nil},
		{402, `{"error":"private","code":"followup_receipt_stale"}`, nil, nil},
	} {
		refuse := false
		s, _ := tenantAPI(t, tenantKey, func(_, body string) (int, string) {
			switch {
			case refuse:
				return tc.status, tc.body
			case strings.Contains(body, `"clarifications"`):
				return 200, clarificationReply(time.Now().Add(time.Hour))
			}
			return 200, receiptReply(testReceipt(receiptSQL, time.Now().Add(time.Hour)))
		})
		content, _, _ := callTool(t, s, interactiveTool, choiceAsk)
		answer := `{"clarificationReply":{"clarificationId":"` + handleOf(t, content) + `","optionId":"o1"}}`
		content, _, _ = callTool(t, s, interactiveTool, askArgs)
		follow := `{"dialect":"postgres","prompt":"by month","followUp":{"contextId":"` + content["contextId"].(string) + `"}}`
		refuse = true
		for args, want := range map[string]error{answer: tc.answering, follow: tc.following} {
			text := "tenant query failed"
			if want != nil {
				text = want.Error()
			}
			if content, encoded, failed := callTool(t, s, interactiveTool, args); !failed || content != nil || errorText(t, encoded) != text {
				t.Errorf("%d %s: %s", tc.status, tc.body, encoded)
			}
		}
	}
}

// An API without clarifications answers without them, and is asked only once.
func TestTenantClarificationsUnavailable(t *testing.T) {
	const plain = `"dialect":"postgres","prompt":"Show revenue","receipts":"signed"}`
	for _, refusal := range []string{"clarifications are not available", "invalid JSON"} {
		s, sent := tenantAPI(t, tenantKey, func(_, body string) (int, string) {
			if strings.Contains(body, `"clarifications"`) {
				return 400, `{"error":"` + refusal + `"}`
			}
			return 200, receiptReply(testReceipt(receiptSQL, time.Now().Add(time.Hour)))
		})
		for range []int{0, 1} {
			if content, encoded, failed := callTool(t, s, interactiveTool, choiceAsk); failed || content["status"] != "completed" || content["contextId"] == nil {
				t.Fatalf("%s: %s", refusal, encoded)
			}
		}
		want := []string{queryPath + `{"clarifications":"stateless",` + plain, queryPath + "{" + plain, queryPath + "{" + plain}
		if !slices.Equal(*sent, want) {
			t.Errorf("%s: sent %q", refusal, *sent)
		}
	}
}

func TestOwnerHasNoTenantTurns(t *testing.T) {
	s, sent := tenantAPI(t, "kz_owner", func(string, string) (int, string) { return 200, `{"status":"abstained"}` })
	_, _, _ = callTool(t, s, interactiveTool, `{"dialect":"postgres","prompt":"Q","allowClarification":true,"followUp":{"contextId":"a"},"clarificationReply":{"clarificationId":"a","optionId":"o1"}}`)
	if want := []string{queryPath + `{"dialect":"postgres","prompt":"Q"}`}; !slices.Equal(*sent, want) {
		t.Errorf("sent %q", *sent)
	}
	for _, tool := range s.tools() {
		properties, _ := tool.InputSchema["properties"].(map[string]any)
		for _, name := range []string{"allowClarification", "followUp", "clarificationReply"} {
			if properties[name] != nil {
				t.Errorf("%s offers %s to an owner", tool.Name, name)
			}
		}
	}
}
