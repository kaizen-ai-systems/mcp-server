package mcp

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Invariants:
//  1. A receipt or a clarification token never reaches tool output, in whatever
//     member the API puts it (tenant_visible.go). The model sees a handle, and
//     this process puts the artifact into the next request.
//  2. A clarification is answered with the request that led to it. No argument of
//     the answering call changes that request.
//  3. Tool output repeats no refusal of the API. The two below are fixed texts.

var (
	errClarificationGone = errors.New("this clarification can no longer be answered: ask the question again")
	errEarlierAnswerGone = errors.New("the earlier answer can no longer be used: ask the whole question again")
)

// optionalMembers are extras. An API without the feature names the member in its
// refusal and an older one calls the request invalid JSON, both before any work.
// So the question is asked again without it, in this order.
var optionalMembers = []string{"clarifications", "receipts"}

func (s *Server) callTenantQuery(ctx context.Context, args map[string]any) (map[string]any, error) {
	request, err := s.tenantQueryRequest(args, time.Now())
	if err != nil {
		return nil, err
	}
	var dropped []string
	for {
		data, err := s.client.call(ctx, http.MethodPost, "/v1/akuma/queries/interactive", request)
		if err == nil {
			// The members were the reason.
			s.refusedMembers = append(s.refusedMembers, dropped...)
			return s.tenantInteractiveResponse(data, request)
		}
		member := refusedMember(err, request)
		if member == "" {
			return nil, tenantQueryError(err)
		}
		delete(request, member)
		dropped = append(dropped, member)
	}
}

func refusedMember(err error, request map[string]any) string {
	var refused *apiCallError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
		return ""
	}
	for _, member := range optionalMembers {
		if request[member] != nil && (strings.Contains(refused.Msg, member) || strings.Contains(refused.Msg, "invalid JSON")) {
			return member
		}
	}
	return ""
}

// tenantQueryError says which artifact to give up, and nothing else.
func tenantQueryError(err error) error {
	var refused *apiCallError
	if errors.As(err, &refused) && (refused.Status == http.StatusBadRequest || refused.Status == http.StatusConflict) {
		code, _ := refused.Body["code"].(string)
		switch {
		case strings.HasPrefix(code, "clarification_") || strings.Contains(refused.Msg, "clarifications"):
			return errClarificationGone
		case strings.HasPrefix(code, "followup_") || strings.Contains(refused.Msg, "follow-up") || strings.Contains(refused.Msg, "followUp"):
			return errEarlierAnswerGone
		}
	}
	return errors.New("tenant query failed")
}

// tenantQueryRequest builds the API request from the arguments of a tool call and
// from what this process keeps.
func (s *Server) tenantQueryRequest(args map[string]any, now time.Time) (map[string]any, error) {
	if reply := args["clarificationReply"]; reply != nil {
		for name, value := range args {
			if name != "clarificationReply" && value != nil && value != false {
				return nil, errors.New("clarificationReply takes no other argument: it answers the original question")
			}
		}
		members, _ := reply.(map[string]any)
		id, _ := members["clarificationId"].(string)
		optionID, _ := members["optionId"].(string)
		held, ok := s.clarifications.get(id, now)
		if !ok {
			return nil, errClarificationGone
		}
		if !slices.Contains(held.Options, optionID) {
			return nil, errors.New("optionId is not an option of this clarification")
		}
		request := maps.Clone(held.Request)
		request["clarificationReply"] = map[string]any{"token": held.Token, "optionId": optionID}
		return request, nil
	}

	dialect, err := tenantDialect(args)
	if err != nil {
		return nil, err
	}
	prompt, _ := args["prompt"].(string)
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("prompt is required")
	}
	request := map[string]any{"dialect": dialect, "prompt": prompt, "receipts": "signed"}
	if mode, ok := args["mode"]; ok {
		request["mode"] = mode
	}
	switch allow := args["allowClarification"]; allow {
	case nil, false:
	case true:
		if mode := args["mode"]; mode != nil && mode != "" && mode != "sql-only" {
			return nil, errors.New("allowClarification requires sql-only mode")
		}
		request["clarifications"] = "stateless"
	default:
		return nil, errors.New("allowClarification must be true or false")
	}
	if followUp := args["followUp"]; followUp != nil {
		members, _ := followUp.(map[string]any)
		id, _ := members["contextId"].(string)
		held, ok := s.contexts.get(id, now)
		if !ok {
			return nil, errEarlierAnswerGone
		}
		if held.Question == "" {
			return nil, errors.New("contextId is from akuma.verify_tenant_sql, which answers no question: ask the whole question")
		}
		request["followUp"] = map[string]any{"priorQuestion": held.Question, "priorSql": held.SQL, "receipt": held.Receipt}
	}
	for _, member := range s.refusedMembers {
		delete(request, member)
	}
	return request, nil
}
