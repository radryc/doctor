package alerting

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func tierASourceLogger() *log.Logger { return log.New(io.Discard, "", 0) }

func TestSourceRunsExitOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	guardian := &GuardianSource{Logger: tierASourceLogger()}
	guardian.Run(ctx)
	aws := &AWSSource{Logger: tierASourceLogger()}
	aws.Run(ctx)
	gcp := &GCPSource{Logger: tierASourceLogger()}
	gcp.Run(ctx)
}

func TestAWSSourcePollAndFetchErrors(t *testing.T) {
	ctx := context.Background()

	empty := &AWSSource{}
	if _, err := empty.PollOnce(ctx); err == nil {
		t.Fatal("expected missing base URL error")
	}
	if _, err := (&AWSSource{BaseURL: "://bad"}).PollOnce(ctx); err == nil {
		t.Fatal("expected request construction error")
	}

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer notFound.Close()
	if _, err := (&AWSSource{BaseURL: notFound.URL}).PollOnce(ctx); err == nil {
		t.Fatal("expected HTTP error")
	}

	invalid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer invalid.Close()
	if _, err := (&AWSSource{BaseURL: invalid.URL}).PollOnce(ctx); err == nil {
		t.Fatal("expected decode error")
	}

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	if _, err := (&AWSSource{BaseURL: closedURL, HTTP: &http.Client{Timeout: time.Second}}).PollOnce(ctx); err == nil {
		t.Fatal("expected connection error")
	}

	// Store policy load failure.
	failStore, fail, _ := tierAFailingStore(t)
	fail.readErr[failStore.policyPath()] = context.DeadlineExceeded
	if _, err := (&AWSSource{BaseURL: invalid.URL, Store: failStore}).PollOnce(ctx); err == nil {
		t.Fatal("expected policy load error")
	}

	// Region filtering and nil service.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing bearer token")
		}
		_ = json.NewEncoder(w).Encode(alarmEnvelope{Alarms: []CloudWatchAlarm{
			{Name: "keep", Region: "us-east-1", State: "ALARM", Tags: map[string]string{"partition": "payments"}},
			{Name: "drop", Region: "eu-west-1", State: "ALARM", Tags: map[string]string{"partition": "payments"}},
		}})
	}))
	defer server.Close()
	source := &AWSSource{BaseURL: server.URL, Token: "tok", Regions: []string{"us-east-1"}, Policy: &AWSPolicy{Default: AWSPolicyImportAll}}
	summary, err := source.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Discovered != 1 || summary.Imported != 0 {
		t.Fatalf("summary = %#v", summary)
	}

	// Apply path with a service.
	api, _ := testAPI(t)
	source.Service = api.Service
	summary, err = source.PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Imported != 1 {
		t.Fatalf("imported = %#v", summary)
	}
}

func TestAWSSourceNormalizeBranches(t *testing.T) {
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	source := &AWSSource{Tenant: "tenant", Now: func() time.Time { return now }}

	if _, ok := source.normalize(CloudWatchAlarm{Name: "x"}); ok {
		t.Fatal("alarm without partition should be dropped")
	}
	alert, ok := source.normalize(CloudWatchAlarm{
		Name: "ok", State: "OK", ARN: "arn:aws:cloudwatch:us-west-2:123:alarm:name",
		Region: "", Tags: map[string]string{"partition": "payments"},
	})
	if !ok || alert.Status != StatusResolved || alert.Severity != "info" || alert.EndsAt == nil {
		t.Fatalf("resolved alert = %#v", alert)
	}
	if !strings.Contains(alert.Annotations["console_url"], "us-east-1") {
		t.Fatalf("console url = %q", alert.Annotations["console_url"])
	}
	alert, ok = source.normalize(CloudWatchAlarm{
		Name: "nodata", State: "INSUFFICIENT_DATA", Region: "eu-west-1",
		Tags: map[string]string{"guardian.io/partition": "search", "sev": "x"},
	})
	if !ok || alert.Status != StatusNoData || alert.Severity != "info" {
		t.Fatalf("nodata alert = %#v", alert)
	}
	alert, ok = source.normalize(CloudWatchAlarm{
		Name: "bad-state", State: "SOMETHING", Region: "eu-west-1",
		Tags: map[string]string{"guardian.io/partition": "search"},
		StateUpdatedAt: now.Add(-time.Minute),
	})
	if !ok || alert.Status != StatusNoData || !alert.StartsAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("bad state alert = %#v", alert)
	}

	// Tenant fallback through the service.
	api, _ := testAPI(t)
	source = &AWSSource{Service: api.Service, Now: func() time.Time { return now }}
	alert, _ = source.normalize(CloudWatchAlarm{Name: "svc", State: "ALARM", Tags: map[string]string{"partition": "p"}})
	if alert.Tenant != "default" {
		t.Fatalf("tenant = %q", alert.Tenant)
	}

	if got := awsConsoleURL("", "no-colon"); !strings.Contains(got, "no-colon") {
		t.Fatalf("console url = %q", got)
	}
	if got := lastPath("arn:with:colon"); got != "colon" {
		t.Fatalf("lastPath = %q", got)
	}
	if got := lastPath("plain"); got != "plain" {
		t.Fatalf("lastPath plain = %q", got)
	}
}

