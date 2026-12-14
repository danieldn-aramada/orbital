package handler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/armada/orbital/internal/approval"
)

// stubSchema answers TypeSchemas with a fixed map; the merge read needs nothing else.
type stubSchema struct {
	types map[string]approval.TypeSchema
}

func (s stubSchema) NamespaceExists(context.Context, string) (bool, error) { return true, nil }
func (s stubSchema) ResolveEntities(context.Context, []string) (map[string]approval.EntityRef, error) {
	return nil, nil
}
func (s stubSchema) TypeSchemas(context.Context, []string) (map[string]approval.TypeSchema, error) {
	return s.types, nil
}

// A read that DGraph refuses must fail the merge before anything is written.
// It used to come back as "no entity", send the item down the create path, and
// report the change request merged with nothing applied.
func TestFetchMergeTargets_ReadErrorFailsTheMerge(t *testing.T) {
	var mutations int
	dgraph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "mutation") {
			mutations++
		}
		_, _ = w.Write([]byte(`{"errors":[{"message":"Field \"rack\" of type \"Rack\" must have a selection of subfields."}]}`))
	}))
	defer dgraph.Close()

	h := &ChangeRequest{
		gql:    &GraphQL{dgraphURL: dgraph.URL, logger: slog.Default()},
		schema: stubSchema{types: map[string]approval.TypeSchema{"Server": {Fields: map[string]approval.FieldSchema{"rack": {IsEdge: true}}}}},
	}
	_, err := h.fetchMergeTargets(context.Background(), []approval.ChangeItem{
		{OrbID: "ns:server-X", Type: "Server", Op: approval.OpUpdate, Clear: []string{"rack"}},
	})
	if err == nil {
		t.Fatal("fetchMergeTargets returned no error for a refused read")
	}
	if mutations != 0 {
		t.Errorf("%d mutations sent after a refused read, want 0", mutations)
	}
}

// The merge read must select a link by its orbId; a bare link is invalid GraphQL.
func TestFetchMergeTargets_ReadsALinkByOrbID(t *testing.T) {
	var query string
	dgraph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		query = req.Query
		_, _ = w.Write([]byte(`{"data":{"i0":{"version":3,"rack":{"orbId":"ns:rack-1"},"hostname":"h"}}}`))
	}))
	defer dgraph.Close()

	h := &ChangeRequest{
		gql: &GraphQL{dgraphURL: dgraph.URL, logger: slog.Default()},
		schema: stubSchema{types: map[string]approval.TypeSchema{"Server": {Fields: map[string]approval.FieldSchema{
			"rack": {IsEdge: true}, "hostname": {}}}}},
	}
	got, err := h.fetchMergeTargets(context.Background(), []approval.ChangeItem{
		{OrbID: "ns:server-X", Type: "Server", Op: approval.OpUpdate, Clear: []string{"rack", "hostname"}},
	})
	if err != nil {
		t.Fatalf("fetchMergeTargets: %v", err)
	}
	if !strings.Contains(query, "rack { orbId }") {
		t.Errorf("query does not select the link by orbId: %s", query)
	}
	if strings.Contains(query, "hostname {") {
		t.Errorf("query gives a plain field a sub-selection: %s", query)
	}
	rack, _ := got["ns:server-X"].Current["rack"].(map[string]any)
	if rack["orbId"] != "ns:rack-1" {
		t.Errorf("current rack = %v, want the orbId the remove needs", got["ns:server-X"].Current["rack"])
	}
}

func TestWroteNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		resp string
		want bool
	}{
		{"matched nothing", `{"data":{"addServer":{"numUids":0}}}`, true},
		{"wrote one", `{"data":{"updateServer":{"numUids":1}}}`, false},
		{"no numUids selected", `{"data":{"updateServer":{"server":[{"orbId":"x"}]}}}`, false},
		{"no data", `{"errors":[{"message":"boom"}]}`, false},
		{"not JSON", `oops`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := wroteNothing([]byte(tc.resp)); got != tc.want {
				t.Errorf("wroteNothing(%s) = %v, want %v", tc.resp, got, tc.want)
			}
		})
	}
}
