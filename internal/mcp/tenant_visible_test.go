package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// testContract is the hash of the reporting contract that fullReply names.
var testContract = strings.Repeat("2", 64)

// fullReceipt is a receipt for fullReply.
func fullReceipt() string {
	return contractReceipt(receiptSQL, `"rc":"`+testContract+`"`, time.Now().Add(time.Hour))
}

// fullReply is a completed reply with every member that the API documents or
// sends to a tenant.
func fullReply(receipt string) string {
	return `{"status":"completed",
		"result":{"sql":"` + receiptSQL + `","rows":[{"id":7,"note":"a","tags":["b",null]}],"explanation":"Lists orders.","tables":["app.orders"],"warnings":["w"]},
		"tenantScope":` + tenantReceipt + `,
		"rowBound":{"cap":1000,"sqlLimit":1000,"source":"saved","probe":false,"probeRequested":false,"offset":5},
		"scopeSummary":{"version":1,"detail":"full","complete":true,"text":"Reads app.orders.","reads":[{"table":"app.orders"}],"tenant":{"mode":"column"},
			"structure":{"joins":0},"filters":[{"text":"status = 1"}],"unlisted":{"filters":0},"grouping":[{"text":"id"}],"units":[{"position":1,"unit":"minor","aggregate":"sum"}],"sort":[{"text":"id"}],"limit":{"cap":1000}},
		"reporting":{"verified":true,"checker":"reporting_ast_pg","contractRevision":7,"contractHash":"` + testContract + `",
			"rules":{"requiredFilters":1,"enumColumns":1,"unitColumns":1,"measures":["paid_revenue"]}},
		"columnMetadata":[{"index":0,"name":"state","table":"app.orders","column":"state","enum":{"type":"integer","values":{"1":"open"}}},
			{"index":1,"name":"total","table":"app.orders","column":"total","aggregate":"sum","measure":"paid_revenue",
				"unit":{"unit":"minor","scale":2,"currencyColumn":"currency","currencyOutput":"state"}}],
		"provenance":{"provenanceFidelity":"full","tables":["app.orders"]},"derivation":{"mode":"sql-only"},"verification":{"checks":[{"name":"n"}]},
		"confirmedSemantics":[{"id":"c1","version":1,"sourceSchema":"app","sourceTable":"orders","sourceColumn":"state","proofKind":"proven_join",
			"confirmedBy":"owner-name","confirmedAt":"2026-12-01T00:00:00Z","promotionRecordDigest":"owner-digest"}],
		"driftedSemantics":[{"id":"c2","version":2,"reason":"changed","target":{"kind":"lookup_table","sourceSchema":"app","sourceTable":"orders","sourceColumn":"kind","categoryOrScope":"k"}}],
		"receipt":"` + receipt + `"}`
}

// spots calls visit for each value inside root, with a function that replaces
// it. visit must put the value back.
func spots(root any, path string, visit func(path string, value any, replace func(any))) {
	switch node := root.(type) {
	case map[string]any:
		for name, value := range node {
			name := name
			visit(path+"."+name, value, func(v any) { node[name] = v })
			spots(value, path+"."+name, visit)
		}
	case []any:
		for i, value := range node {
			i := i
			visit(fmt.Sprintf("%s[%d]", path, i), value, func(v any) { node[i] = v })
			spots(value, fmt.Sprintf("%s[%d]", path, i), visit)
		}
	}
}

func encodeJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

type answering func() (status int, body string)

