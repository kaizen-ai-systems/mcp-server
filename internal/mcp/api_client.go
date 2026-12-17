package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type kaizenAPIClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
}

func newKaizenAPIClient() *kaizenAPIClient {
	baseURL := strings.TrimRight(getEnv("KAIZEN_API_BASE_URL", "http://localhost:8080"), "/")
	return &kaizenAPIClient{
		baseURL: baseURL,
		apiKey:  os.Getenv("KAIZEN_API_KEY"),
		httpClient: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

func (c *kaizenAPIClient) call(ctx context.Context, method, path string, payload interface{}) (map[string]interface{}, error) {
	return c.callWithHeaders(ctx, method, path, payload, nil)
}

// callWithHeaders is identical to call but lets callers attach extra request
// headers (e.g., Idempotency-Key on the clarification consume path). Header
// keys are added verbatim; trimmed empty values are skipped so callers can
// pass unconditional maps.
func (c *kaizenAPIClient) callWithHeaders(ctx context.Context, method, path string, payload interface{}, headers map[string]string) (map[string]interface{}, error) {
	apiKey := strings.TrimSpace(c.apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("KAIZEN_API_KEY is not set")
	}

	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request payload: %w", err)
		}
		body = bytes.NewBuffer(raw)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s", serverName, serverVersion))
	if payload != nil && method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if strings.TrimSpace(v) == "" {
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var decoded map[string]interface{}
	if len(respBody) > 0 {
		if err := json.Unmarshal(respBody, &decoded); err != nil {
			if resp.StatusCode < 400 {
				return nil, fmt.Errorf("failed to decode response: %w", err)
			}
			decoded = nil
		}
	}
	if decoded == nil && (len(respBody) == 0 || resp.StatusCode >= 400) {
		decoded = map[string]interface{}{}
	}

	if resp.StatusCode >= 400 {
		msg := "Kaizen API request failed"
		if v, ok := decoded["error"].(string); ok && v != "" {
			msg = v
		}
		return nil, &apiCallError{
			Status: resp.StatusCode,
			Body:   decoded,
			Msg:    fmt.Sprintf("%s (status=%d)", msg, resp.StatusCode),
		}
	}

	return decoded, nil
}

// apiCallError lets dispatchers recover the typed response body for
// non-2xx statuses where the body carries protocol-level signal (notably
// 429 {status:"dropped",triggeredBy:...} and 409 {status:"stale"} on the
// 8.2-public live-pricing surface). Callers that need the body do
// errors.As + check Status; callers that don't see only the err string.
type apiCallError struct {
	Status int
	Body   map[string]interface{}
	Msg    string
}

func (e *apiCallError) Error() string { return e.Msg }

func getEnv(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}
