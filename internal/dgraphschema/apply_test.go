package dgraphschema

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// DGraph answers a refused schema with HTTP 200 and an errors array, so a
// status-only check (restore's applyBlueSchema) reports a refusal as success.
func TestApply_ErrorsInTheBodyFailEvenOnHTTP200(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"success", 200, `{"data":{"code":"Success","message":"Done"}}`, false},
		{"refused schema on 200", 200, `{"errors":[{"message":"resolving updateGQLSchema failed because input:3: Undefined type NoSuchType."}]}`, true},
		{"not ready on 200", 200, `{"errors":[{"message":"Unavailable: Server not ready."}]}`, true},
		{"server error", 500, `internal error`, true},
		{"non-JSON 200", 200, `<html>proxy</html>`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			err := Apply(context.Background(), srv.URL+"/admin", []byte("type T { id: ID! }"))
			if gotPath != "/admin/schema" {
				t.Fatalf("posted to %q, want /admin/schema", gotPath)
			}
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("want success, got %v", err)
				}
				return
			}
			var ae *ResponseError
			if !errors.As(err, &ae) {
				t.Fatalf("want *ResponseError, got %v", err)
			}
			if ae.Status != tt.status || !strings.Contains(err.Error(), tt.body) {
				t.Fatalf("error must carry the HTTP status and DGraph's body; got %v", err)
			}
		})
	}
}
