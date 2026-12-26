package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// A receipt and a clarification token name the owner, the source and the tenant's
// hash in readable JSON, and a model reads tool output. So each stays in this
// process, and the tool returns a random handle in its place.

const (
	receiptPrefix       = "kzr_v1."
	clarificationPrefix = "kzc_v1."
	maxHeldArtifacts    = 64 // of each kind
)

// queryContext is what a later question about a reply needs.
type queryContext struct {
	Question string // "" for verified SQL
	SQL      string
	Receipt  string
}

// pendingClarification is what the answer to a clarification needs.
type pendingClarification struct {
	Token   string
	Options []string       // their ids
	Request map[string]any // as it was sent, without clarifications
}

type heldArtifact[T any] struct {
	value   T
	id      string
	expires time.Time // when the artifact does
}

// artifactStore holds the most recently used values, the last one last. Serve
// handles one request at a time, so it needs no lock. The zero value is empty.
type artifactStore[T any] struct{ held []heldArtifact[T] }

func (s *artifactStore[T]) put(prefix string, value T, expires, now time.Time) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	id := prefix + hex.EncodeToString(random[:])
	s.dropExpired(now)
	if len(s.held) >= maxHeldArtifacts {
		s.held = slices.Delete(s.held, 0, len(s.held)-maxHeldArtifacts+1)
	}
	s.held = append(s.held, heldArtifact[T]{value: value, id: id, expires: expires})
	return id, nil
}

func (s *artifactStore[T]) get(id string, now time.Time) (value T, ok bool) {
	s.dropExpired(now)
	i := slices.IndexFunc(s.held, func(a heldArtifact[T]) bool { return a.id == id })
	if i < 0 {
		return value, false
	}
	found := s.held[i]
	s.held = append(slices.Delete(s.held, i, i+1), found)
	return found.value, true
}

func (s *artifactStore[T]) dropExpired(now time.Time) {
	s.held = slices.DeleteFunc(s.held, func(a heldArtifact[T]) bool { return !now.Before(a.expires) })
}

// holdReceipt keeps a completed reply's receipt and gives visible, the part of the
// reply that a model may see, the handle to it. A reply can have no receipt.
func (s *Server) holdReceipt(reply, visible map[string]any, question string, now time.Time) error {
	value, exists := reply["receipt"]
	if !exists {
		return nil
	}
	receipt, _ := value.(string)
	result, _ := reply["result"].(map[string]any)
	sqlText, _ := result["sql"].(string)
	body, ok := strings.CutPrefix(receipt, receiptPrefix)
	payload, _, _ := strings.Cut(body, ".")
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	var claims struct {
		SQLHash      string `json:"sql"`
		ContractHash string `json:"rc"`
		Timezone     string `json:"tz"`
		Expires      int64  `json:"exp"`
	}
	reporting, _ := reply["reporting"].(map[string]any)
	contract, _ := reporting["contractHash"].(string)
	// The key is Kaizen's, so this finds a mixed-up reply and proves nothing.
	if sum := sha256.Sum256([]byte(sqlText)); !ok || err != nil || json.Unmarshal(raw, &claims) != nil || claims.SQLHash != hex.EncodeToString(sum[:]) ||
		claims.ContractHash != contract || claims.Timezone != "" {
		return errors.New("tenant receipt does not match the reply")
	}
	id, err := s.contexts.put("ctx_", queryContext{Question: question, SQL: sqlText, Receipt: receipt}, time.Unix(claims.Expires, 0), now)
	if err != nil {
		return errors.New("tenant receipt could not be kept")
	}
	visible["contextId"] = id
	return nil
}

// holdClarification returns the part of a needs_clarification reply that a model
// may see, with the handle under which this process keeps the rest.
func (s *Server) holdClarification(reply, request map[string]any, now time.Time) (map[string]any, error) {
	invalid := errors.New("tenant clarification is not valid")
	if validateAkumaInteractiveResponse(reply) != nil || given(reply, "result", "receipt", "refusal", "code", "tenantScope", "rowBound", "scopeSummary", "reporting", "columnMetadata") {
		return nil, invalid
	}
	value, ok := clarificationForm(reply["clarification"])
	if !ok {
		return nil, invalid
	}
	// The members that are read without a check have just been checked.
	visible, token := value.(map[string]any), reply["clarification"].(map[string]any)["clarificationToken"].(string)
	options := visible["options"].([]any)
	expires, err := time.Parse(time.RFC3339, visible["expiresAt"].(string))
	if err != nil || visible["kind"] != "tenant_stateless" || !strings.HasPrefix(token, clarificationPrefix) || len(options) > 3 {
		return nil, invalid
	}
	pending := pendingClarification{Token: token, Request: maps.Clone(request)}
	delete(pending.Request, "clarifications")
	for _, value := range options {
		option := value.(map[string]any)
		id := option["id"].(string)
		if option["ref"] == nil || slices.Contains(pending.Options, id) {
			return nil, invalid
		}
		pending.Options = append(pending.Options, id)
	}
	id, err := s.clarifications.put("clr_", pending, expires, now)
	if err != nil {
		return nil, errors.New("tenant clarification could not be kept")
	}
	visible["clarificationId"] = id
	return map[string]any{"status": reply["status"], "clarification": visible}, nil
}
