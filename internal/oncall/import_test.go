package oncall

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const pagerDutySchedules = `{"schedules":[{"id":"P1","name":"Primary","time_zone":"Europe/Berlin","schedule_layers":[
 {"id":"L1","name":"Weekday","start":"2026-01-01T00:00:00Z","rotation_virtual_start":"2026-01-05T09:00:00Z","rotation_turn_length_seconds":604800,
  "users":[{"user":{"id":"U1","summary":"Alice","email":"alice@example.com"}},{"user":{"id":"U2","summary":"Bob"}}]},
 {"id":"L2","users":[]}
]},{"id":"P2","name":"Empty","schedule_layers":[]}]}`

func TestParsePagerDutySchedules(t *testing.T) {
	schedules, err := ParsePagerDutySchedules([]byte(pagerDutySchedules), "acme", "payments")
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 2 {
		t.Fatalf("schedules = %d", len(schedules))
	}
	primary := schedules[0]
	if primary.ID != "P1" || primary.Timezone != "Europe/Berlin" || len(primary.Rotations) != 1 {
		t.Fatalf("primary = %+v", primary)
	}
	rotation := primary.Rotations[0]
	if rotation.Start != "2026-01-05T09:00:00Z" || rotation.Duration != "168h0m0s" {
		t.Fatalf("rotation = %+v", rotation)
	}
	if strings.Join(rotation.Users, ",") != "alice@example.com,Bob" {
		t.Fatalf("users = %v", rotation.Users)
	}
	if err := primary.Validate(); err != nil {
		t.Fatalf("primary validate: %v", err)
	}
	if err := schedules[1].Validate(); err == nil {
		t.Fatal("schedule without rotations should fail validation")
	}
}

const goAlertSchedules = `{"data":{"schedules":{"nodes":[
 {"id":"G1","name":"Infra","timeZone":"UTC","rotations":[
   {"id":"R1","name":"Weekly","start":"2026-02-01T00:00:00Z","shiftLength":"168h","userIDs":["u1"],
    "users":[{"id":"u1","name":"Alice","email":"alice@example.com"}]},
   {"id":"R2","start":"","shiftLength":"168h","users":[{"id":"u2","name":"Bob"}]}
 ]}
]}}}`

func TestParseGoAlertSchedules(t *testing.T) {
	schedules, err := ParseGoAlertSchedules([]byte(goAlertSchedules), "default", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 1 || len(schedules[0].Rotations) != 1 {
		t.Fatalf("schedules = %+v", schedules)
	}
	if schedules[0].Rotations[0].Users[0] != "alice@example.com" {
		t.Fatalf("users = %v", schedules[0].Rotations[0].Users)
	}
	errBody := `{"errors":[{"message":"bad token"}]}`
	if _, err := ParseGoAlertSchedules([]byte(errBody), "default", ""); err == nil {
		t.Fatal("graphql errors should fail")
	}
}

func TestParseFCBSchedules(t *testing.T) {
	body := `{"rotations":[
 {"id":"F1","name":"Mobile","users":["alice@example.com","bob@example.com"],"start":"2026-03-01T00:00:00Z","duration":"168h","timezone":"UTC"},
 {"id":"F2","users":[],"start":"2026-03-01T00:00:00Z"}
]}`
	schedules, err := ParseFCBSchedules([]byte(body), "default", "mobile")
	if err != nil {
		t.Fatal(err)
	}
	if len(schedules) != 1 || schedules[0].ID != "F1" || len(schedules[0].Rotations[0].Users) != 2 {
		t.Fatalf("schedules = %+v", schedules)
	}
}

func TestImportFetchesAndReportsSkipped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/schedules" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Token token=secret" {
			t.Errorf("authorization = %q", got)
		}
		_, _ = w.Write([]byte(pagerDutySchedules))
	}))
	defer server.Close()

	result, err := ImportOptions{
		Provider: "pagerduty", BaseURL: server.URL, Token: "secret", Tenant: "acme",
	}.Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Schedules) != 1 || len(result.Skipped) != 1 {
		t.Fatalf("result = %+v", result)
	}
	if result.Schedules[0].Tenant != "acme" {
		t.Fatalf("tenant = %q", result.Schedules[0].Tenant)
	}
}

func TestImportWithFetcher(t *testing.T) {
	result, err := ImportOptions{
		Provider: "fcb", Partition: "mobile",
		Fetch: func(context.Context) ([]byte, error) {
			return json.Marshal(map[string]any{"rotations": []map[string]any{{
				"id": "F1", "name": "Mobile", "users": []string{"alice@example.com"},
				"start": "2026-03-01T00:00:00Z", "duration": "24h",
			}}})
		},
	}.Import(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Schedules) != 1 || result.Schedules[0].Partition != "mobile" {
		t.Fatalf("result = %+v", result)
	}
	if _, err := (ImportOptions{Provider: "unknown"}).Import(context.Background()); err == nil {
		t.Fatal("unknown provider should fail")
	}
}
