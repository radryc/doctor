package alerting

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func tierARuleFile() *RuleFile {
	spec := testSpec(SignalErrors)
	spec.Summary = "checkout failing"
	return &RuleFile{Version: 1, Groups: []RuleGroup{{
		Name: "checkout", Tenant: "default", Partition: "payments", Interval: Duration(time.Minute),
		Rules: []AlertRule{{Alert: "CheckoutErrors", Mode: ModeGuided, Spec: spec}},
	}}}
}

func TestRuleAPIBranches(t *testing.T) {
	api, store := testAPI(t)
	file := tierARuleFile()
	if err := store.PutRuleGroup(context.Background(), "default", "payments", "checkout", file); err != nil {
		t.Fatal(err)
	}

	// Bad path shape.
	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/rules/default/payments", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad rule path = %d", rec.Code)
	}
	// Bad update payload.
	rec = tierAReq(t, api, http.MethodPut, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad rule update = %d", rec.Code)
	}
	// The collection handler is read-only.
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("rules POST = %d", rec.Code)
	}
	// Wrong method on one group.
	rec = tierAReq(t, api, http.MethodPatch, "/v1/alerts/rules/default/payments/checkout", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("rule PATCH = %d", rec.Code)
	}
	// Deleting a missing group is a 404.
	rec = tierAReq(t, api, http.MethodDelete, "/v1/alerts/rules/default/payments/missing?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing group = %d", rec.Code)
	}
	// Partition filter that matches nothing.
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/rules?tenant=default&partition=search", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered rules = %d %s", rec.Code, rec.Body.String())
	}
	var groups struct {
		Groups []map[string]any `json:"groups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups.Groups) != 0 {
		t.Fatalf("filtered groups = %#v", groups.Groups)
	}

	// Anonymous callers.
	api.AllowAll = false
	for _, tc := range []struct {
		method string
		path   string
		code   int
	}{
		{http.MethodGet, "/v1/alerts/rules?tenant=default&partition=payments", http.StatusNotFound},
		{http.MethodGet, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", http.StatusNotFound},
		{http.MethodPut, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", http.StatusNotFound},
		{http.MethodDelete, "/v1/alerts/rules/default/payments/checkout?tenant=default&partition=payments", http.StatusNotFound},
	} {
		rec = tierAReq(t, api, tc.method, tc.path, nil)
		if rec.Code != tc.code {
			t.Fatalf("anon %s %s = %d", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRuleCompileAPIBranches(t *testing.T) {
	api, _ := testAPI(t)

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/rules/compile?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("compile GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("compile bad JSON = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("compile no spec = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", map[string]any{
		"spec": map[string]any{"signal": "bogus"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("compile bad spec = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", map[string]any{
		"spec": testSpec(SignalErrors),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("compile = %d %s", rec.Code, rec.Body.String())
	}
	var compiled struct {
		Expr string `json:"expr"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &compiled); err != nil || compiled.Expr == "" {
		t.Fatalf("compiled = %#v err=%v", compiled, err)
	}

	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon compile = %d", rec.Code)
	}
}

func TestRulePreviewAPIBranches(t *testing.T) {
	api, _ := testAPI(t)

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/rules/preview?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("preview GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{"expr": "up"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("preview no querier = %d", rec.Code)
	}

	api.Service.Querier = &fakeQuerier{data: map[string]any{"data": map[string]any{"result": []any{}}}}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", []byte(`{`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("preview bad JSON = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("preview empty = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"spec": map[string]any{"signal": "bogus"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("preview bad spec = %d", rec.Code)
	}

	api.Service.Querier = &fakeQuerier{data: map[string]any{"data": map[string]any{"result": []any{
		"not-a-map",
		map[string]any{"metric": map[string]any{"service": "checkout", "ignored": 1}, "value": []any{float64(1), "0.25"}},
	}}}}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{"expr": "up"})
	if rec.Code != http.StatusOK {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	var preview struct {
		Instances []map[string]any `json:"instances"`
		WouldFire bool             `json:"wouldFire"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Instances) != 1 || !preview.WouldFire {
		t.Fatalf("preview = %#v", preview)
	}
	if preview.Instances[0]["value"] != "0.25" {
		t.Fatalf("preview instance = %#v", preview.Instances[0])
	}

	api.Service.Querier = &fakeQuerier{err: errors.New("query failed")}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{"expr": "up"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("preview query error = %d", rec.Code)
	}

	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{"expr": "up"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon preview = %d", rec.Code)
	}
}

func TestRuleTestAPIBranches(t *testing.T) {
	api, store := testAPI(t)
	file := tierARuleFile()
	if err := store.PutRuleGroup(context.Background(), "default", "payments", "checkout", file); err != nil {
		t.Fatal(err)
	}
	api.Service.Querier = &fakeQuerier{data: ruleVector("0.12")}

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/rules/test?tenant=default&partition=payments&group=checkout", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("test GET = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/test?tenant=default&partition=payments&group=missing", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("test missing group = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/test?tenant=default&partition=payments&group=checkout", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test = %d %s", rec.Code, rec.Body.String())
	}
	var results struct {
		Results []RuleEvalResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &results); err != nil {
		t.Fatal(err)
	}
	if len(results.Results) != 1 {
		t.Fatalf("results = %#v", results)
	}

	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/test?tenant=default&partition=payments&group=checkout", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon test = %d", rec.Code)
	}
}

// Ensure the request helper stays exercised with a raw reader body.
func TestAPIRawBodyHelper(t *testing.T) {
	api, _ := testAPI(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/alerts/rules/compile?tenant=default&partition=payments", bytes.NewReader([]byte(`{"spec":null}`)))
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw helper = %d", rec.Code)
	}
}

func TestRulePreviewAPILogTrace(t *testing.T) {
	api, _ := testAPI(t)

	rec := tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"kind": "log",
		"log":  map[string]any{"selector": "{service=\"api\"}", "condition": map[string]any{"type": "count", "operator": "gt", "threshold": 5}},
	})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("log preview without count backend = %d", rec.Code)
	}

	api.Service.CountQuerier = &fakeCountQuerier{logs: 7, traces: 2}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"kind": "log",
		"log":  map[string]any{"selector": "{service=\"api\"}", "condition": map[string]any{"type": "count", "operator": "gt", "threshold": 5}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("log preview = %d %s", rec.Code, rec.Body.String())
	}
	var preview struct {
		Kind      string `json:"kind"`
		Value     string `json:"value"`
		WouldFire bool   `json:"wouldFire"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Kind != "log" || preview.Value != "7" || !preview.WouldFire {
		t.Fatalf("log preview = %#v", preview)
	}

	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"kind":  "trace",
		"trace": map[string]any{"query": "{ status = error }", "condition": map[string]any{"type": "count", "operator": "gte", "threshold": 2}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("trace preview = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Kind != "trace" || preview.Value != "2" || !preview.WouldFire {
		t.Fatalf("trace preview = %#v", preview)
	}

	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"kind": "log",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing log spec = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/rules/preview?tenant=default&partition=payments", map[string]any{
		"kind": "log",
		"log":  map[string]any{"selector": "", "condition": map[string]any{"type": "count", "operator": "gt", "threshold": 1}},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid log spec = %d", rec.Code)
	}
}
