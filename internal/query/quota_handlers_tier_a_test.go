package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func quotaTestProvider(t *testing.T) *quota.Provider {
	t.Helper()
	bundle := policy.Bundle{
		FormatVersion: 1,
		Version:       "v1",
		Quotas: &policy.QuotaBundle{
			Defaults: policy.Quota{
				Enforcement: "observe",
				Query:       &policy.QueryQuota{RequestsPerSecond: 20, MaxConcurrent: 4, MaxSeries: 5},
			},
			Partitions: map[string]policy.Quota{
				"checkout": {
					Profile: "standard",
					Query:   &policy.QueryQuota{RequestsPerSecond: 100, MaxConcurrent: 20},
				},
			},
			Subjects: map[string]policy.Quota{
				"user:alice": {Query: &policy.QueryQuota{RequestsPerSecond: 50, MaxConcurrent: 8}},
			},
			KnownPartitions: []string{"checkout", "payments"},
		},
	}
	pol := policy.New(bundle)
	return quota.NewProvider(quota.ProviderOptions{PolicyFunc: func() *policy.Policy { return pol }})
}

func TestHandleQuotaDisabledAndMethods(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleQuota(rec, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var payload quotaDashboardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Enabled {
		t.Fatal("expected disabled quota")
	}
	if payload.GeneratedAt == "" {
		t.Fatal("expected generated_at")
	}

	rec = httptest.NewRecorder()
	svc.handleQuota(rec, httptest.NewRequest(http.MethodPost, "/v1/quota", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestHandleQuotaFiltersAndTruncates(t *testing.T) {
	svc := &Service{quotaProvider: quotaTestProvider(t)}
	req := httptest.NewRequest(http.MethodGet, "/v1/quota?partition=payments&limit=1", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), authz.Identity{Subject: "alice"}))
	rec := httptest.NewRecorder()
	svc.handleQuota(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload quotaDashboardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Enabled || !payload.PolicyReady {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.PolicyVersion == "" {
		t.Fatal("expected policy version")
	}
	if payload.Mode != "observe" {
		t.Fatalf("mode = %q", payload.Mode)
	}
	if len(payload.Partitions) != 1 || payload.Partitions[0].Name != "payments" {
		t.Fatalf("partitions = %+v", payload.Partitions)
	}
	if payload.Truncated {
		t.Fatal("single filtered partition must not be truncated")
	}
	if payload.Ingest == nil || payload.Ingest.Configured {
		t.Fatalf("ingest = %+v", payload.Ingest)
	}

	// Unknown partition filter yields no partitions and truncated remains false.
	req = httptest.NewRequest(http.MethodGet, "/v1/quota?partition=unknown", nil)
	rec = httptest.NewRecorder()
	svc.handleQuota(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Partitions) != 0 {
		t.Fatalf("partitions = %+v", payload.Partitions)
	}

	// Limit truncation across both known partitions.
	req = httptest.NewRequest(http.MethodGet, "/v1/quota?limit=1", nil)
	rec = httptest.NewRecorder()
	svc.handleQuota(rec, req)
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Partitions) != 1 || !payload.Truncated {
		t.Fatalf("payload = %+v", payload)
	}

	// Default limit covers the empty value path.
	if got := parseQuotaLimit(""); got != 500 {
		t.Fatalf("default limit = %d", got)
	}
	if got := parseQuotaLimit("abc"); got != 500 {
		t.Fatalf("invalid limit = %d", got)
	}
	if got := parseQuotaLimit("0"); got != 500 {
		t.Fatalf("zero limit = %d", got)
	}
	if got := parseQuotaLimit("99999"); got != 5000 {
		t.Fatalf("capped limit = %d", got)
	}
	if got := parseQuotaLimit(" 7 "); got != 7 {
		t.Fatalf("trimmed limit = %d", got)
	}
}

func TestHandleQuotaDefaultPartition(t *testing.T) {
	provider := quota.NewProvider(quota.ProviderOptions{})
	svc := &Service{quotaProvider: provider, defaultPartition: "fallback"}
	rec := httptest.NewRecorder()
	svc.handleQuota(rec, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
	var payload quotaDashboardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Partitions) != 1 || payload.Partitions[0].Name != "fallback" {
		t.Fatalf("partitions = %+v", payload.Partitions)
	}

	empty := &Service{quotaProvider: provider}
	rec = httptest.NewRecorder()
	empty.handleQuota(rec, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Partitions) != 0 {
		t.Fatalf("partitions = %+v", payload.Partitions)
	}
}

func TestHandleQuotaIngestUsage(t *testing.T) {
	ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/quota/usage" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			t.Errorf("authorization = %q", got)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":      true,
			"policy_ready": true,
			"usage": []map[string]any{
				{"key": "partition:checkout:logs", "value": 1.0},
				{"key": "partition:other:logs", "value": 2.0},
			},
		})
	}))
	defer ingest.Close()

	svc := &Service{
		quotaProvider: quotaTestProvider(t),
		ingestURL:     ingest.URL,
		ingestToken:   "token",
		ingestClient:  ingest.Client(),
	}
	rec := httptest.NewRecorder()
	svc.handleQuota(rec, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload quotaDashboardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Ingest == nil || !payload.Ingest.Configured || !payload.Ingest.Enabled || !payload.Ingest.PolicyReady {
		t.Fatalf("ingest = %+v", payload.Ingest)
	}
	// The usage filter only keeps visible partitions.
	if len(payload.Ingest.Usage) != 1 || payload.Ingest.Usage[0].Key != "partition:checkout:logs" {
		t.Fatalf("ingest usage = %+v", payload.Ingest.Usage)
	}
}

