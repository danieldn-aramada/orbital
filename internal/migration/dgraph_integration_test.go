//go:build integration

package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/armada/orbital/internal/dgraphschema"
)

// These run against the shared test cluster, so they only ever add a type to the
// real schema, and restore it and delete the version record when they finish.
// testutil imports this package, so the cluster's URLs are read here the way it reads them.

func testDGraphAdminURL() string {
	return envOr("TEST_DGRAPH_ADMIN_URL", "http://localhost:8083/admin")
}
func testDGraphURL() string { return envOr("TEST_DGRAPH_URL", "http://localhost:8083/graphql") }

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

const fooType = "\ntype Foo {\n  id: ID!\n  name: String\n}\n"

func TestDGraph_NoRecordAndDifferentSchemaIsAppliedAndRecorded(t *testing.T) {
	real := startClean(t)

	if err := migrateDGraph(context.Background(), dgraphConfig(t, real+fooType, "v1")); err != nil {
		t.Fatalf("migrateDGraph: %v", err)
	}
	live, err := dgraphschema.Active(context.Background(), testDGraphAdminURL())
	if err != nil {
		t.Fatal(err)
	}
	if live != real+fooType {
		t.Error("DGraph's schema is not the shipped file")
	}
	if got := recorded(t); got != "v1" {
		t.Errorf("recorded version = %q, want v1", got)
	}
}

func TestDGraph_RemovedTypeIsGoneFromGraphQL(t *testing.T) {
	real := startClean(t)
	ctx := context.Background()

	if err := migrateDGraph(ctx, dgraphConfig(t, real+fooType, "v1")); err != nil {
		t.Fatalf("migrate to v1: %v", err)
	}
	if !graphQLHasType(t, "Foo") {
		t.Fatal("Foo is not in /graphql after v1, so its removal would prove nothing")
	}
	if err := migrateDGraph(ctx, dgraphConfig(t, real, "v2")); err != nil {
		t.Fatalf("migrate to v2: %v", err)
	}
	if graphQLHasType(t, "Foo") {
		t.Error("Foo is still in /graphql after v2 removed it")
	}
	if got := recorded(t); got != "v2" {
		t.Errorf("recorded version = %q, want v2", got)
	}
}

func TestDGraph_VersionRecordIsInvisibleThroughGraphQL(t *testing.T) {
	real := startClean(t)

	if err := migrateDGraph(context.Background(), dgraphConfig(t, real, "v1")); err != nil {
		t.Fatalf("migrateDGraph: %v", err)
	}
	if got := recorded(t); got != "v1" {
		t.Fatalf("recorded version = %q, want v1: without a record this test proves nothing", got)
	}
	if graphQLHasType(t, "OrbitalSchemaVersion") {
		t.Error("the version record's type is visible through /graphql introspection")
	}
	if errs := graphQL(t, `{ queryOrbitalSchemaVersion { id } }`)["errors"]; errs == nil {
		t.Error("querying the version record through /graphql succeeded; want it refused")
	}
}

func TestDGraph_VersionRecordSurvivesSchemaApply(t *testing.T) {
	real := startClean(t)
	ctx, admin := context.Background(), testDGraphAdminURL()

	if err := dgraphschema.RecordVersion(ctx, admin, "v7"); err != nil {
		t.Fatal(err)
	}
	for _, sdl := range []string{real + fooType, real} {
		if err := dgraphschema.Apply(ctx, admin, []byte(sdl)); err != nil {
			t.Fatal(err)
		}
		if got := recorded(t); got != "v7" {
			t.Fatalf("recorded version after a schema apply = %q, want v7", got)
		}
	}
}

// startClean leaves the test cluster on the real schema with no version record,
// now and when the test ends, and returns the real schema.
func startClean(t *testing.T) string {
	t.Helper()
	admin := testDGraphAdminURL()
	for _, p := range []string{":8080", ":8082"} {
		if strings.Contains(admin, p) {
			t.Fatalf("refusing to change the schema of %s: that is a dev DGraph, not the test cluster", admin)
		}
	}
	b, err := os.ReadFile("../../schema/schema.graphql")
	if err != nil {
		t.Fatal(err)
	}
	real := string(b)
	reset := func() {
		if err := dgraphschema.Apply(context.Background(), admin, b); err != nil {
			t.Errorf("restore the real schema: %v", err)
		}
		upsert := `upsert { query { r as var(func: has(orbital.schema.version)) } mutation { delete { uid(r) * * . } } }`
		post(t, strings.TrimSuffix(admin, "/admin")+"/mutate?commitNow=true", "application/rdf", upsert)
	}
	reset()
	t.Cleanup(reset)
	return real
}

func dgraphConfig(t *testing.T, sdl, version string) Config {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "schema.graphql"), []byte(sdl), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return Config{
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		SchemaPath:     filepath.Join(dir, "schema.graphql"),
		DGraphAdminURL: testDGraphAdminURL(),
	}
}

func recorded(t *testing.T) string {
	t.Helper()
	v, err := dgraphschema.RecordedVersion(context.Background(), testDGraphAdminURL())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func graphQLHasType(t *testing.T, name string) bool {
	t.Helper()
	data, _ := graphQL(t, `{ __schema { types { name } } }`)["data"].(map[string]any)
	schema, _ := data["__schema"].(map[string]any)
	types, _ := schema["types"].([]any)
	if len(types) == 0 {
		t.Fatal("introspection returned no types")
	}
	for _, ty := range types {
		if n, _ := ty.(map[string]any)["name"].(string); n == name {
			return true
		}
	}
	return false
}

func graphQL(t *testing.T, query string) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"query": query})
	var out map[string]any
	if err := json.Unmarshal(post(t, testDGraphURL(), "application/json", string(body)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func post(t *testing.T, url, contentType, body string) []byte {
	t.Helper()
	resp, err := http.Post(url, contentType, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
