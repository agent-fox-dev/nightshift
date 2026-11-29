package stats_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-fox-dev/nightshift/internal/stats"
)

// get sends GET path as an authenticated client does and returns the
// status and the body.
func (f *fixture) get(t *testing.T, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+clientToken)
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// show is v as JSON, for a failure's message.
func show(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestStatsRoute_AnswersTheNumbersOfEveryWorkspaceOrOfTheOneNamed(t *testing.T) {
	t.Parallel()
	f := seeded(t)
	ctx := context.Background()
	demo30, err := f.stats.Compute(ctx, "demo", 30)
	if err != nil {
		t.Fatal(err)
	}
	empty30, err := f.stats.Compute(ctx, "empty", 30)
	if err != nil {
		t.Fatal(err)
	}
	demo1, err := f.stats.Compute(ctx, "demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
		want stats.Stats
	}{
		{"every workspace in order of slug over 30 days", "/api/v1/stats", stats.Stats{Days: 30, Workspaces: []stats.Outcomes{demo30, empty30}}},
		{"the workspace named over the days asked", "/api/v1/stats?workspace=demo&days=1", stats.Stats{Days: 1, Workspaces: []stats.Outcomes{demo1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			status, body := f.get(t, tc.path)
			var got stats.Stats
			if status != 200 || json.Unmarshal([]byte(body), &got) != nil || !reflect.DeepEqual(got, tc.want) || len(got.Workspaces) == 0 || got.Workspaces[0].Done == 0 {
				t.Errorf("GET %s = %d %s, want 200 %s", tc.path, status, body, show(tc.want))
			}
		})
	}

	// The null members are there as null, the counts as 0.
	_, body := f.get(t, "/api/v1/stats?workspace=empty")
	for _, member := range []string{`"done":0`, `"abandoned":0`, `"reverted":0`, `"taken_over":0`, `"first_pass":null`,
		`"sessions_per_item":null`, `"decisions_per_done_item":null`, `"decision_wait_seconds":null`,
		`"creation_to_done_seconds":null`, `"tokens_per_done_item":null`} {
		if !strings.Contains(body, member) {
			t.Errorf("GET /api/v1/stats?workspace=empty = %s, want %s in it", body, member)
		}
	}
}

func TestStatsRoute_RefusesABadDaysOrAWorkspaceThatIsNotRegistered(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, tc := range []struct {
		query     string
		status    int
		errorType string
	}{
		{"days=0", 400, "invalid_request"},
		{"days=366", 400, "invalid_request"},
		{"days=1.5", 400, "invalid_request"},
		{"days=abc", 400, "invalid_request"},
		{"days=", 400, "invalid_request"},
		{"days=+5", 400, "invalid_request"},
		{"workspace=nope", 404, "not_found"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			status, body := f.get(t, "/api/v1/stats?"+tc.query)
			var got struct {
				ErrorType string `json:"error_type"`
			}
			json.Unmarshal([]byte(body), &got)
			if status != tc.status || got.ErrorType != tc.errorType {
				t.Errorf("GET /api/v1/stats?%s = %d %s, want %d %s", tc.query, status, body, tc.status, tc.errorType)
			}
		})
	}
}