func TestIngestQuotaUsageErrors(t *testing.T) {
	t.Run("non-200", func(t *testing.T) {
		ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		defer ingest.Close()
		svc := &Service{ingestURL: ingest.URL, ingestClient: ingest.Client()}
		view := svc.ingestQuotaUsage(httptest.NewRequest(http.MethodGet, "/", nil).Context())
		if view == nil || !view.Configured || view.Error == "" {
			t.Fatalf("view = %+v", view)
		}
	})

	t.Run("bad json", func(t *testing.T) {
		ingest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("{bad"))
		}))
		defer ingest.Close()
		svc := &Service{ingestURL: ingest.URL, ingestClient: ingest.Client()}
		view := svc.ingestQuotaUsage(httptest.NewRequest(http.MethodGet, "/", nil).Context())
		if view == nil || view.Error == "" {
			t.Fatalf("view = %+v", view)
		}
	})

	t.Run("unreachable", func(t *testing.T) {
		svc := &Service{ingestURL: "http://127.0.0.1:1", ingestClient: &http.Client{}}
		view := svc.ingestQuotaUsage(httptest.NewRequest(http.MethodGet, "/", nil).Context())
		if view == nil || view.Error == "" {
			t.Fatalf("view = %+v", view)
		}
	})

	t.Run("bad request", func(t *testing.T) {
		svc := &Service{ingestURL: "://bad", ingestClient: &http.Client{}}
		view := svc.ingestQuotaUsage(httptest.NewRequest(http.MethodGet, "/", nil).Context())
		if view == nil || view.Error == "" {
			t.Fatalf("view = %+v", view)
		}
	})
}