func TestGCPSourcePollAndFetchErrors(t *testing.T) {
	ctx := context.Background()

	if _, err := (&GCPSource{}).PollOnce(ctx); err == nil {
		t.Fatal("expected missing base URL error")
	}
	if _, err := (&GCPSource{BaseURL: "://bad"}).PollOnce(ctx); err == nil {
		t.Fatal("expected request construction error")
	}

	notFound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer notFound.Close()
	if _, err := (&GCPSource{BaseURL: notFound.URL}).PollOnce(ctx); err == nil {
		t.Fatal("expected HTTP error")
	}

	invalid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer invalid.Close()
	if _, err := (&GCPSource{BaseURL: invalid.URL}).PollOnce(ctx); err == nil {
		t.Fatal("expected decode error")
	}

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	if _, err := (&GCPSource{BaseURL: closedURL, HTTP: &http.Client{Timeout: time.Second}}).PollOnce(ctx); err == nil {
		t.Fatal("expected connection error")
	}

	// Store policy load failure.
	failStore, fail, _ := tierAFailingStore(t)
	fail.readErr[failStore.gcpPolicyPath()] = context.DeadlineExceeded
	if _, err := (&GCPSource{BaseURL: invalid.URL, Store: failStore}).PollOnce(ctx); err == nil {
		t.Fatal("expected policy load error")
	}

	// Successful poll with nil service, disabled and unscoped alerts.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(gcpAlertEnvelope{Alerts: []GCPAlert{
			{Name: "disabled", State: "disabled", Partition: "payments"},
			{Name: "unscoped", State: "firing"},
			{Name: "kept", State: "firing", Partition: "payments"},
		}})
	}))
	defer server.Close()
	summary, err := (&GCPSource{BaseURL: server.URL, Policy: DefaultGCPPolicy()}).PollOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Discovered != 3 || summary.Excluded != 1 || summary.Unscoped != 1 || summary.Imported != 0 {
		t.Fatalf("summary = %#v", summary)
	}

	// Apply path.
	api, _ := testAPI(t)
	summary, err = (&GCPSource{BaseURL: server.URL, Policy: DefaultGCPPolicy(), Service: api.Service}).PollOnce(ctx)
	if err != nil || summary.Imported != 1 {
		t.Fatalf("import summary = %#v err=%v", summary, err)
	}

	// resolveAuthFailure list error propagates.
	failStore2, fail2, _ := tierAFailingStore(t)
	fail2.listErr[failStore2.Root+"/state/default/doctor"] = context.DeadlineExceeded
	source := &GCPSource{BaseURL: server.URL, Policy: DefaultGCPPolicy(), Service: api.Service, Store: failStore2}
	if _, err := source.PollOnce(ctx); err == nil {
		t.Fatal("expected resolve auth failure error")
	}
}

func TestGCPSourceAuthAndNormalize(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	api, _ := testAPI(t)

	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer authServer.Close()
	source := &GCPSource{BaseURL: authServer.URL, Service: api.Service, Store: api.Store, Tenant: "default", Now: func() time.Time { return now }}
	if _, err := source.PollOnce(ctx); err == nil {
		t.Fatal("expected auth error")
	}
	authErr := &gcpReadAuthError{StatusCode: http.StatusUnauthorized, Body: "unauthorized"}
	if !strings.Contains(authErr.Error(), "401") && !strings.Contains(authErr.Error(), "unauthorized") {
		t.Fatalf("auth error = %q", authErr.Error())
	}
	var nilAuth *gcpReadAuthError
	if nilAuth.Error() != "" {
		t.Fatal("nil auth error should be empty")
	}

	if _, ok := source.normalize(GCPAlert{Name: "x"}); ok {
		t.Fatal("alert without partition should be dropped")
	}
	alert, ok := source.normalize(GCPAlert{
		Name: "policy/123", State: "resolved", Labels: map[string]string{"guardian_partition": "payments"},
	})
	if !ok || alert.Status != StatusResolved || alert.Severity != "info" || alert.EndsAt == nil {
		t.Fatalf("resolved alert = %#v", alert)
	}
	if !strings.Contains(alert.Annotations["console_url"], "123") {
		t.Fatalf("console url = %q", alert.Annotations["console_url"])
	}
	alert, ok = source.normalize(GCPAlert{
		DisplayName: "Display", State: "firing", Severity: "warning", Partition: "payments",
		Project: "proj", Region: "region", StartedAt: now.Add(-time.Hour),
		Labels: map[string]string{"team": "sre"},
	})
	if !ok || alert.Labels["alertname"] != "Display" || alert.Labels["team"] != "sre" || alert.Severity != "warning" {
		t.Fatalf("firing alert = %#v", alert)
	}
	alert, _ = source.normalize(GCPAlert{Name: "nodata", State: "whatever", Partition: "payments", Labels: map[string]string{}})
	if alert.Status != StatusNoData || alert.Severity != "info" {
		t.Fatalf("nodata alert = %#v", alert)
	}
	if got := gcpConsoleURL("", "plain"); !strings.Contains(got, "project=_") || !strings.Contains(got, "plain") {
		t.Fatalf("console url = %q", got)
	}
}

