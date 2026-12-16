package dgraphschema

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The applied schema version lives on one node whose predicate is DQL-only: no
// GraphQL type declares it, so it is invisible through /graphql, and DGraph's
// export and restore carry it like any other data.
const (
	versionPredicate = "orbital.schema.version"
	versionDQLSchema = versionPredicate + ": string .\n" +
		// One field per line: DGraph rejects a type declared on a single line.
		"type OrbitalSchemaVersion {\n  " + versionPredicate + "\n}\n"
)

// RecordedVersion returns the schema version last recorded by RecordVersion,
// or "" when there is none.
func RecordedVersion(ctx context.Context, adminURL string) (string, error) {
	raw, err := postDQL(ctx, queryURLFor(adminURL), "{ q(func: has("+versionPredicate+")) { v: "+versionPredicate+" } }")
	if err != nil {
		return "", err
	}
	var out struct {
		Data struct {
			Q []struct {
				V string `json:"v"`
			} `json:"q"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if len(out.Errors) > 0 {
		return "", fmt.Errorf("dgraph query: %s", out.Errors[0].Message)
	}
	switch len(out.Data.Q) {
	case 0:
		return "", nil
	case 1:
		return out.Data.Q[0].V, nil
	default:
		return "", fmt.Errorf("found %d schema version records, want at most 1", len(out.Data.Q))
	}
}

// RecordVersion records v as the applied schema version, replacing any earlier record.
func RecordVersion(ctx context.Context, adminURL, v string) error {
	base := strings.TrimSuffix(adminURL, "/admin")
	if err := post(ctx, base+"/alter", "application/dql", []byte(versionDQLSchema)); err != nil {
		return fmt.Errorf("declare the version record: %w", err)
	}
	upsert := "upsert {\n" +
		"  query { r as var(func: has(" + versionPredicate + ")) }\n" +
		"  mutation { set {\n" +
		"    uid(r) <" + versionPredicate + "> " + strconv.Quote(v) + " .\n" +
		"    uid(r) <dgraph.type> \"OrbitalSchemaVersion\" .\n" +
		"  } }\n" +
		"}"
	if err := post(ctx, base+"/mutate?commitNow=true", "application/rdf", []byte(upsert)); err != nil {
		return fmt.Errorf("write the version record: %w", err)
	}
	return nil
}
