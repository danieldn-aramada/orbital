package migration

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/armada/orbital/internal/dgraphschema"
)

// DGraph can take a few seconds after starting to accept a schema, answering
// "Server not ready" or "Please retry again" until then; compose and the
// startup backstop both hit that.
const (
	dgraphReadyTimeout = 30 * time.Second
	dgraphRetryEvery   = 2 * time.Second
)

// DGraphError is a failure to bring DGraph to the shipped schema. Server start
// logs it and keeps serving; `orbital migrate` exits non-zero.
type DGraphError struct{ Err error }

func (e *DGraphError) Error() string { return "dgraph: " + e.Err.Error() }
func (e *DGraphError) Unwrap() error { return e.Err }

// dgraphPlan is what one run does to DGraph.
type dgraphPlan struct {
	apply    bool // post the shipped schema
	record   bool // record the shipped version
	newer    bool // DGraph is on a newer version than the image; leave it
	unbumped bool // the schema changed but VERSION did not
}

var versionRe = regexp.MustCompile(`^v(\d+)$`)

func parseVersion(v string) (int, bool) {
	m := versionRe.FindStringSubmatch(v)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// planDGraph decides from the version DGraph recorded (empty if none), the
// image's version, and whether DGraph's schema is byte-identical to the image's.
// It never moves DGraph to an older version, so rolling an image back leaves the
// newer schema in place.
func planDGraph(recorded, shipped string, same bool) (dgraphPlan, error) {
	s, ok := parseVersion(shipped)
	if !ok {
		return dgraphPlan{}, fmt.Errorf("schema VERSION %q is not of the form vN", shipped)
	}
	if recorded == "" {
		return dgraphPlan{apply: !same, record: true}, nil
	}
	r, ok := parseVersion(recorded)
	if !ok {
		return dgraphPlan{}, fmt.Errorf("DGraph's recorded schema version %q is not of the form vN", recorded)
	}
	switch {
	case r > s:
		return dgraphPlan{newer: true}, nil
	case r < s:
		return dgraphPlan{apply: !same, record: true}, nil
	default:
		return dgraphPlan{apply: !same, unbumped: !same}, nil
	}
}

// migrateDGraph brings DGraph's GraphQL schema to the shipped file, unless DGraph
// is on a newer version. It logs one outcome: current, applied, or not downgrading.
func migrateDGraph(ctx context.Context, c Config) error {
	sdl, err := os.ReadFile(c.SchemaPath)
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	versionPath := filepath.Join(filepath.Dir(c.SchemaPath), "VERSION")
	vb, err := os.ReadFile(versionPath)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	shipped := strings.TrimSpace(string(vb))

	live, err := activeWhenReady(ctx, c)
	if err != nil {
		return fmt.Errorf("read the applied schema from %s: %w", c.DGraphAdminURL, err)
	}
	recorded, err := dgraphschema.RecordedVersion(ctx, c.DGraphAdminURL)
	if err != nil {
		return fmt.Errorf("read the recorded schema version: %w", err)
	}
	plan, err := planDGraph(recorded, shipped, live == string(sdl))
	if err != nil {
		return err
	}
	log := c.Logger.With("schema_version", shipped, "schema_path", c.SchemaPath, "admin_url", c.DGraphAdminURL)

	switch {
	case plan.newer:
		log.Warn("dgraph schema is newer than this image; not downgrading", "recorded_version", recorded)
		return nil
	case !plan.apply && !plan.record:
		log.Info("dgraph schema is current; nothing applied", "recorded_version", recorded)
		return nil
	}
	log = log.With("previous_version", orNone(recorded))

	start := time.Now()
	if plan.apply {
		var diff []any
		if added := dgraphschema.Drift(string(sdl), live); len(added) > 0 {
			diff = append(diff, "added_count", len(added), "added", firstN(added, 10))
		}
		if removed := dgraphschema.Drift(live, string(sdl)); len(removed) > 0 {
			diff = append(diff, "removed_count", len(removed), "removed", firstN(removed, 10))
		}
		if plan.unbumped {
			log.Warn("dgraph schema changed without a VERSION bump; applying", diff...)
		} else {
			log.Info("dgraph schema differs; applying", diff...)
		}
		if err := applyWhenReady(ctx, c, sdl); err != nil {
			return fmt.Errorf("apply schema %s from %s: %w", shipped, c.SchemaPath, err)
		}
		after, err := dgraphschema.Active(ctx, c.DGraphAdminURL)
		if err != nil {
			return fmt.Errorf("read the schema back after applying: %w", err)
		}
		if after != string(sdl) {
			return fmt.Errorf("applied schema %s but DGraph returned a different schema", shipped)
		}
	}
	if plan.record {
		if err := dgraphschema.RecordVersion(ctx, c.DGraphAdminURL, shipped); err != nil {
			return fmt.Errorf("record schema version %s: %w", shipped, err)
		}
	}
	if plan.apply {
		log.Info("dgraph schema applied", "duration", time.Since(start).Round(time.Millisecond).String())
	} else {
		log.Info("dgraph schema is current; version recorded")
	}
	return nil
}

func activeWhenReady(ctx context.Context, c Config) (string, error) {
	var live string
	err := retryWhileNotReady(ctx, c, func() error {
		var err error
		live, err = dgraphschema.Active(ctx, c.DGraphAdminURL)
		return err
	})
	return live, err
}

func applyWhenReady(ctx context.Context, c Config, sdl []byte) error {
	return retryWhileNotReady(ctx, c, func() error {
		return dgraphschema.Apply(ctx, c.DGraphAdminURL, sdl)
	})
}

// retryWhileNotReady retries fn while DGraph is unreachable or not ready, for
// up to dgraphReadyTimeout. Any other error, such as a refused schema, returns at once.
func retryWhileNotReady(ctx context.Context, c Config, fn func() error) error {
	deadline := time.Now().Add(dgraphReadyTimeout)
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || !notReady(err) || time.Now().Add(dgraphRetryEvery).After(deadline) {
			return err
		}
		c.Logger.Warn("dgraph not ready; retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dgraphRetryEvery):
		}
	}
}

func notReady(err error) bool {
	var ue *url.Error
	msg := err.Error()
	return errors.As(err, &ue) || strings.Contains(msg, "Server not ready") || strings.Contains(msg, "Please retry")
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func firstN(s []string, n int) string {
	if len(s) > n {
		return strings.Join(s[:n], " | ") + fmt.Sprintf(" | … %d more", len(s)-n)
	}
	return strings.Join(s, " | ")
}