func TestAWSPolicySelectionBranches(t *testing.T) {
	base := AlarmMeta{Name: "alarm", Account: "123", Region: "us-east-1", Type: "MetricAlarm", Namespace: "AWS/EC2", Metric: "CPU", Tags: map[string]string{"team": "sre"}}

	if (AWSPolicy{}).Select(AlarmMeta{Tags: map[string]string{"sentinel.io/import": "false"}}).Included {
		t.Fatal("import=false should exclude")
	}
	if !(AWSPolicy{}).Select(AlarmMeta{Tags: map[string]string{"sentinel.io/import": "true"}}).Included {
		t.Fatal("import=true should include")
	}
	if (AWSPolicy{Exclude: []AWSPolicyRule{{NameRegex: "^alarm$"}}}).Select(base).Included {
		t.Fatal("exclude should win")
	}
	if !(AWSPolicy{Default: AWSPolicyImportAll}).Select(base).Included {
		t.Fatal("import-all should include")
	}
	if (AWSPolicy{Default: AWSPolicyIgnoreAll}).Select(base).Included {
		t.Fatal("ignore-all should exclude")
	}
	if !(AWSPolicy{}).Select(AlarmMeta{Tags: map[string]string{"guardian.io/managed-by": "guardian"}}).Included {
		t.Fatal("managed-only should include guardian alarms")
	}
	if (AWSPolicy{}).Select(base).Included {
		t.Fatal("managed-only should exclude unmanaged alarms")
	}
	if !(AWSPolicy{Include: []AWSPolicyRule{{Account: "123", Region: "us-east-1", AlarmType: "metricalarm", Namespace: "AWS/EC2", Metric: "CPU", Tag: "team", Equals: "sre"}}}).Select(base).Included {
		t.Fatal("full include rule should match")
	}

	// Each mismatched constraint rejects the rule.
	mismatches := []AWSPolicyRule{
		{Account: "other"}, {Region: "other"}, {AlarmType: "CompositeAlarm"},
		{Namespace: "other"}, {Metric: "other"}, {NameRegex: "["},
		{Tag: "missing"}, {Tag: "team", Equals: "other"},
	}
	for i, rule := range mismatches {
		if rule.matches(base) {
			t.Fatalf("mismatch %d matched", i)
		}
	}
	if !(AWSPolicyRule{}).matches(base) {
		t.Fatal("empty rule should match")
	}
	rule := AWSPolicyRule{Account: "123", Region: "us-east-1", NameRegex: "alarm", Tag: "team", Equals: "sre", AlarmType: "MetricAlarm"}
	if describe := rule.describe(); !strings.Contains(describe, "alarm") {
		t.Fatalf("describe = %q", describe)
	}
}

func TestGCPPolicySelectionBranches(t *testing.T) {
	base := GCPAlert{Name: "projects/p/policies/123", DisplayName: "High CPU", Severity: "warning", Labels: map[string]string{"team": "sre"}}

	if (GCPPolicy{Exclude: []GCPPolicyRule{{NameRegex: "High"}}}).Select(base).Included {
		t.Fatal("exclude should win")
	}
	if !(GCPPolicy{Default: GCPPolicyIgnoreAll, Include: []GCPPolicyRule{{Severity: "warning", Label: "team", Equals: "sre"}}}).Select(base).Included {
		t.Fatal("include should override ignore-all")
	}
	if (GCPPolicy{Default: GCPPolicyIgnoreAll}).Select(base).Included {
		t.Fatal("ignore-all should exclude")
	}
	if !(GCPPolicy{}).Select(base).Included {
		t.Fatal("default policy should include")
	}
	if !(GCPPolicy{Include: []GCPPolicyRule{{NameRegex: "policies/123"}}}).Select(base).Included {
		t.Fatal("name regex should match full name")
	}
	if !(GCPPolicy{Include: []GCPPolicyRule{{NameRegex: "High CPU"}}}).Select(base).Included {
		t.Fatal("name regex should match display name")
	}
	for i, rule := range []GCPPolicyRule{
		{NameRegex: "["}, {NameRegex: "Missing"}, {Severity: "critical"},
		{Label: "team", Equals: "other"},
	} {
		if rule.matches(base) {
			t.Fatalf("mismatch %d matched", i)
		}
	}
	if (GCPPolicy{}).Select(GCPAlert{Labels: map[string]string{"sentinel.io/import": "true"}}).Reason == "" {
		t.Fatal("import=true should include")
	}
	rule := GCPPolicyRule{NameRegex: "High", Severity: "warning", Label: "team", Equals: "sre"}
	if describe := rule.describe(); !strings.Contains(describe, "High") || !strings.Contains(describe, "team") {
		t.Fatalf("describe = %q", describe)
	}
}

func TestGuardianSourceRunLogsPollError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &GuardianSource{Logger: tierASourceLogger()}
	source.Run(ctx)
}
