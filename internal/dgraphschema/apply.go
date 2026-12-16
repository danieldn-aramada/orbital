package dgraphschema

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// maxErrorBody bounds how much of a DGraph response an error carries.
const maxErrorBody = 4096

// ResponseError is DGraph refusing a request. DGraph reports most refusals,
// including a refused schema, with HTTP 200 and an `errors` array, so a status
// check alone reads them as success.
type ResponseError struct {
	URL    string
	Status int
	Body   string
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("DGraph refused %s: HTTP %d: %s", e.URL, e.Status, e.Body)
}

// Apply posts sdl to DGraph's /admin/schema. adminURL is the admin endpoint,
// e.g. http://localhost:8080/admin.
func Apply(ctx context.Context, adminURL string, sdl []byte) error {
	return post(ctx, strings.TrimSuffix(adminURL, "/")+"/schema", "application/octet-stream", sdl)
}

// post succeeds only on HTTP 2xx with a JSON body carrying no `errors`.
func post(ctx context.Context, url, contentType string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("post to %s: %w", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response from %s: %w", url, err)
	}

	var result struct {
		Errors []json.RawMessage `json:"errors"`
	}
	decodeErr := json.Unmarshal(raw, &result)
	if resp.StatusCode < 200 || resp.StatusCode > 299 || decodeErr != nil || len(result.Errors) > 0 {
		s := string(raw)
		if len(s) > maxErrorBody {
			s = s[:maxErrorBody] + "…"
		}
		return &ResponseError{URL: url, Status: resp.StatusCode, Body: s}
	}
	return nil
}
