package mcp

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// What a model may see of a tenant reply. A reply is copied member by member, so
// a member that this version does not know is left out, and one that has another
// type than the API documents, or that shows a signed artifact, refuses the whole
// reply. withoutArtifacts checks the result once more for every tenant tool.

var (
	// signedArtifact starts a receipt, a clarification token and a tenant token.
	signedArtifact = regexp.MustCompile(`kz[rct]_v[0-9]+\.`)

	errTenantReply    = errors.New("tenant reply is not valid")
	errReplyWithheld  = errors.New("tenant reply was withheld")
	abstentionCode    = regexp.MustCompile(`\A[a-z][a-z0-9_]{0,63}\z`)
	identifier        = regexp.MustCompile(`\A[A-Za-z_][A-Za-z0-9_]{0,62}\z`)
	qualifiedName     = regexp.MustCompile(`\A[A-Za-z_][A-Za-z0-9_]{0,62}\.[A-Za-z_][A-Za-z0-9_]{0,62}\z`)
	measureName       = regexp.MustCompile(`\A[a-z][a-z0-9_]{0,47}\z`)
	enumCode          = regexp.MustCompile(`\A[A-Za-z0-9_.:+-](?:[A-Za-z0-9_.:+ -]{0,62}[A-Za-z0-9_.:+-])?\z`)
	completedReply    = object(completedMembers)
	clarificationForm = object(map[string]form{"kind": text, "question": text, "expiresAt": text, "options": list(object(map[string]form{
		"id": text, "label": text, "description": text, "ref": reference,
	}))})
)

var completedMembers = map[string]form{
	"status": text,
	"result": object(map[string]form{"sql": text, "rows": list(openObject), "explanation": text, "tables": list(text), "warnings": list(text)}),
	"tenantScope": object(map[string]form{
		"mode": text, "verified": flag, "scopedTables": number, "sharedReferenceTables": number, "rlsArmed": flag, "checker": text,
	}),
	// This server never asks for the row probe.
	"rowBound": object(map[string]form{"cap": number, "sqlLimit": number, "source": text, "probe": off, "probeRequested": off, "offset": number}),
	"scopeSummary": object(map[string]form{
		"version": number, "detail": text, "complete": flag, "text": text, "reads": list(openObject), "tenant": openObject, "structure": openObject,
		"filters": list(openObject), "unlisted": openObject, "grouping": list(openObject), "units": list(openObject), "sort": list(openObject), "limit": openObject,
	}),
	// validReporting has checked both, and that there is no time zone.
	"reporting": object(map[string]form{
		"verified": flag, "checker": text, "contractRevision": number, "contractHash": text,
		"rules": object(map[string]form{"requiredFilters": number, "enumColumns": number, "unitColumns": number, "measures": list(text)}),
	}),
	"columnMetadata": list(object(map[string]form{
		"index": number, "name": text, "table": text, "column": text, "aggregate": text, "measure": text,
		"enum": object(map[string]form{"type": text, "values": openObject}),
		"unit": object(map[string]form{"unit": text, "scale": number, "currencyColumn": text, "currency": text, "currencyOutput": text}),
	})),
	"provenance":   openObject,
	"derivation":   openObject,
	"verification": openObject,
	// Who confirmed a decode, when, and its record are the owner's.
	"confirmedSemantics": list(object(map[string]form{
		"id": text, "version": number, "sourceSchema": text, "sourceTable": text, "sourceColumn": text, "proofKind": text,
	})),
	"driftedSemantics": list(object(map[string]form{"id": text, "version": number, "reason": text, "target": object(map[string]form{
		"kind": text, "sourceSchema": text, "sourceTable": text, "sourceColumn": text, "categoryOrScope": text,
	})})),
}

// form returns what a model may see of a value, and false for a value that does
// not belong in its place.
type form func(value any) (visible any, ok bool)

// object keeps the named members. Null is an absent member.
func object(members map[string]form) form {
	return func(value any) (any, bool) {
		from, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		to := map[string]any{}
		for name, member := range members {
			if from[name] == nil {
				continue
			}
			visible, ok := member(from[name])
			if !ok {
				return nil, false
			}
			to[name] = visible
		}
		return to, true
	}
}

func list(item form) form {
	return func(value any) (any, bool) {
		from, ok := value.([]any)
		to := make([]any, len(from))
		for i := range from {
			visible, valid := item(from[i])
			to[i], ok = visible, ok && valid
		}
		return to, ok
	}
}

func text(value any) (any, bool) {
	s, ok := value.(string)
	return s, ok && !signedArtifact.MatchString(s)
}

func flag(value any) (any, bool) {
	b, ok := value.(bool)
	return b, ok
}

func off(value any) (any, bool) { return value, value == false }

func number(value any) (any, bool) {
	n, ok := value.(float64)
	return n, ok
}

// openObject is an object whose members the API does not fix, such as a row.
func openObject(value any) (any, bool) {
	members, ok := value.(map[string]any)
	return members, ok && !showsArtifact(members)
}

// reference is the catalog item that one option of a clarification stands for:
// exactly the members of its kind, each as the API spells names.
func reference(value any) (any, bool) {
	visible, ok := object(map[string]form{"kind": text, "table": text, "tenantSchema": flag, "column": text, "code": text, "name": text})(value)
	if !ok {
		return nil, false
	}
	ref := visible.(map[string]any)
	table := qualifiedName
	if ref["tenantSchema"] == true {
		table = identifier
	}
	var grammar map[string]*regexp.Regexp
	switch ref["kind"] {
	case "table":
		grammar = map[string]*regexp.Regexp{"table": table}
	case "column", "time_column":
		grammar = map[string]*regexp.Regexp{"table": table, "column": identifier}
	case "enum_value":
		grammar = map[string]*regexp.Regexp{"table": table, "column": identifier, "code": enumCode}
	case "measure":
		grammar = map[string]*regexp.Regexp{"name": measureName}
		ok = ref["tenantSchema"] != true
	default:
		return nil, false
	}
	for _, member := range []string{"table", "column", "code", "name"} {
		spelled, _ := ref[member].(string)
		if pattern := grammar[member]; pattern == nil && spelled != "" || pattern != nil && !pattern.MatchString(spelled) {
			return nil, false
		}
	}
	code, _ := ref["code"].(string)
	return ref, ok && !strings.Contains(code, "--")
}

// given reports whether from has any of the named members, other than as null or
// as empty text.
func given(from map[string]any, names ...string) bool {
	for _, name := range names {
		if value := from[name]; value != nil && value != "" {
			return true
		}
	}
	return false
}

// showsArtifact looks in the JSON of value, names of members included.
func showsArtifact(value any) bool {
	encoded, err := json.Marshal(value)
	return err != nil || signedArtifact.Match(encoded)
}

// withoutArtifacts is the last check of a tenant tool, before its text and its
// structured content are built from the same values.
func withoutArtifacts(data map[string]any, err error) (map[string]any, error) {
	var typed *typedBodyError
	shown := showsArtifact(data)
	if err != nil {
		shown = shown || showsArtifact(err.Error())
	}
	if errors.As(err, &typed) {
		shown = shown || showsArtifact(typed.Body)
	}
	if shown {
		return nil, errReplyWithheld
	}
	return data, err
}
