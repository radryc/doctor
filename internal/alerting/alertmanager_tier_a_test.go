package alerting

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAlertmanagerBranches(t *testing.T) {
	api, store := testAPI(t)
	now := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)
	api.Now = func() time.Time { return now }
	ctx := context.Background()

	seed := func(alert Alert) {
		alert.Source = "guardian"
		alert.Tenant = "default"
		alert.CreatedAt = now
		alert.UpdatedAt = now
		alert.StartsAt = now
		if err := store.SaveAlert(ctx, alert, nil); err != nil {
			t.Fatal(err)
		}
	}
	seed(Alert{Fingerprint: "plain", Partition: "payments", Status: StatusFiring, Severity: "critical", Labels: map[string]string{"alertname": "Plain"}})
	seed(Alert{Fingerprint: "active", Partition: "payments", Status: StatusFiring, Severity: "critical", Labels: map[string]string{"alertname": "Active"}})
	seed(Alert{Fingerprint: "pending", Partition: "payments", Status: StatusPending, Severity: "warning", Labels: map[string]string{"alertname": "Pending"}})
	seed(Alert{Fingerprint: "silenced", Partition: "payments", Status: StatusSilenced, Severity: "warning", Labels: map[string]string{"alertname": "Silenced"}, SilenceIDs: []string{"sil-1"}})
	expiredAt := now.Add(-time.Hour)
	seed(Alert{Fingerprint: "expired-end", Partition: "payments", Status: StatusFiring, Severity: "warning", Labels: map[string]string{"alertname": "Expired"}, EndsAt: &expiredAt})

	if err := store.PutSilence(ctx, Silence{ID: "active-sil", Tenant: "default", Partition: "payments", Matchers: []Matcher{{Name: "alertname", Value: "Active"}}, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSilence(ctx, Silence{ID: "pending-sil", Tenant: "default", Partition: "payments", Matchers: []Matcher{{Name: "alertname", Value: "Pending"}}, StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSilence(ctx, Silence{ID: "expired-sil", Tenant: "default", Partition: "payments", Matchers: []Matcher{{Name: "alertname", Value: "Expired"}}, StartsAt: now.Add(-2 * time.Hour), EndsAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}

	getAlerts := func(query string) []amAlert {
		t.Helper()
		rec := tierAReq(t, api, http.MethodGet, "/api/v2/alerts"+query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("alerts%s = %d %s", query, rec.Code, rec.Body.String())
		}
		var alerts []amAlert
		if err := json.Unmarshal(rec.Body.Bytes(), &alerts); err != nil {
			t.Fatal(err)
		}
		return alerts
	}

	// active=false leaves pending and silenced alerts.
	alerts := getAlerts("?active=false")
	for _, alert := range alerts {
		if alert.Fingerprint == "plain" {
			t.Fatalf("active alert included: %#v", alerts)
		}
	}
	if len(alerts) != 3 {
		t.Fatalf("active=false alerts = %#v", alerts)
	}
	// unprocessed=false drops pending.
	alerts = getAlerts("?unprocessed=false")
	for _, alert := range alerts {
		if alert.Fingerprint == "pending" {
			t.Fatalf("pending alert included: %#v", alerts)
		}
	}
	// silenced=false drops the silenced alert.
	alerts = getAlerts("?silenced=false")
	for _, alert := range alerts {
		if alert.Fingerprint == "silenced" {
			t.Fatalf("silenced alert included: %#v", alerts)
		}
	}

	// Invalid matcher and receiver filters.
	for _, query := range []string{"?filter=bad", "?filter=alertname%3D~%22%5B%22", "?receiver=%5B"} {
		rec := tierAReq(t, api, http.MethodGet, "/api/v2/alerts"+query, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("alerts%s = %d", query, rec.Code)
		}
		rec = tierAReq(t, api, http.MethodGet, "/api/v2/alerts/groups"+query, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("groups%s = %d", query, rec.Code)
		}
	}
	rec := tierAReq(t, api, http.MethodGet, "/api/v2/silences?filter=bad", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("silences bad filter = %d", rec.Code)
	}

	// Silence state filters.
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"?active=false", 2},
		{"?pending=false", 2},
		{"?expired=false", 2},
		{"?active=false&pending=false&expired=false", 0},
		{`?filter=alertname%3D%22Active%22`, 1},
		{`?filter=alertname%3D%22Missing%22`, 0},
	} {
		rec = tierAReq(t, api, http.MethodGet, "/api/v2/silences"+tc.query, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("silences%s = %d %s", tc.query, rec.Code, rec.Body.String())
		}
		var silences []amSilence
		if err := json.Unmarshal(rec.Body.Bytes(), &silences); err != nil {
			t.Fatal(err)
		}
		if len(silences) != tc.want {
			t.Fatalf("silences%s = %d want %d", tc.query, len(silences), tc.want)
		}
	}

	// Unknown and empty silence ids.
	for _, path := range []string{"/api/v2/silence/unknown", "/api/v2/silence/"} {
		rec = tierAReq(t, api, http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s = %d", path, rec.Code)
		}
	}

	// Default config when no routing exists.
	emptyAPI, _ := testAPI(t)
	rec = tierAReq(t, emptyAPI, http.MethodGet, "/api/v2/status", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty status = %d", rec.Code)
	}
	var status amStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status.Config.Original, alertmanagerDefaultReceiver) {
		t.Fatalf("fallback config = %q", status.Config.Original)
	}

	// Methods are guarded.
	for _, path := range []string{"/api/v2/status", "/api/v2/alerts", "/api/v2/alerts/groups", "/api/v2/silences", "/api/v2/silence/x"} {
		rec = tierAReq(t, api, http.MethodPost, path, nil)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d", path, rec.Code)
		}
	}
}