func TestEnforceSeriesLimit(t *testing.T) {
	// No provider: always allowed.
	if !(&Service{}).enforceSeriesLimit(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), []any{1, 2, 3}) {
		t.Fatal("nil provider must allow")
	}
	if !(&Service{}).enforceSeriesLimitCount(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), 100) {
		t.Fatal("nil provider must allow")
	}
	var nilSvc *Service
	if !nilSvc.enforceSeriesLimitCount(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), 100) {
		t.Fatal("nil service must allow")
	}

	// Observe mode allows an over-limit count.
	observe := &Service{quotaProvider: quotaTestProvider(t)}
	rec := httptest.NewRecorder()
	if !observe.enforceSeriesLimitCount(rec, httptest.NewRequest(http.MethodGet, "/", nil), 1000) {
		t.Fatal("observe mode must allow")
	}
	if rec.Code != http.StatusOK && rec.Body.Len() > 0 {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}

	// Enforce mode rejects.
	bundle := policy.Bundle{
		FormatVersion: 1,
		Quotas: &policy.QuotaBundle{
			Defaults: policy.Quota{
				Enforcement: "enforce",
				Query:       &policy.QueryQuota{MaxSeries: 2},
			},
		},
	}
	pol := policy.New(bundle)
	enforcing := &Service{quotaProvider: quota.NewProvider(quota.ProviderOptions{
		PolicyFunc: func() *policy.Policy { return pol },
	})}
	rec = httptest.NewRecorder()
	if enforcing.enforceSeriesLimit(rec, httptest.NewRequest(http.MethodGet, "/", nil), map[string]any{
		"data": map[string]any{"result": []any{1, 2, 3}},
	}) {
		t.Fatal("expected series limit rejection")
	}
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Under the limit is allowed.
	rec = httptest.NewRecorder()
	if !enforcing.enforceSeriesLimitCount(rec, httptest.NewRequest(http.MethodGet, "/", nil), 1) {
		t.Fatal("under-limit count must be allowed")
	}

	// Partition-scoped enforcement wins over the global observe mode.
	partitionBundle := policy.Bundle{
		FormatVersion: 1,
		Quotas: &policy.QuotaBundle{
			Defaults: policy.Quota{
				Enforcement: "observe",
				Query:       &policy.QueryQuota{MaxSeries: 2},
			},
			Partitions: map[string]policy.Quota{
				"p1": {Enforcement: "enforce", Query: &policy.QueryQuota{MaxSeries: 2}},
			},
			KnownPartitions: []string{"p1"},
		},
	}
	ppol := policy.New(partitionBundle)
	partitionSvc := &Service{quotaProvider: quota.NewProvider(quota.ProviderOptions{
		PolicyFunc: func() *policy.Policy { return ppol },
	})}
	rec = httptest.NewRecorder()
	if partitionSvc.enforceSeriesLimitCount(rec, httptest.NewRequest(http.MethodGet, "/?partition=p1", nil), 5) {
		t.Fatal("expected partition enforcement")
	}

	// Subject enforcement forces rejection even in observe mode.
	subjectBundle := policy.Bundle{
		FormatVersion: 1,
		Quotas: &policy.QuotaBundle{
			Defaults: policy.Quota{
				Enforcement: "observe",
				Query:       &policy.QueryQuota{MaxSeries: 2},
			},
			Subjects: map[string]policy.Quota{
				"user:bob": {Enforcement: "enforce", Query: &policy.QueryQuota{MaxSeries: 2}},
			},
		},
	}
	spol := policy.New(subjectBundle)
	subjectSvc := &Service{quotaProvider: quota.NewProvider(quota.ProviderOptions{
		PolicyFunc: func() *policy.Policy { return spol },
	})}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(authz.ContextWithIdentity(req.Context(), authz.Identity{Subject: "bob"}))
	rec = httptest.NewRecorder()
	if subjectSvc.enforceSeriesLimitCount(rec, req, 5) {
		t.Fatal("expected subject enforcement")
	}
}

func TestCountResultSeries(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  int
	}{
		{"nil", nil, 0},
		{"slice", []any{1, 2, 3}, 3},
		{"result", map[string]any{"result": []any{1}}, 1},
		{"traces", map[string]any{"traces": []any{1, 2}}, 2},
		{"series", map[string]any{"series": []any{1, 2, 3}}, 3},
		{"nested data", map[string]any{"data": map[string]any{"result": []any{1, 2}}}, 2},
		{"data slice", map[string]any{"data": []any{1}}, 1},
		{"reflected slice", []string{"a", "b"}, 2},
		{"scalar", "nope", 0},
		{"nil map", map[string]any{"result": nil}, 0},
	}
	for _, tc := range cases {
		if got := countResultSeries(tc.value); got != tc.want {
			t.Fatalf("%s: countResultSeries = %d, want %d", tc.name, got, tc.want)
		}
	}
	if n, ok := sliceLen(nil); ok || n != 0 {
		t.Fatalf("sliceLen(nil) = %d, %v", n, ok)
	}
	if n, ok := sliceLen([]any{1, 2}); !ok || n != 2 {
		t.Fatalf("sliceLen = %d, %v", n, ok)
	}
	if _, ok := sliceLen("string"); ok {
		t.Fatal("sliceLen accepted a string")
	}
}

func TestEnforcementLabel(t *testing.T) {
	if got := enforcementLabel(true); got != "enforce" {
		t.Fatalf("got %q", got)
	}
	if got := enforcementLabel(false); got != "observe" {
		t.Fatalf("got %q", got)
	}
}

func TestQuotaPartitionsWithGate(t *testing.T) {
	svc := &Service{quotaProvider: quotaTestProvider(t)}
	if got := svc.quotaPartitions(authz.Identity{}); len(got) != 2 || got[0] != "checkout" || got[1] != "payments" {
		t.Fatalf("partitions = %v", got)
	}
}
