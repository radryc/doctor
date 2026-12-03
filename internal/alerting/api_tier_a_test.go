package alerting

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tierAReq(t *testing.T, api *API, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	switch value := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case []byte:
		reader = bytes.NewReader(value)
	default:
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, target, reader)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	return rec
}

func tierASeedAlert(t *testing.T, api *API, fingerprint, status, severity, source, partition string) Alert {
	t.Helper()
	now := time.Now().UTC()
	alert := Alert{
		Fingerprint: fingerprint, Source: source, Tenant: "default", Partition: partition,
		Status: status, Severity: severity, StartsAt: now,
		Labels: map[string]string{"alertname": fingerprint, "partition": partition},
	}
	if status == StatusResolved {
		alert.EndsAt = &now
	}
	applied, err := api.Service.Apply(context.Background(), alert)
	if err != nil {
		t.Fatalf("apply alert: %v", err)
	}
	return *applied
}

func TestSubspaceAPIIntakeListAndResolve(t *testing.T) {
	api, _ := testAPI(t)
	api.Now = func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) }
	api.Service.Now = api.Now

	body := map[string]any{
		"dedupeKey": "maintenance-1",
		"severity":  "critical",
		"labels":    map[string]string{"alertname": "Maintenance", "team": "sre"},
		"annotations": map[string]string{
			"summary": "maintenance window",
		},
		"audience": map[string]any{"type": "partitions", "partitions": []string{"payments"}},
	}
	rec := tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace?tenant=default", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("subspace POST = %d %s", rec.Code, rec.Body.String())
	}

	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts?tenant=default&scope=subspace", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("subspace list = %d %s", rec.Code, rec.Body.String())
	}
	var listed struct {
		Alerts   []Alert `json:"alerts"`
		Returned int     `json:"returned"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if listed.Returned != 1 || len(listed.Alerts) != 1 {
		t.Fatalf("listed = %#v", listed)
	}

	// Preview validates without persisting.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/preview", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/preview", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad preview = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/preview", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid preview = %d", rec.Code)
	}

	// Resolve the alert by dedupe key.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/maintenance-1/resolve?tenant=default", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve = %d %s", rec.Code, rec.Body.String())
	}
	var resolved Alert
	if err := json.Unmarshal(rec.Body.Bytes(), &resolved); err != nil {
		t.Fatal(err)
	}
	if resolved.Status != StatusResolved {
		t.Fatalf("resolved status = %q", resolved.Status)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/missing/resolve?tenant=default", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing resolve = %d", rec.Code)
	}

	// Method and payload errors.
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/subspace", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("subspace GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/preview", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("preview nil body = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/subspace/preview", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("preview GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/subspace/k/resolve", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("resolve GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad subspace = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid subspace = %d", rec.Code)
	}
}

func TestSubspaceAPIForbiddenAndServiceToken(t *testing.T) {
	api, _ := testAPI(t)
	body := map[string]any{
		"dedupeKey": "denied",
		"audience":  map[string]any{"type": "all"},
	}

	api.AllowAll = false
	rec := tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace?tenant=default", body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anon subspace = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/subspace/denied/resolve?tenant=default", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anon resolve = %d", rec.Code)
	}

	// A service token with unsigned identity headers still authenticates the
	// request as a service; isServiceToken allows the write.
	api.ServiceToken = "service-secret"
	req := httptest.NewRequest(http.MethodPost, "/v1/alerts/subspace?tenant=default", bytes.NewReader(mustJSON(t, body)))
	req.Header.Set("Authorization", "Bearer service-secret")
	req.Header.Set("X-Doctor-User", "someone")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("service token subspace = %d %s", rec.Code, rec.Body.String())
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSubspaceServiceAudienceAndExpiry(t *testing.T) {
	api, _ := testAPI(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	api.Service.Now = func() time.Time { return now }

	audiences := []Audience{
		{Type: "all"},
		{Type: "tenant-admins"},
		{Type: "partitions", Partitions: []string{"payments"}},
		{Type: "groups", Groups: []string{"sre"}},
	}
	for i, audience := range audiences {
		key := "key-" + string(rune('a'+i))
		if _, err := api.Service.UpsertSubspace(ctx, SubspaceRequest{
			DedupeKey: key, Audience: audience, Labels: map[string]string{"alertname": key},
		}, "default", "u"); err != nil {
			t.Fatalf("upsert %s: %v", key, err)
		}
	}
	// An alert with no audience is invisible to non-admins.
	if _, err := api.Service.Apply(ctx, Alert{
		Fingerprint: "no-audience", Source: "subspace", Tenant: "default", Partition: SubspacePartition,
		Status: StatusFiring, Labels: map[string]string{"alertname": "x"},
	}); err != nil {
		t.Fatal(err)
	}

	admin := Identity{Admin: true}
	if list, err := api.Service.ListSubspace(ctx, "default", admin); err != nil || len(list) != 5 {
		t.Fatalf("admin list = %d err=%v", len(list), err)
	}

	allVisible := Identity{Partitions: map[string]bool{"*": true}}
	list, err := api.Service.ListSubspace(ctx, "default", allVisible)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 { // all + partitions (payments) via wildcard
		t.Fatalf("wildcard list = %#v", list)
	}

	empty := Identity{Partitions: map[string]bool{}}
	list, err = api.Service.ListSubspace(ctx, "default", empty)
	if err != nil {
		t.Fatal(err)
	}
	for _, alert := range list {
		if alert.Audience != nil && alert.Audience.Type == "all" {
			t.Fatal("all audience with no partitions should be hidden")
		}
	}

	grouped := Identity{Groups: []string{"SRE"}, Partitions: map[string]bool{"payments": true}}
	list, err = api.Service.ListSubspace(ctx, "default", grouped)
	if err != nil {
		t.Fatal(err)
	}
	var sawGroup, sawPartition bool
	for _, alert := range list {
		if alert.Audience == nil {
			continue
		}
		switch alert.Audience.Type {
		case "groups":
			sawGroup = true
		case "partitions":
			sawPartition = true
		}
	}
	if !sawGroup || !sawPartition {
		t.Fatalf("grouped list = %#v", list)
	}

	// Expired alerts resolve; future and already-resolved alerts are skipped.
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	if _, err := api.Service.UpsertSubspace(ctx, SubspaceRequest{
		DedupeKey: "expired", Audience: Audience{Type: "all"}, ExpiresAt: &past,
	}, "default", "u"); err != nil {
		t.Fatal(err)
	}
	if _, err := api.Service.UpsertSubspace(ctx, SubspaceRequest{
		DedupeKey: "future", Audience: Audience{Type: "all"}, ExpiresAt: &future,
	}, "default", "u"); err != nil {
		t.Fatal(err)
	}
	if err := api.Service.ExpireSubspace(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	resolved, err := api.Service.ResolveSubspace(ctx, "default", "expired")
	if err == nil && resolved.Status != StatusResolved {
		t.Fatalf("expired status = %q", resolved.Status)
	}
	// The future alert is still present.
	list, err = api.Service.ListSubspace(ctx, "default", admin)
	if err != nil {
		t.Fatal(err)
	}
	var futureSeen bool
	for _, alert := range list {
		if alert.DedupeKey == "future" && alert.Status == StatusFiring {
			futureSeen = true
		}
	}
	if !futureSeen {
		t.Fatalf("future alert missing: %#v", list)
	}

	// Invalid requests are rejected.
	if _, err := api.Service.UpsertSubspace(ctx, SubspaceRequest{}, "default", "u"); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestSubspaceValidateCases(t *testing.T) {
	cases := []struct {
		name string
		req  SubspaceRequest
		ok   bool
	}{
		{"valid all", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "all"}}, true},
		{"valid partitions", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "partitions", Partitions: []string{"p"}}}, true},
		{"valid groups", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "groups", Groups: []string{"g"}}}, true},
		{"missing key", SubspaceRequest{Audience: Audience{Type: "all"}}, false},
		{"missing type", SubspaceRequest{DedupeKey: "k"}, false},
		{"bad type", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "nobody"}}, false},
		{"partitions empty", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "partitions"}}, false},
		{"owners empty", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "partition-owners"}}, false},
		{"groups empty", SubspaceRequest{DedupeKey: "k", Audience: Audience{Type: "groups"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.req.Validate()
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestAlertsAPIFiltersSummaryAndDetailErrors(t *testing.T) {
	api, _ := testAPI(t)
	tierASeedAlert(t, api, "fp-firing", StatusFiring, "critical", "guardian", "payments")
	tierASeedAlert(t, api, "fp-pending", StatusPending, "warning", "guardian", "payments")
	tierASeedAlert(t, api, "fp-resolved", StatusResolved, "critical", "sentinel", "payments")
	tierASeedAlert(t, api, "fp-other", StatusFiring, "critical", "guardian", "search")

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts?tenant=default&partition=payments&status=firing&severity=critical&source=guardian", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered list = %d %s", rec.Code, rec.Body.String())
	}
	var filtered struct {
		Alerts   []Alert `json:"alerts"`
		Returned int     `json:"returned"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.Returned != 1 || filtered.Alerts[0].Fingerprint != "fp-firing" {
		t.Fatalf("filtered = %#v", filtered)
	}

	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts?tenant=default&partition=payments&status=no_data", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.Returned != 0 {
		t.Fatalf("no_data filter = %#v", filtered)
	}

	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/summary?tenant=default", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary = %d %s", rec.Code, rec.Body.String())
	}
	var summaries struct {
		Partitions []PartitionAlertSummary `json:"partitions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &summaries); err != nil {
		t.Fatal(err)
	}
	if len(summaries.Partitions) != 2 {
		t.Fatalf("summaries = %#v", summaries.Partitions)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/summary", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("summary POST = %d", rec.Code)
	}

	// Detail errors and method guards.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/fp-firing?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("detail POST = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPatch, "/v1/alerts/fp-firing/ack?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("ack PATCH = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("empty detail = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("alerts POST = %d", rec.Code)
	}

	// Anonymous callers cannot read or ack.
	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon alerts = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/fp-firing?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon detail = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/fp-firing/ack?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon ack = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts?tenant=default&scope=subspace", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("anon subspace list = %d", rec.Code)
	}
}

func TestSilencesAPIForbiddenAndPartitionScope(t *testing.T) {
	api, _ := testAPI(t)
	now := time.Now().UTC()
	body := map[string]any{
		"matchers": []map[string]string{{"name": "alertname", "operator": "=", "value": "x"}},
		"startsAt": now.Add(-time.Hour),
		"endsAt":   now.Add(time.Hour),
		"scope":    "partition",
	}

	rec := tierAReq(t, api, http.MethodPost, "/v1/alerts/silences?tenant=default&partition=payments", body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("partition silence = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/silences?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("silences PUT = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/silences/default/payments/whatever", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("silence GET = %d", rec.Code)
	}

	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/silences?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon silences = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/silences?tenant=default&partition=payments", body)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon create silence = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/silences/default/payments/id", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon delete silence = %d", rec.Code)
	}
}

func TestPolicyAPIs(t *testing.T) {
	api, _ := testAPI(t)

	// AWS.
	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("aws GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", map[string]any{"default": "import-all"})
	if rec.Code != http.StatusOK {
		t.Fatalf("aws PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("aws bad body = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", map[string]any{"default": "bogus"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("aws invalid = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("aws DELETE = %d", rec.Code)
	}

	// GCP.
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/sources/gcp/policy?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("gcp GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/gcp/policy?tenant=default&partition=payments", map[string]any{"default": "ignore-all"})
	if rec.Code != http.StatusOK {
		t.Fatalf("gcp PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/gcp/policy?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("gcp bad body = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/gcp/policy?tenant=default&partition=payments", map[string]any{"default": "bogus"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("gcp invalid = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/sources/gcp/policy?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("gcp DELETE = %d", rec.Code)
	}

	// Guardian.
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/sources/guardian/policy?tenant=default", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("guardian missing partition = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/sources/guardian/policy?partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("guardian default tenant = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/guardian/policy?tenant=default&partition=payments", map[string]any{"alertOnLocked": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("guardian PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/guardian/policy?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("guardian bad body = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/guardian/policy?tenant=default&partition=payments", map[string]any{
		"alerts": map[string]any{"": map[string]any{"for": "1m"}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("guardian invalid = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/sources/guardian/policy?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("guardian DELETE = %d", rec.Code)
	}

	// Anonymous callers.
	api.AllowAll = false
	for _, path := range []string{
		"/v1/alerts/sources/aws/policy?tenant=default&partition=payments",
		"/v1/alerts/sources/gcp/policy?tenant=default&partition=payments",
		"/v1/alerts/sources/guardian/policy?tenant=default&partition=payments",
	} {
		rec = tierAReq(t, api, http.MethodGet, path, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("anon GET %s = %d", path, rec.Code)
		}
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/sources/aws/policy?tenant=default&partition=payments", map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon aws PUT = %d", rec.Code)
	}
}

func TestReceiversAPIBranches(t *testing.T) {
	api, _ := testAPI(t)

	// Tenant-wide view.
	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/receivers?tenant=default", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default", map[string]any{
		"receivers": []map[string]any{{"name": "hook", "type": "webhook", "url": "http://example"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("legacy bad PUT = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/receivers?tenant=default", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("legacy DELETE = %d", rec.Code)
	}

	// Partition-scoped view.
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=payments", map[string]any{
		"receivers": []map[string]any{{"name": "hook", "type": "webhook", "url": "http://example"}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("partition PUT = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/receivers?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("partition GET = %d %s", rec.Code, rec.Body.String())
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("partition bad PUT = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPatch, "/v1/alerts/receivers?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("partition PATCH = %d", rec.Code)
	}

	// Anonymous callers.
	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/receivers?tenant=default", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon legacy GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default", map[string]any{})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("anon legacy PUT = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/receivers?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon partition GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/receivers?tenant=default&partition=payments", map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon partition PUT = %d", rec.Code)
	}
}

func TestRoutingOverviewAndDeliveryAPI(t *testing.T) {
	api, store := testAPI(t)
	ctx := context.Background()
	for _, partition := range []string{"payments", "search"} {
		if err := store.PutPartitionRouting(ctx, "default", partition, PartitionRouting{
			Receivers:       []Receiver{{Name: "zulu", Type: "webhook", URL: "http://example"}, {Name: "alpha", Type: "webhook", URL: "http://example"}},
			DefaultReceiver: "alpha",
		}); err != nil {
			t.Fatal(err)
		}
	}

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/routing/overview?tenant=default", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview = %d %s", rec.Code, rec.Body.String())
	}
	var overview struct {
		Partitions []struct {
			Partition     string   `json:"partition"`
			Receivers     int      `json:"receivers"`
			ReceiverNames []string `json:"receiverNames"`
		} `json:"partitions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if len(overview.Partitions) != 2 || overview.Partitions[0].Receivers != 2 {
		t.Fatalf("overview = %#v", overview)
	}
	if overview.Partitions[0].ReceiverNames[0] != "alpha" {
		t.Fatalf("receiver names not sorted: %#v", overview.Partitions[0].ReceiverNames)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/routing/overview?tenant=default", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("overview POST = %d", rec.Code)
	}

	if err := store.PutOutbox(ctx, OutboxRecord{ID: "o1", Tenant: "default", Partition: "payments", Channel: "alpha", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutOutbox(ctx, OutboxRecord{ID: "o2", Tenant: "default", Partition: "search", Channel: "alpha", Status: "pending"}); err != nil {
		t.Fatal(err)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/delivery?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delivery = %d %s", rec.Code, rec.Body.String())
	}
	var delivery struct {
		Returned int `json:"returned"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &delivery); err != nil {
		t.Fatal(err)
	}
	if delivery.Returned != 1 {
		t.Fatalf("delivery returned = %d", delivery.Returned)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/delivery", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &delivery); err != nil {
		t.Fatal(err)
	}
	if delivery.Returned != 2 {
		t.Fatalf("unfiltered delivery returned = %d", delivery.Returned)
	}

	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/routing/overview?tenant=default", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon overview = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/delivery?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon delivery = %d", rec.Code)
	}
}

func TestGuardianIntakeAPIAndSignature(t *testing.T) {
	api, _ := testAPI(t)
	key := []byte("guardian-secret")
	api.Service.GuardianHMACKey = key
	api.Service.Now = func() time.Time { return time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC) }

	body := mustJSON(t, GuardianAlert{
		Event: "partition.failing", Partition: "payments", Status: "firing",
		Severity: "critical", Summary: "failing",
	})
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/v1/alerts/intake/guardian", bytes.NewReader(body))
	req.Header.Set("X-Guardian-Signature", signature)
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed intake = %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/intake/guardian", bytes.NewReader(body))
	req.Header.Set("X-Guardian-Signature", "sha256=deadbeef")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature = %d", rec.Code)
	}

	badBody := []byte(`{`)
	badMac := hmac.New(sha256.New, key)
	_, _ = badMac.Write(badBody)
	badSignature := "sha256=" + hex.EncodeToString(badMac.Sum(nil))
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts/intake/guardian", bytes.NewReader(badBody))
	req.Header.Set("X-Guardian-Signature", badSignature)
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad JSON = %d", rec.Code)
	}

	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/intake/guardian", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("guardian GET = %d", rec.Code)
	}

	// Without an HMAC key and without admin/allow-all the endpoint is closed.
	api.AllowAll = false
	api.Service.GuardianHMACKey = nil
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/intake/guardian", body)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("closed guardian intake = %d", rec.Code)
	}
}