func TestAlertmanagerMatcherHelpers(t *testing.T) {
	filters := []string{`a="x"`, `b='y'`, `c=z`, `d=~"^x.*"`, `e!="q"`, `f!~"^z"`, `g="a\"b"`, ""}
	matchers, err := parseAlertmanagerMatchers(filters)
	if err != nil {
		t.Fatal(err)
	}
	if len(matchers) != 7 {
		t.Fatalf("matchers = %#v", matchers)
	}
	if matchers[6].Value != `a"b` {
		t.Fatalf("escaped value = %q", matchers[6].Value)
	}
	if _, err := parseAlertmanagerMatchers([]string{"nope"}); err == nil {
		t.Fatal("expected invalid matcher error")
	}
	if _, err := parseAlertmanagerMatchers([]string{`a=~"["`}); err == nil {
		t.Fatal("expected invalid regex matcher error")
	}
	if regex, err := parseReceiverFilter("  "); err != nil || regex != nil {
		t.Fatalf("empty receiver filter = %v %v", regex, err)
	}
	if regex, err := parseReceiverFilter("pager.*"); err != nil || !regex.MatchString("pager-prod") {
		t.Fatalf("receiver filter = %v %v", regex, err)
	}
	if _, err := parseReceiverFilter("["); err == nil {
		t.Fatal("expected receiver filter error")
	}

	if !queryBoolDefault("", true) || queryBoolDefault("yes-not-bool", false) || queryBoolDefault("false", true) {
		t.Fatal("queryBoolDefault fallback wrong")
	}

	cases := map[string]int{"active": 1, "pending": 2, "expired": 3, "bogus": 3}
	for state, rank := range cases {
		if got := silenceStateRank(state); got != rank {
			t.Fatalf("rank %s = %d", state, got)
		}
	}

	matcherSkip := silenceMatchesFilter(Silence{}, nil)
	if !matcherSkip {
		t.Fatal("empty filter should match")
	}
	silence := Silence{Matchers: []Matcher{{Name: "a", Value: "b"}}}
	if !silenceMatchesFilter(silence, []Matcher{{Name: "a", Value: "b"}}) {
		t.Fatal("matching filter rejected")
	}
	if silenceMatchesFilter(silence, []Matcher{{Name: "a", Value: "c"}}) {
		t.Fatal("non-matching filter accepted")
	}
}

func TestAlertmanagerSilenceForbiddenPartition(t *testing.T) {
	now := time.Date(2026, 5, 2, 10, 0, 0, 0, time.UTC)
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	service := &Service{Store: store, DefaultTenant: "default"}
	api := &API{Store: store, Service: service, IdentityHMACSecret: "secret", Now: func() time.Time { return now }}
	if err := store.PutSilence(context.Background(), Silence{
		ID: "sil-billing", Tenant: "default", Partition: "billing",
		Matchers: []Matcher{{Name: "a", Value: "b"}}, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v2/silence/sil-billing", nil)
	req.Header.Set("X-Doctor-User", "operator")
	req.Header.Set("X-Doctor-Partition-Access", "payments")
	req.Header.Set("X-Doctor-Identity-Sig", SignIdentityWithPartitions("secret", "operator", "", "", "payments"))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("forbidden silence = %d", rec.Code)
	}
}