func (answer answering) RoundTrip(*http.Request) (*http.Response, error) {
	status, body := answer()
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// answered is a tenant server whose API answers every request with body. It
// opens no port, because these tests try thousands of replies.
func answered(status int, body string) *Server {
	client := &http.Client{Transport: answering(func() (int, string) { return status, body })}
	return &Server{client: &kaizenAPIClient{baseURL: "http://api.test", apiKey: tenantKey, httpClient: client}}
}

// hidesArtifacts runs one tool call against body and checks both outputs.
func hidesArtifacts(t *testing.T, name, tool, args string, status int, body string) (map[string]any, bool) {
	t.Helper()
	s := answered(status, body)
	content, encoded, failed := callTool(t, s, tool, args)
	if bytes.Contains(encoded, []byte("kzr_v1.")) || bytes.Contains(encoded, []byte("kzc_v1.")) || bytes.Contains(encoded, []byte("kzt_v1.")) {
		t.Errorf("%s: the tool shows an artifact: %s", name, encoded)
	}
	if held := len(s.contexts.held) + len(s.clarifications.held); failed && held != 0 {
		t.Errorf("%s: a refused reply left %d handles", name, held)
	}
	return content, failed
}

func TestTenantReplyIsShownInFull(t *testing.T) {
	receipt := fullReceipt()
	content, failed := hidesArtifacts(t, "full reply", interactiveTool, askArgs, 200, fullReply(receipt))
	var want map[string]any
	if err := json.Unmarshal([]byte(fullReply(receipt)), &want); err != nil {
		t.Fatal(err)
	}
	delete(want, "receipt")
	want["contextId"] = content["contextId"]
	claim := want["confirmedSemantics"].([]any)[0].(map[string]any)
	for _, private := range []string{"confirmedBy", "confirmedAt", "promotionRecordDigest"} {
		delete(claim, private)
	}
	if failed || content["contextId"] == nil || !reflect.DeepEqual(content, want) {
		t.Errorf("got %s\nwant %s", encodeJSON(t, content), encodeJSON(t, want))
	}
}

// Wherever a reply puts an artifact, neither output has it: in place of any
// value, in any name, inside a member that is not known here, or below a value
// of another type.
func TestTenantRepliesNeverShowArtifacts(t *testing.T) {
	receipt, now := fullReceipt(), time.Now().Add(time.Hour)
	for _, reply := range []struct{ name, tool, args, body, own string }{
		{"completed", interactiveTool, askArgs, fullReply(receipt), ".receipt"},
		{"verified", tenantSQLVerifyTool, `{"dialect":"postgres","sql":"` + receiptSQL + `"}`, fullReply(receipt), ".receipt"},
		{"clarification", interactiveTool, choiceAsk, clarificationReply(now), ".clarification.clarificationToken"},
		{"unasked clarification", interactiveTool, askArgs, clarificationReply(now), ""},
		{"abstained", interactiveTool, askArgs, `{"status":"abstained","code":"model_abstained","confirmedSemantics":[],"driftedSemantics":[{"reason":"changed"}]}`, ""},
		{"rejected", interactiveTool, askArgs, `{"status":"rejected","result":{"sql":"","error":"refused"}}`, ""},
		{"future", interactiveTool, askArgs, `{"status":"deferred","later":{"at":"x"}}`, ""},
	} {
		if _, failed := hidesArtifacts(t, reply.name, reply.tool, reply.args, 200, reply.body); failed != (reply.name == "unasked clarification" || reply.name == "rejected" || reply.name == "future") {
			t.Fatalf("%s: the reply itself is refused: %t", reply.name, failed)
		}
		var root map[string]any
		if err := json.Unmarshal([]byte(reply.body), &root); err != nil {
			t.Fatal(err)
		}
		tried := 0
		try := func(name string) {
			tried++
			hidesArtifacts(t, reply.name+": "+name, reply.tool, reply.args, 200, encodeJSON(t, root))
		}
		for _, artifact := range []string{receipt, testClarificationToken, "text kzr_v1.test.test", "kzc_v1.test.test"} {
			root["unexpected"] = map[string]any{"receipt": artifact}
			root[artifact] = 1
			try("unknown members at the top")
			delete(root, "unexpected")
			delete(root, artifact)
			spots(root, "", func(path string, value any, replace func(any)) {
				for _, other := range []any{artifact, map[string]any{"clarificationToken": artifact}, []any{artifact}, map[string]any{artifact: true}} {
					if text, isText := other.(string); path != reply.own || !isText || strings.HasPrefix(text, "text ") {
						replace(other)
						try(path + " = " + encodeJSON(t, other))
					}
				}
				if members, ok := value.(map[string]any); ok {
					members["unexpected"], members[artifact] = artifact, "x"
					replace(members)
					try(path + " with unknown members")
					delete(members, "unexpected")
					delete(members, artifact)
				}
				replace(value)
			})
		}
		if tried < 10 {
			t.Errorf("%s: only %d replies tried", reply.name, tried)
		}
	}
	// Nor does a refusal of the API.
	for _, status := range []int{400, 401, 403, 404, 409, 429, 500, 503} {
		for _, body := range []string{
			`{"error":"bad kzc_v1.test.test","code":"clarification_token_invalid"}`, `{"error":"bad","code":"kzr_v1.test.test"}`,
			`{"error":"followUp kzr_v1.test.test","code":"followup_receipt_invalid","followUp":{"receipt":"kzr_v1.test.test"}}`,
			`{"error":{"kzc_v1.test.test":1}}`, `kzr_v1.test.test`,
		} {
			for _, call := range [][2]string{{interactiveTool, askArgs}, {interactiveTool, choiceAsk}, {tenantSQLVerifyTool, verifyArgs}} {
				if _, failed := hidesArtifacts(t, body, call[0], call[1], status, body); !failed {
					t.Errorf("%d %s: not an error", status, body)
				}
			}
		}
	}
}

// A completed reply that also says something else, or that has a member of
// another type, is not an answer.
func TestTenantCompletedReplyForm(t *testing.T) {
	receipt := fullReceipt()
	valid := fullReply(receipt)
	for name, change := range map[string][2]string{
		"asks too":                {`"status"`, `"clarification":{"question":"private"},"status"`},
		"asks with a token":       {`"status"`, `"clarification":{"clarificationToken":"kzc_v1.test.test"},"status"`},
		"refuses too":             {`"status"`, `"refusal":{"reason":"private"},"status"`},
		"has a code":              {`"status"`, `"code":"private","status"`},
		"has an error":            {`"explanation":"Lists orders."`, `"error":"private"`},
		"has another error":       {`"explanation":"Lists orders."`, `"error":{"text":"private"}`},
		"asks in the result":      {`"explanation":"Lists orders."`, `"clarification":{"question":"private"}`},
		"abstains in the result":  {`"explanation":"Lists orders."`, `"abstain":{"reason":"private"}`},
		"explanation object":      {`"Lists orders."`, `{"private":1}`},
		"rows object":             {`[{"id":7,"note":"a","tags":["b",null]}]`, `{"private":1}`},
		"row text":                {`{"id":7,"note":"a","tags":["b",null]}`, `"private"`},
		"table object":            {`"tables":["app.orders"],"warnings"`, `"tables":[{"private":1}],"warnings"`},
		"text cap":                {`"cap":1000,"sqlLimit"`, `"cap":"private","sqlLimit"`},
		"probed":                  {`"probe":false`, `"probe":true`},
		"probe requested":         {`"probeRequested":false`, `"probeRequested":true`},
		"summary text object":     {`"Reads app.orders."`, `{"private":1}`},
		"summary read text":       {`[{"table":"app.orders"}]`, `["private"]`},
		"derivation text":         {`{"mode":"sql-only"}`, `"private"`},
		"another contract":        {`"contractHash":"2`, `"contractHash":"3`},
		"a contract gone":         {`"reporting":{`, `"later":{`},
		"a time zone":             {`"contractRevision":7`, `"contractRevision":7,"timezone":"private"`},
		"metadata text":           {`"enum":{"type":"integer","values":{"1":"open"}}`, `"enum":"private"`},
		"a unit object":           {`"unit":"minor","scale"`, `"unit":{"private":1},"scale"`},
		"claim version too large": {`"id":"c1","version":1`, `"id":"c1","version":"private"`},
		"drift scope object":      {`"categoryOrScope":"k"`, `"categoryOrScope":{"private":1}`},
	} {
		if strings.Count(valid, change[0]) != 1 {
			t.Fatalf("%s: %q is not in the reply once", name, change[0])
		}
		s := answered(200, strings.Replace(valid, change[0], change[1], 1))
		if content, encoded, failed := callTool(t, s, interactiveTool, askArgs); !failed || content != nil || len(s.contexts.held) != 0 || bytes.Contains(encoded, []byte("private")) || bytes.Contains(encoded, []byte("SELECT")) {
			t.Errorf("%s: %s", name, encoded)
		}
	}
	// A later API can add members. They are not shown, and the answer is.
	later := strings.NewReplacer(`"status"`, `"later":"private","status"`, `"sql":`, `"later":"private","sql":`, `"cap":1000,"sqlLimit"`, `"later":"private","cap":1000,"sqlLimit"`,
		`"reason"`, `"later":"private","reason"`, `"verified"`, `"later":"private","verified"`, `"detail"`, `"later":{"private":1},"detail"`).Replace(valid)
	s := answered(200, later)
	if content, encoded, failed := callTool(t, s, interactiveTool, askArgs); failed || content["contextId"] == nil || bytes.Contains(encoded, []byte("private")) {
		t.Errorf("later members: %s", encoded)
	}
	// Null is an absent member.
	s = answered(200, strings.NewReplacer(`"Lists orders."`, `null`, `"status"`, `"clarification":null,"refusal":null,"code":"","status"`).Replace(valid))
	if content, encoded, failed := callTool(t, s, interactiveTool, askArgs); failed || content["contextId"] == nil || bytes.Contains(encoded, []byte("explanation")) {
		t.Errorf("null members: %s", encoded)
	}
}

func TestTenantClarificationMembers(t *testing.T) {
	valid := clarificationReply(time.Now().Add(time.Hour))
	const table, column = `"ref":{"kind":"table","table":"orders","tenantSchema":true}`, `"ref":{"kind":"time_column","table":"app.orders","column":"made_at"}`
	ref := func(members string) [2]string { return [2]string{table, `"ref":{` + members + `}`} }
	for name, change := range map[string][2]string{
		"an answer too":          {`"status"`, `"result":{"sql":"private"},"status"`},
		"a receipt too":          {`"status"`, `"receipt":"kzr_v1.test.test","status"`},
		"a scope too":            {`"status"`, `"tenantScope":{"verified":true},"status"`},
		"a refusal too":          {`"status"`, `"refusal":{"reason":"private"},"status"`},
		"a code too":             {`"status"`, `"code":"private","status"`},
		"description object":     {`"Your orders"`, `{"text":"kzr_v1.test.test"}`},
		"description list":       {`"Your orders"`, `["private"]`},
		"description number":     {`"Your orders"`, `5`},
		"description artifact":   {`"Your orders"`, `"kzc_v1.test.test"`},
		"label artifact":         {`"label":"orders"`, `"label":"kzc_v1.test.test"`},
		"id artifact":            {`"id":"o2"`, `"id":"kzc_v1.test.test"`},
		"question artifact":      {`Which date`, `kzr_v1.test.test`},
		"the same id twice":      {`"id":"o2"`, `"id":"o1"`},
		"null reference":         {table, `"ref":null`},
		"table object":           ref(`"kind":"table","table":{"receipt":"kzr_v1.test.test"}`),
		"schema flag text":       ref(`"kind":"table","table":"orders","tenantSchema":"private"`),
		"no table":               ref(`"kind":"table"`),
		"a table without schema": ref(`"kind":"table","table":"orders"`),
		"a schema of the tenant": ref(`"kind":"table","table":"app.orders","tenantSchema":true`),
		"a table and a column":   ref(`"kind":"table","table":"app.orders","column":"id"`),
		"a table of three parts": ref(`"kind":"table","table":"a.b.c"`),
		"words for a table":      ref(`"kind":"table","table":"app.orders; private"`),
		"no column":              ref(`"kind":"column","table":"app.orders"`),
		"a column and a name":    ref(`"kind":"column","table":"app.orders","column":"id","name":"n"`),
		"words for a column":     ref(`"kind":"time_column","table":"app.orders","column":"private words"`),
		"no enum code":           ref(`"kind":"enum_value","table":"app.orders","column":"status"`),
		"a comment as enum code": ref(`"kind":"enum_value","table":"app.orders","column":"status","code":"a--b"`),
		"words for a measure":    ref(`"kind":"measure","name":"Private words"`),
		"a measure in a table":   ref(`"kind":"measure","name":"revenue","table":"app.orders"`),
		"a measure of a tenant":  ref(`"kind":"measure","name":"revenue","tenantSchema":true`),
		"a kind object":          ref(`"kind":{"private":1}`),
	} {
		if strings.Count(valid, change[0]) != 1 {
			t.Fatalf("%s: %q is not in the reply once", name, change[0])
		}
		s := answered(200, strings.Replace(valid, change[0], change[1], 1))
		if content, encoded, failed := callTool(t, s, interactiveTool, choiceAsk); !failed || content != nil || len(s.clarifications.held)+len(s.contexts.held) != 0 || errorText(t, encoded) != "tenant clarification is not valid" {
			t.Errorf("%s: %s", name, encoded)
		}
	}
	for _, members := range []string{
		`"kind":"table","table":"app.orders"`, `"kind":"table","table":"app.orders","tenantSchema":false`, `"kind":"column","table":"orders","tenantSchema":true,"column":"id"`,
		`"kind":"enum_value","table":"app.orders","column":"status","code":"-1"`, `"kind":"enum_value","table":"app.orders","column":"status","code":"in progress"`, `"kind":"measure","name":"revenue"`,
	} {
		s := answered(200, strings.NewReplacer(table, `"ref":{`+members+`}`, column, column).Replace(valid))
		content, _, _ := callTool(t, s, interactiveTool, choiceAsk)
		handleOf(t, content)
		if got := encodeJSON(t, content["clarification"].(map[string]any)["options"].([]any)[1].(map[string]any)["ref"]); len(got) != len(members)+2 {
			t.Errorf("reference {%s} is shown as %s", members, got)
		}
	}
}

// An abstention withholds the answer. One that also answers, asks, refuses or
// claims a proof is refused by both tenant tools.
func TestTenantAbstentionForm(t *testing.T) {
	call := func(tool, members string) (map[string]any, []byte, bool) {
		args := map[string]string{interactiveTool: askArgs, tenantSQLVerifyTool: verifyArgs}[tool]
		return callTool(t, answered(200, `{"status":"abstained","code":"tenant_scope_unproven",`+members+`}`), tool, args)
	}
	for _, tool := range []string{interactiveTool, tenantSQLVerifyTool} {
		for _, members := range []string{
			`"result":{"sql":"private"}`, `"result":{"sql":"","rows":[{"private":1}]}`, `"result":{"sql":"","explanation":"private"}`, `"result":{}`, `"result":"private"`,
			`"result":{"sql":"","warnings":["private"]}`, // of a stored reply, which no tenant has
			`"clarification":{"question":"private"}`, `"clarification":null`, `"provenance":{"private":1}`,
			`"confirmedSemantics":[{"id":"c1","version":1,"sourceSchema":"app","sourceTable":"orders","sourceColumn":"private","proofKind":"proven_join","confirmedBy":"o","confirmedAt":"t","promotionRecordDigest":"d"}]`,
			`"driftedSemantics":[{"id":"private"}]`, `"driftedSemantics":"private"`,
			`"receipt":"private"`, `"refusal":{"reason":"private"}`, `"tenantScope":` + tenantReceipt, `"rowBound":{"cap":1000}`, `"scopeSummary":{"text":"private"}`,
		} {
			if content, encoded, failed := call(tool, members); !failed || content != nil || errorText(t, encoded) != "tenant reply is not valid" {
				t.Errorf("%s: %s: %s", tool, members, encoded)
			}
		}
		for _, members := range []string{
			`"result":null`, `"receipt":"","refusal":null,"tenantScope":null`, `"confirmedSemantics":[],"driftedSemantics":[{"reason":"private"}]`, `"metric":{"private":1},"later":"private"`,
		} {
			if content, encoded, failed := call(tool, members); failed || !reflect.DeepEqual(content, map[string]any{"status": "abstained", "code": "tenant_scope_unproven"}) || bytes.Contains(encoded, []byte("private")) {
				t.Errorf("%s: %s: %s", tool, members, encoded)
			}
		}
	}
}

func TestTenantAbstentionCode(t *testing.T) {
	for code, shown := range map[string]bool{
		`"model_abstained"`: true, `"kzr_v1.test.test"`: false, `"Private words"`: false, `{"receipt":"kzr_v1.test.test"}`: false, `""`: false, `"` + strings.Repeat("a", 65) + `"`: false,
	} {
		content, failed := hidesArtifacts(t, code, interactiveTool, askArgs, 200, `{"status":"abstained","code":`+code+`}`)
		if failed || content["status"] != "abstained" || (content["code"] != nil) != shown {
			t.Errorf("%s: %v", code, content)
		}
	}
}

// The last check stands by itself, whatever the code before it lets through.
func TestWithoutArtifacts(t *testing.T) {
	clean, failure := map[string]any{"status": "completed", "contextId": "ctx_1"}, errors.New("tenant query failed")
	if data, err := withoutArtifacts(clean, nil); err != nil || !reflect.DeepEqual(data, clean) {
		t.Errorf("clean reply: %v, %v", data, err)
	}
	if data, err := withoutArtifacts(nil, failure); err != failure || data != nil {
		t.Errorf("clean error: %v, %v", data, err)
	}
	for name, tc := range map[string]struct {
		data map[string]any
		err  error
	}{
		"value":      {data: map[string]any{"a": []any{map[string]any{"b": "x kzr_v1.a.b"}}}},
		"name":       {data: map[string]any{"kzc_v1.a.b": 1}},
		"error":      {err: errors.New("bad kzc_v1.a.b")},
		"wrapped":    {err: fmt.Errorf("call: %w", &typedBodyError{Msg: "m", Body: map[string]any{"receipt": "kzr_v1.a.b"}})},
		"error name": {err: &typedBodyError{Msg: "m", Body: map[string]any{"kzr_v1.a.b": 1}}},
	} {
		if data, err := withoutArtifacts(tc.data, tc.err); data != nil || err != errReplyWithheld {
			t.Errorf("%s: %v, %v", name, data, err)
		}
	}

	// handleToolCall runs it for every tenant tool. The filter before it is off here.
	filter := completedReply
	t.Cleanup(func() { completedReply = filter })
	completedReply = func(value any) (any, bool) { return value, true }
	content, encoded, failed := callTool(t, answered(200, fullReply(fullReceipt())), interactiveTool, askArgs)
	if !failed || content != nil || !bytes.Contains(encoded, []byte(errReplyWithheld.Error())) || bytes.Contains(encoded, []byte("kzr_v1.")) {
		t.Errorf("tool output = %s", encoded)
	}
}
