package delivery

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestKestrelSendCreatesNonCriticalIssue(t *testing.T) {
	var (
		path      string
		auth      string
		principal string
		issue     kestrelIssue
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		principal = r.Header.Get("X-Kestrel-Principal")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &issue); err != nil {
			t.Errorf("decode issue: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	runtime := testLoopbackRuntime()
	runtime.Kestrel = KestrelConfig{
		Enabled:   true,
		BaseURL:   server.URL,
		Token:     "machine-token",
		Project:   "ops",
		Principal: "doctor-sentinel",
	}
	message := Message{
		Kind:       KindAlert,
		Event:      "firing",
		ID:         "fp-123",
		Title:      "GuardianPartitionAttention",
		Summary:    "partition needs attention",
		Status:     "firing",
		Severity:   "warning",
		URL:        "https://doctor/#/alerts/fp-123",
		OccurredAt: time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC),
		Fields:     []EventField{{Label: "Partition", Value: "payments"}},
		Alert:      &AlertPayload{Partition: "payments", Source: "guardian"},
	}
	if err := (KestrelSender{}).Send(context.Background(), runtime, Receiver{Name: "kestrel", Type: "kestrel"}, message); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/projects/ops/issues" {
		t.Fatalf("path = %q", path)
	}
	if auth != "Bearer machine-token" {
		t.Fatalf("authorization = %q", auth)
	}
	if principal != "doctor-sentinel" {
		t.Fatalf("principal = %q", principal)
	}
	if issue.Title != "[warning] GuardianPartitionAttention" {
		t.Fatalf("title = %q", issue.Title)
	}
	if issue.Priority != "medium" {
		t.Fatalf("priority = %q", issue.Priority)
	}
	if !strings.Contains(issue.Body, "fp-123") || !strings.Contains(issue.Body, "payments") {
		t.Fatalf("body = %q", issue.Body)
	}
	if !containsString(issue.Labels, "severity:warning") || !containsString(issue.Labels, "partition:payments") {
		t.Fatalf("labels = %#v", issue.Labels)
	}
}

func TestKestrelSendSkipsResolution(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	runtime := testLoopbackRuntime()
	runtime.Kestrel = KestrelConfig{Enabled: true, BaseURL: server.URL, Project: "ops"}
	message := Message{Kind: KindAlert, Event: "resolved", ID: "fp-123", Severity: "warning"}
	if err := (KestrelSender{}).Send(context.Background(), runtime, Receiver{Name: "kestrel", Type: "kestrel"}, message); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("resolved alert should not create a new Kestrel issue")
	}
}

func TestKestrelShouldRecordEvents(t *testing.T) {
	for _, event := range []string{"firing", "open", "opened", "reopened", "incident.opened", "incident.reopened"} {
		if !kestrelShouldRecord(event) {
			t.Errorf("kestrelShouldRecord(%q) = false, want true", event)
		}
	}
	for _, event := range []string{"", "resolved", "incident.resolved", "incident.mitigated", "incident.update", "incident.note"} {
		if kestrelShouldRecord(event) {
			t.Errorf("kestrelShouldRecord(%q) = true, want false", event)
		}
	}
}

func TestKestrelSendRequiresBackend(t *testing.T) {
	err := (KestrelSender{}).Send(context.Background(), Runtime{}, Receiver{Name: "kestrel", Type: "kestrel"}, Message{
		Kind: KindAlert, Event: "firing", ID: "fp-1", Severity: "warning",
	})
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("error = %v, want not configured", err)
	}
}

func TestKestrelReceiverOverridesProjectAndToken(t *testing.T) {
	t.Setenv("KESTREL_TEST_TOKEN", "receiver-token")
	var (
		path  string
		auth  string
		agent string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		auth = r.Header.Get("Authorization")
		agent = r.Header.Get("X-Kestrel-Principal")
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	receiver := Receiver{
		Name:      "kestrel",
		Type:      "kestrel",
		URL:       server.URL,
		Target:    "custom",
		SecretEnv: "KESTREL_TEST_TOKEN",
		Headers:   map[string]string{"X-Kestrel-Principal": "alert-bot"},
	}
	message := Message{Kind: KindAlert, Event: "firing", ID: "fp-1", Title: "Disk", Severity: "info"}
	if err := (KestrelSender{}).Send(context.Background(), testLoopbackRuntime(), receiver, message); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/projects/custom/issues" {
		t.Fatalf("path = %q", path)
	}
	if auth != "Bearer receiver-token" {
		t.Fatalf("authorization = %q", auth)
	}
	if agent != "alert-bot" {
		t.Fatalf("principal = %q", agent)
	}
}

func TestKestrelValidateProject(t *testing.T) {
	if err := (KestrelSender{}).Validate(Receiver{Name: "kestrel", Type: "kestrel", Target: "ops"}); err != nil {
		t.Fatalf("valid project: %v", err)
	}
	if err := (KestrelSender{}).Validate(Receiver{Name: "kestrel", Type: "kestrel", Target: "not a project"}); err == nil {
		t.Fatal("invalid project should fail validation")
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
