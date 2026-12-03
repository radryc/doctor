package ruler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/store"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

// ---- shared fakes ----

type errFileStore struct {
	inner           *MemoryStore
	readErr         error
	listDirErr      error
	upsertErr       error
	deleteErr       error
	listVersionsErr error
}

func newErrFileStore() *errFileStore { return &errFileStore{inner: NewMemoryStore()} }

func (f *errFileStore) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.inner.ReadFile(ctx, path)
}
func (f *errFileStore) ListDir(ctx context.Context, dir string) ([]store.DirEntry, error) {
	if f.listDirErr != nil {
		return nil, f.listDirErr
	}
	return f.inner.ListDir(ctx, dir)
}
func (f *errFileStore) UpsertPaths(ctx context.Context, token string, writes []store.PathWrite, m store.MutationContext) (store.BatchRevision, error) {
	if f.upsertErr != nil {
		return store.BatchRevision{}, f.upsertErr
	}
	return f.inner.UpsertPaths(ctx, token, writes, m)
}
func (f *errFileStore) DeletePaths(ctx context.Context, token string, deletes []store.PathDelete, m store.MutationContext) (store.BatchRevision, error) {
	if f.deleteErr != nil {
		return store.BatchRevision{}, f.deleteErr
	}
	return f.inner.DeletePaths(ctx, token, deletes, m)
}
func (f *errFileStore) ListVersions(ctx context.Context, token, path string) ([]store.FileVersion, error) {
	if f.listVersionsErr != nil {
		return nil, f.listVersionsErr
	}
	return f.inner.ListVersions(ctx, token, path)
}

type modifyOnlyAuthorizer struct{ allow bool }

func (m modifyOnlyAuthorizer) CanModify(context.Context, string, string) bool { return m.allow }

type sequenceQuerier struct {
	steps []struct {
		data    map[string]any
		partial bool
		err     error
	}
	calls int
}

func (s *sequenceQuerier) PromInstant(context.Context, string, time.Time) (map[string]any, bool, error) {
	i := s.calls
	if i >= len(s.steps) {
		i = len(s.steps) - 1
	}
	s.calls++
	step := s.steps[i]
	return step.data, step.partial, step.err
}

type errorWriter struct{ err error }

func (e errorWriter) WriteMetrics(context.Context, []segment.MetricPointRecord) error { return e.err }

// ---- API coverage ----

func newMemoryAPI(t *testing.T) *API {
	t.Helper()
	return &API{Store: NewStore(NewMemoryStore(), "token", "")}
}

func putGroup(t *testing.T, api *API, partition, group string) {
	t.Helper()
	file, err := ParseFile([]byte(validGroupYAML))
	if err != nil {
		t.Fatal(err)
	}
	file.Groups[0].Partition = partition
	if err := api.Store.Put(context.Background(), partition, group, file, false); err != nil {
		t.Fatal(err)
	}
}

func TestAPIHealthAndCollection(t *testing.T) {
	api := newMemoryAPI(t)
	handler := api.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics = %d", rec.Code)
	}

	putGroup(t, api, "default", "shard-health")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shard-health") {
		t.Fatalf("collection = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("collection POST = %d", rec.Code)
	}
}

func TestAPIListStoreErrorAndReadFilter(t *testing.T) {
	files := newErrFileStore()
	files.listDirErr = errors.New("boom")
	api := &API{Store: NewStore(files, "token", "")}
	rec := httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("list error = %d", rec.Code)
	}

	// Non-ErrNotFound read errors surface as 500.
	files = newErrFileStore()
	api = &API{Store: NewStore(files, "token", ""), Authorizer: modifyOnlyAuthorizer{allow: true}}
	putGroup(t, api, "default", "shard-health")
	files.readErr = errors.New("boom")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules/default/shard-health", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("get error = %d", rec.Code)
	}

	// A read authorizer that denies hides groups from the collection.
	files = newErrFileStore()
	api = &API{Store: NewStore(files, "token", ""), Authorizer: ScopedRulesAuthorizer{}}
	putGroup(t, api, "default", "shard-health")
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "shard-health") {
		t.Fatalf("filtered collection = %d %s", rec.Code, rec.Body.String())
	}

	// An authorizer without CanRead keeps pre-authorization behavior.
	api = &API{Store: NewStore(files, "token", ""), Authorizer: modifyOnlyAuthorizer{allow: true}}
	rec = httptest.NewRecorder()
	api.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "shard-health") {
		t.Fatalf("unfiltered collection = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAPIHandleGroupPaths(t *testing.T) {
	api := newMemoryAPI(t)
	handler := api.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules/onlyone", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad path = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/v1/rules/a/b", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules/a/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing group = %d", rec.Code)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestAPIHandleGroupPutBranches(t *testing.T) {
	api := newMemoryAPI(t)
	handler := api.Handler()

	// Unauthorized write.
	api.Authorizer = ScopedRulesAuthorizer{}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", strings.NewReader(validGroupYAML)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized PUT = %d", rec.Code)
	}
	api.Authorizer = nil

	// Body read failure.
	req := httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", io.NopCloser(errReader{}))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("read error = %d", rec.Code)
	}

	// Invalid rule document.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", strings.NewReader("not: rules")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid body = %d", rec.Code)
	}

	// Store conflict maps to 409.
	files := newErrFileStore()
	api = &API{Store: NewStore(files, "token", "")}
	handler = api.Handler()
	files.upsertErr = store.ErrConflict
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", strings.NewReader(validGroupYAML)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict = %d", rec.Code)
	}
}

func TestAPIHandleGroupDelete(t *testing.T) {
	api := newMemoryAPI(t)
	putGroup(t, api, "a", "g")
	handler := api.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/rules/a/never", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/rules/a/g", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d", rec.Code)
	}

	api.Authorizer = ScopedRulesAuthorizer{}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/rules/a/g", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized delete = %d", rec.Code)
	}
}

func TestAPIEvaluateBranches(t *testing.T) {
	api := newMemoryAPI(t)
	putGroup(t, api, "a", "shard-health")
	api.Evaluator = &Evaluator{
		Querier: &fakeQuerier{data: vector(sample(map[string]string{"job": "api"}, "1"))},
		Writer:  &fakeWriter{},
	}
	handler := api.Handler()

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/rules/evaluate", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("evaluate GET = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/evaluate", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("evaluate missing params = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/evaluate?partition=a&group=missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("evaluate missing group = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/evaluate?partition=a&group=shard-health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("evaluate = %d %s", rec.Code, rec.Body.String())
	}

	api.Authorizer = ScopedRulesAuthorizer{}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/evaluate?partition=a&group=shard-health", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evaluate unauthorized = %d", rec.Code)
	}
}

func TestAPIBackfillBranches(t *testing.T) {
	api := newMemoryAPI(t)
	putGroup(t, api, "default", "shard-health")
	api.Evaluator = &Evaluator{
		Querier: &fakeQuerier{data: vector(sample(map[string]string{"job": "api"}, "1"))},
		Writer:  &fakeWriter{},
	}
	handler := api.Handler()
	from := time.Unix(1780000000, 0).UTC()
	to := from.Add(time.Minute)
	base := "/v1/rules/backfill?partition=default&group=shard-health"
	fromStr := from.Format(time.RFC3339)
	toStr := to.Format(time.RFC3339)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base, nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("backfill GET = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/backfill", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill missing params = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from=bad&to="+toStr, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill bad from = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to=bad", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill bad to = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+toStr+"&to="+fromStr, nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill reversed = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/rules/backfill?partition=default&group=missing&from="+fromStr+"&to="+toStr, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("backfill missing group = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to="+toStr+"&step=soon", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill bad step = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to="+toStr+"&step=1s", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("backfill short step = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to="+from.Add(60000*time.Second).Format(time.RFC3339)+"&step=5s", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("backfill too many ticks = %d", rec.Code)
	}

	api.Authorizer = ScopedRulesAuthorizer{}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to="+toStr, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("backfill unauthorized = %d", rec.Code)
	}
	api.Authorizer = nil

	// A cancelled context stops replay after the first tick.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, base+"&from="+fromStr+"&to="+toStr+"&step=5s", nil).WithContext(ctx)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("backfill cancelled = %d %s", rec.Code, rec.Body.String())
	}
}

func TestAPIQuotaBranches(t *testing.T) {
	files := newErrFileStore()
	api := &API{Store: NewStore(files, "token", "")}
	handler := api.Handler()

	bodyWithRules := func(n int) string {
		var b strings.Builder
		b.WriteString("version: 1\ngroups:\n  - name: g\n    rules:\n")
		for i := 0; i < n; i++ {
			b.WriteString("      - record: r")
			b.WriteByte(byte('a' + i))
			b.WriteString("\n        expr: up\n")
		}
		return b.String()
	}

	// Per-group limit.
	api.Limits = staticLimits{quota: policy.RulesQuota{MaxRulesPerGroup: 1}}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", strings.NewReader(bodyWithRules(2))))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("per-group quota = %d", rec.Code)
	}

	// Zero quota disables enforcement.
	api.Limits = staticLimits{quota: policy.RulesQuota{}}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/g", strings.NewReader(bodyWithRules(2))))
	if rec.Code != http.StatusOK {
		t.Fatalf("zero quota = %d %s", rec.Code, rec.Body.String())
	}

	// Group limit when another group already exists.
	api.Limits = staticLimits{quota: policy.RulesQuota{MaxGroups: 1}}
	putGroup(t, api, "a", "existing")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/new", strings.NewReader(bodyWithRules(1))))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("group quota = %d", rec.Code)
	}

	// Rule limit across the partition.
	api.Limits = staticLimits{quota: policy.RulesQuota{MaxRules: 1}}
	putGroup(t, api, "a", "existing")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/new", strings.NewReader(bodyWithRules(1))))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("rule quota = %d", rec.Code)
	}

	// Store count errors surface.
	files.listDirErr = errors.New("boom")
	api.Limits = staticLimits{quota: policy.RulesQuota{MaxRules: 5}}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/v1/rules/a/new", strings.NewReader(bodyWithRules(1))))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("count error = %d", rec.Code)
	}
}

func TestParseGroupPath(t *testing.T) {
	if _, _, ok := parseGroupPath("/v1/rules/one"); ok {
		t.Fatal("one segment accepted")
	}
	if _, _, ok := parseGroupPath("/v1/rules/a/b/c"); ok {
		t.Fatal("three segments accepted")
	}
	if _, _, ok := parseGroupPath("/v1/rules//b"); ok {
		t.Fatal("blank partition accepted")
	}
	partition, group, ok := parseGroupPath("/v1/rules/a/b")
	if !ok || partition != "a" || group != "b" {
		t.Fatalf("parse = %q %q %v", partition, group, ok)
	}
}

func TestWriteStoreErrorKinds(t *testing.T) {
	rec := httptest.NewRecorder()
	writeStoreError(rec, store.ErrConflict)
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	writeStoreError(rec, errors.New("generic"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("generic = %d", rec.Code)
	}
}

// ---- evaluator coverage ----

func TestEvaluatorRetriesPartialResponses(t *testing.T) {
	querier := &sequenceQuerier{steps: []struct {
		data    map[string]any
		partial bool
		err     error
	}{
		{data: vector(sample(map[string]string{"job": "api"}, "1")), partial: true},
		{data: vector(sample(map[string]string{"job": "api"}, "2"))},
	}}
	writer := &fakeWriter{}
	evaluator := &Evaluator{Querier: querier, Writer: writer, PartialRetries: 1, RetryDelay: time.Millisecond}
	result := evaluator.EvaluateRuleAt(context.Background(), testGroup(Rule{Record: "r", Expr: "up"}), Rule{Record: "r", Expr: "up"}, time.Now())
	if result.Error != "" || result.Partial || querier.calls != 2 {
		t.Fatalf("result = %#v calls = %d", result, querier.calls)
	}
}

func TestEvaluatorDefaultRetrySettings(t *testing.T) {
	querier := &sequenceQuerier{steps: []struct {
		data    map[string]any
		partial bool
		err     error
	}{
		{data: vector(sample(map[string]string{"job": "api"}, "1")), partial: true},
		{data: vector(sample(map[string]string{"job": "api"}, "2"))},
	}}
	writer := &fakeWriter{}
	evaluator := &Evaluator{Querier: querier, Writer: writer, RetryDelay: time.Millisecond}
	group := testGroup(Rule{Record: "r", Expr: "up"})
	result := evaluator.EvaluateGroup(context.Background(), group)
	if result[0].Error != "" || querier.calls != 2 {
		t.Fatalf("result = %#v calls = %d", result[0], querier.calls)
	}
}

func TestEvaluatorRetryContextCancelled(t *testing.T) {
	querier := &sequenceQuerier{steps: []struct {
		data    map[string]any
		partial bool
		err     error
	}{
		{data: vector(sample(map[string]string{"job": "api"}, "1")), partial: true},
	}}
	evaluator := &Evaluator{Querier: querier, Writer: &fakeWriter{}, PartialRetries: 3, RetryDelay: time.Hour, Timeout: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := evaluator.EvaluateRuleAt(ctx, testGroup(Rule{Record: "r", Expr: "up"}), Rule{Record: "r", Expr: "up"}, time.Now())
	if result.Error == "" || querier.calls != 1 {
		t.Fatalf("result = %#v calls = %d", result, querier.calls)
	}
}

func TestEvaluatorMalformedSamples(t *testing.T) {
	cases := map[string]map[string]any{
		"short value":   {"result": []any{map[string]any{"metric": map[string]any{}, "value": []any{float64(1)}}}},
		"bad timestamp": {"result": []any{map[string]any{"metric": map[string]any{}, "value": []any{"soon", "1"}}}},
		"bad sample":    {"result": []any{map[string]any{"metric": map[string]any{}, "value": []any{float64(1), "nan?"}}}},
		"bool sample":   {"result": []any{map[string]any{"metric": map[string]any{}, "value": []any{float64(1), true}}}},
		"non-map item":  {"result": []any{"skip", map[string]any{"metric": map[string]any{}, "value": []any{float64(1), "2"}}}},
	}
	for name, data := range cases {
		writer := &fakeWriter{}
		evaluator := &Evaluator{Querier: &fakeQuerier{data: data}, Writer: writer}
		result := evaluator.EvaluateRuleAt(context.Background(), testGroup(Rule{Record: "r", Expr: "up"}), Rule{Record: "r", Expr: "up"}, time.Now())
		if name == "non-map item" {
			if result.Error != "" || result.Samples != 1 {
				t.Fatalf("%s: result = %#v", name, result)
			}
			continue
		}
		if result.Error == "" {
			t.Fatalf("%s: expected an error, got %#v", name, result)
		}
	}
}

func TestEvaluatorWriteErrorAndServiceLabel(t *testing.T) {
	data := vector(sample(map[string]string{"service": "checkout", "__name__": "up", "job": "api"}, "1"))
	evaluator := &Evaluator{Querier: &fakeQuerier{data: data}, Writer: &fakeWriter{}}
	group := testGroup(Rule{Record: "r", Expr: "up"})
	result := evaluator.EvaluateRuleAt(context.Background(), group, Rule{Record: "r", Expr: "up"}, time.Now())
	if result.Error != "" || result.Samples != 1 {
		t.Fatalf("result = %#v", result)
	}

	writer := &fakeWriter{}
	evaluator = &Evaluator{Querier: &fakeQuerier{data: data}, Writer: writer}
	evaluator.EvaluateRuleAt(context.Background(), group, Rule{Record: "r", Expr: "up"}, time.Now())
	if writer.records[0].Service != "checkout" {
		t.Fatalf("service = %q", writer.records[0].Service)
	}
	if _, ok := writer.records[0].Attributes["__name__"]; ok {
		t.Fatal("__name__ should not be copied")
	}

	sentinel := errors.New("write failed")
	failing := &Evaluator{Querier: &fakeQuerier{data: data}, Writer: errorWriter{err: sentinel}}
	result = failing.EvaluateRuleAt(context.Background(), group, Rule{Record: "r", Expr: "up"}, time.Now())
	if result.Error == "" {
		t.Fatal("expected write error")
	}
}

func TestEvaluatorNowAndDelay(t *testing.T) {
	now := time.Unix(1780000000, 0).UTC()
	evaluator := &Evaluator{Querier: &fakeQuerier{data: vector()}, Writer: &fakeWriter{}, Now: func() time.Time { return now }}
	results := evaluator.EvaluateGroup(context.Background(), Group{
		Name:            "g",
		EvaluationDelay: Duration(10 * time.Second),
		Rules:           []Rule{{Record: "r", Expr: "up"}},
	})
	if len(results) != 1 || results[0].Error != "" || results[0].Samples != 0 {
		t.Fatalf("results = %#v", results)
	}
	// Nil Now uses the wall clock.
	(&Evaluator{}).now()
}

// ---- querier coverage ----

func TestNewHTTPQuerierDefaults(t *testing.T) {
	q := NewHTTPQuerier("  http://query:8080/  ", " token ", nil)
	if q.BaseURL != "http://query:8080" || q.Token != "token" || q.Client == nil {
		t.Fatalf("querier = %#v", q)
	}
}

func newQueryServer(t *testing.T, status int, body string, partial bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if partial {
			w.Header().Set("X-Doctor-Partial", "1")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func TestHTTPQuerierPromRange(t *testing.T) {
	server := newQueryServer(t, http.StatusOK, `{"status":"success","data":{"resultType":"matrix","result":[]}}`, true)
	defer server.Close()
	q := NewHTTPQuerier(server.URL, "token", nil)
	start := time.Unix(1780000000, 0)
	data, partial, err := q.PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second)
	if err != nil || !partial || data == nil {
		t.Fatalf("data = %#v partial=%v err=%v", data, partial, err)
	}

	if _, _, err := q.PromRange(context.Background(), "up", start, start, time.Second); err == nil {
		t.Fatal("expected range order error")
	}
	if _, _, err := (&HTTPQuerier{}).PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second); err == nil {
		t.Fatal("expected unconfigured error")
	}

	errorServer := newQueryServer(t, http.StatusBadGateway, "upstream down", true)
	defer errorServer.Close()
	if _, partial, err := NewHTTPQuerier(errorServer.URL, "", nil).PromRange(context.Background(), "up", start, start.Add(time.Minute), 0); err == nil || !partial {
		t.Fatalf("http error partial=%v err=%v", partial, err)
	}

	badJSON := newQueryServer(t, http.StatusOK, "not-json", false)
	defer badJSON.Close()
	if _, _, err := NewHTTPQuerier(badJSON.URL, "", nil).PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second); err == nil {
		t.Fatal("expected decode error")
	}

	failed := newQueryServer(t, http.StatusOK, `{"status":"error","error":"bad"}`, false)
	defer failed.Close()
	if _, _, err := NewHTTPQuerier(failed.URL, "", nil).PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second); err == nil {
		t.Fatal("expected status error")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestHTTPQuerierTransportAndRequestErrors(t *testing.T) {
	start := time.Unix(1780000000, 0)
	failing := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}
	q := NewHTTPQuerier("http://query", "", failing)
	if _, _, err := q.PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second); err == nil {
		t.Fatal("expected range transport error")
	}
	if _, _, err := q.PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected instant transport error")
	}

	invalid := NewHTTPQuerier("http://bad host", "", nil)
	if _, _, err := invalid.PromRange(context.Background(), "up", start, start.Add(time.Minute), time.Second); err == nil {
		t.Fatal("expected range request build error")
	}
	if _, _, err := invalid.PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected instant request build error")
	}
}

func TestHTTPQuerierPromInstantBranches(t *testing.T) {
	start := time.Unix(1780000000, 0)
	if _, _, err := (&HTTPQuerier{}).PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected unconfigured error")
	}
	server := newQueryServer(t, http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[]}}`, true)
	defer server.Close()
	data, partial, err := NewHTTPQuerier(server.URL, "token", nil).PromInstant(context.Background(), "up", start)
	if err != nil || !partial || data == nil {
		t.Fatalf("data = %#v partial=%v err=%v", data, partial, err)
	}
	errorServer := newQueryServer(t, http.StatusInternalServerError, "boom", false)
	defer errorServer.Close()
	if _, _, err := NewHTTPQuerier(errorServer.URL, "", nil).PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected HTTP error")
	}
	badJSON := newQueryServer(t, http.StatusOK, "not-json", false)
	defer badJSON.Close()
	if _, _, err := NewHTTPQuerier(badJSON.URL, "", nil).PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected decode error")
	}
	failed := newQueryServer(t, http.StatusOK, `{"status":"error","error":"bad"}`, false)
	defer failed.Close()
	if _, _, err := NewHTTPQuerier(failed.URL, "", nil).PromInstant(context.Background(), "up", start); err == nil {
		t.Fatal("expected status error")
	}
}

// ---- writer coverage ----

func TestLogEngineWriter(t *testing.T) {
	if prefix := NewLogEngineWriter(nil).Prefix; prefix != "rules" {
		t.Fatalf("prefix = %q", prefix)
	}
	if err := NewLogEngineWriter(nil).WriteMetrics(context.Background(), []segment.MetricPointRecord{{}}); err == nil {
		t.Fatal("expected nil-client error")
	}
	writer := &LogEngineWriter{Client: nil}
	if err := writer.WriteMetrics(context.Background(), nil); err == nil {
		t.Fatal("expected nil-client error even for empty input")
	}
	empty := &LogEngineWriter{}
	if err := empty.WriteMetrics(context.Background(), nil); err == nil {
		t.Fatal("expected nil-client error")
	}
}

func TestRulerChunkIDDeterministic(t *testing.T) {
	records := []segment.MetricPointRecord{{MetricName: "up", Value: 1}}
	first, err := rulerChunkID("rules", records)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := rulerChunkID("rules", records)
	if first != second || !strings.HasPrefix(first, "rules-") {
		t.Fatalf("chunk ids = %q %q", first, second)
	}
	other, _ := rulerChunkID("backfill", records)
	if other == first {
		t.Fatal("prefix should affect the chunk id")
	}
}

// ---- token auth coverage ----

func TestLoadRulesTokenFileBranches(t *testing.T) {
	dir := t.TempDir()
	if _, err := LoadRulesTokenFile(dir + "/missing.yaml"); err == nil {
		t.Fatal("expected read error")
	}
	badYAML := dir + "/bad.yaml"
	if err := os.WriteFile(badYAML, []byte("tokens: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRulesTokenFile(badYAML); err == nil {
		t.Fatal("expected parse error")
	}
	empty := dir + "/empty.yaml"
	if err := os.WriteFile(empty, []byte("tokens: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRulesTokenFile(empty); err == nil {
		t.Fatal("expected no-tokens error")
	}
	invalidSpec := dir + "/invalid.yaml"
	if err := os.WriteFile(invalidSpec, []byte("tokens:\n  - id: x\n    partitions: [a]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRulesTokenFile(invalidSpec); err == nil {
		t.Fatal("expected spec error")
	}

	good := dir + "/good.yaml"
	content := `version: 1
tokens:
  - id: admin
    token: admin-token
    partitions: [a]
    role: admin
  - id: writer
    sha256: ` + strings.Repeat("ab", 32) + `
    partitions: [a, a]
    role: maintainer
  - id: reader
    token: reader-token
    partitions: [a]
    role: viewer
`
	if err := os.WriteFile(good, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	verifier, err := LoadRulesTokenFile(good)
	if err != nil {
		t.Fatalf("LoadRulesTokenFile: %v", err)
	}
	if verifier.Count() != 3 {
		t.Fatalf("count = %d", verifier.Count())
	}
	identity, err := verifier.Verify(context.Background(), "admin-token")
	if err != nil || !identity.HasGroup(RulesAdminGroup) {
		t.Fatalf("admin identity = %#v err=%v", identity, err)
	}
	reader, err := verifier.Verify(context.Background(), "reader-token")
	if err != nil || !reader.HasGroup(RulesReadGroupPrefix+"a") {
		t.Fatalf("reader identity = %#v err=%v", reader, err)
	}
}

func TestScopedRulesVerifierAddSpecErrors(t *testing.T) {
	verifier := NewScopedRulesVerifier()
	cases := []RulesTokenSpec{
		{Partitions: []string{"a"}, Token: "t"},
		{ID: "x", Token: "t"},
		{ID: "x", Partitions: []string{"a"}, Role: "nope", Token: "t"},
		{ID: "x", Partitions: []string{"a"}},
		{ID: "x", Partitions: []string{"a"}, SHA256: "short"},
	}
	for i, spec := range cases {
		if err := verifier.AddSpec(spec); err == nil {
			t.Fatalf("case %d: expected error", i)
		}
	}
	if err := verifier.AddSpec(RulesTokenSpec{ID: "x", Partitions: []string{"a"}, Token: "t", Role: "maintainer"}); err != nil {
		t.Fatalf("valid spec: %v", err)
	}
	if err := verifier.AddSpec(RulesTokenSpec{ID: "y", Partitions: []string{"a"}, Token: "t", Role: "admin"}); err != nil {
		t.Fatalf("admin spec: %v", err)
	}
	if err := verifier.AddSpec(RulesTokenSpec{ID: "z", Partitions: []string{"a"}, Token: "t", Role: "viewer"}); err != nil {
		t.Fatalf("viewer spec: %v", err)
	}

	verifier.AddToken("  ", authz.Identity{Subject: "ignored"})
	verifier.AddToken(" legacy ", authz.Identity{Subject: "legacy"})
	if _, err := verifier.Verify(context.Background(), "legacy"); err != nil {
		t.Fatalf("legacy token: %v", err)
	}
	if _, err := verifier.Verify(context.Background(), "  "); err == nil {
		t.Fatal("expected empty token error")
	}
	if _, err := verifier.Verify(context.Background(), "unknown"); err == nil {
		t.Fatal("expected unknown token error")
	}
	var nilVerifier *ScopedRulesVerifier
	if got := nilVerifier.Count(); got != 0 {
		t.Fatalf("nil count = %d", got)
	}
}

func TestScopedRulesAuthorizerBranches(t *testing.T) {
	authorizer := ScopedRulesAuthorizer{}
	if authorizer.CanModify(context.Background(), "a", "") {
		t.Fatal("anonymous can modify")
	}
	if authorizer.CanRead(context.Background(), "a") {
		t.Fatal("anonymous can read")
	}

	admin := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "a", Groups: []string{RulesAdminGroup}})
	if !authorizer.CanModify(admin, "x", "") || !authorizer.CanRead(admin, "x") {
		t.Fatal("admin denied")
	}

	writer := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "w", Groups: []string{RulesWriteGroupPrefix + "a"}})
	if !authorizer.CanModify(writer, "a", "") || !authorizer.CanRead(writer, "a") {
		t.Fatal("writer denied")
	}
	if authorizer.CanModify(writer, "b", "") {
		t.Fatal("writer allowed on another partition")
	}
	wildcard := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "w", Groups: []string{RulesWriteGroupPrefix + "*"}})
	if !authorizer.CanModify(wildcard, "b", "") || !authorizer.CanRead(wildcard, "b") {
		t.Fatal("wildcard writer denied")
	}
	reader := authz.ContextWithIdentity(context.Background(), authz.Identity{Subject: "r", Groups: []string{RulesReadGroupPrefix + "*"}})
	if !authorizer.CanRead(reader, "b") {
		t.Fatal("wildcard reader denied")
	}
	if authorizer.CanModify(reader, "b", "") {
		t.Fatal("reader allowed to modify")
	}
}

func TestNormalizePartitionsAndHash(t *testing.T) {
	got := normalizePartitions([]string{" a ", "", "a", "b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("partitions = %#v", got)
	}
	if _, err := normalizeRulesSHA256("not-hex"); err == nil {
		t.Fatal("expected invalid sha error")
	}
	hash, err := normalizeRulesSHA256("sha256:" + strings.Repeat("AB", 32))
	if err != nil || hash != strings.Repeat("ab", 32) {
		t.Fatalf("hash = %q err=%v", hash, err)
	}
}

// ---- rule.go coverage ----

func TestDurationJSON(t *testing.T) {
	cases := map[string]time.Duration{
		`"10s"`: 10 * time.Second,
		`15`:    15 * time.Second,
	}
	for input, want := range cases {
		var d Duration
		if err := json.Unmarshal([]byte(input), &d); err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if time.Duration(d) != want {
			t.Fatalf("%s = %v, want %v", input, time.Duration(d), want)
		}
	}
	for _, input := range []string{`"soon"`, `true`} {
		var d Duration
		if err := json.Unmarshal([]byte(input), &d); err == nil {
			t.Fatalf("%s: expected error", input)
		}
	}
	data, err := json.Marshal(Duration(5 * time.Second))
	if err != nil || string(data) != `"5s"` {
		t.Fatalf("marshal = %s err=%v", data, err)
	}
}

func TestRuleValidateBranches(t *testing.T) {
	cases := map[string]string{
		"blank group": "version: 1\ngroups:\n  - name: ' '\n    rules:\n      - record: good\n        expr: up\n",
		"duplicate":   "version: 1\ngroups:\n  - name: g\n    rules:\n      - record: good\n        expr: up\n  - name: g\n    rules:\n      - record: good\n        expr: up\n",
	}
	for name, data := range cases {
		if _, err := ParseFile([]byte(data)); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}
	if (Group{Interval: 0}).IntervalOrDefault() != time.Minute {
		t.Fatal("default interval")
	}
	if (Group{}).EvaluationDelayOrDefault() != 0 {
		t.Fatal("default delay")
	}
	if !MergeMax.Valid() || MergeStrategy("nope").Valid() {
		t.Fatal("merge validity")
	}
}

// ---- store coverage ----

func TestStoreErrorBranches(t *testing.T) {
	files := newErrFileStore()
	s := NewStore(files, "token", "")

	files.readErr = errors.New("boom")
	if _, err := s.Get(context.Background(), "a", "g"); err == nil {
		t.Fatal("expected get error")
	}
	files.readErr = nil

	// Invalid stored YAML surfaces a parse error.
	if _, err := files.UpsertPaths(context.Background(), "token", []store.PathWrite{{
		LogicalPath: "/doctor/v1/rules/a/g.yaml",
		Content:     []byte("not: rules"),
	}}, store.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(context.Background(), "a", "g"); err == nil {
		t.Fatal("expected parse error")
	}

	// List root missing returns nil.
	files = newErrFileStore()
	files.listDirErr = os.ErrNotExist
	s = NewStore(files, "token", "")
	if refs, err := s.List(context.Background()); err != nil || refs != nil {
		t.Fatalf("missing root list = %v %v", refs, err)
	}
	// Generic list error propagates.
	files.listDirErr = errors.New("boom")
	if _, err := s.List(context.Background()); err == nil {
		t.Fatal("expected list error")
	}
	if _, _, err := s.Count(context.Background(), "a"); err == nil {
		t.Fatal("expected count error")
	}

	// Missing partition counts as zero.
	files.listDirErr = os.ErrNotExist
	if groups, rules, err := s.Count(context.Background(), "a"); err != nil || groups != 0 || rules != 0 {
		t.Fatalf("missing count = %d %d %v", groups, rules, err)
	}

	// Non-ErrNotFound CountGroup error propagates.
	files = newErrFileStore()
	files.readErr = errors.New("boom")
	s = NewStore(files, "token", "")
	if _, err := s.CountGroup(context.Background(), "a", "g"); err == nil {
		t.Fatal("expected count-group error")
	}
	if got := countRules(nil); got != 0 {
		t.Fatalf("nil countRules = %d", got)
	}
}

func TestStoreListSkipsInvalidEntries(t *testing.T) {
	mem := NewMemoryStore()
	s := NewStore(mem, "token", "")
	ctx := context.Background()
	// A file at the root (non-directory) is skipped.
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/doctor/v1/rules/root.yaml", Content: []byte("version: 1\n")}}, store.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	// A directory entry that is invalid YAML is skipped.
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/doctor/v1/rules/a/bad.yaml", Content: []byte("not: rules")}}, store.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	// A valid group is listed.
	putGroup(t, &API{Store: s}, "a", "good")
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/doctor/v1/rules/a/notes.txt", Content: []byte("x")}}, store.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	refs, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 || refs[0].Group != "good" {
		t.Fatalf("refs = %#v", refs)
	}
}

func TestStoreDeleteAndVersionBranches(t *testing.T) {
	files := newErrFileStore()
	s := NewStore(files, "token", "")
	if err := s.Delete(context.Background(), "a", "g"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing = %v", err)
	}
	putGroup(t, &API{Store: s}, "a", "g")
	if err := s.Delete(context.Background(), "a", "g"); err != nil {
		t.Fatalf("delete: %v", err)
	}

	files = newErrFileStore()
	files.listVersionsErr = errors.New("boom")
	s = NewStore(files, "token", "")
	if got := s.latestVersion(context.Background(), "/x"); got != "absent" {
		t.Fatalf("version = %q", got)
	}
	files.deleteErr = errors.New("boom")
	if err := s.Delete(context.Background(), "a", "g"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete with version error = %v", err)
	}
}

func TestMemoryStorePreconditions(t *testing.T) {
	mem := NewMemoryStore()
	ctx := context.Background()
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/a", Content: []byte("1"), ExpectedVersionID: ""}}, store.MutationContext{}); err != nil {
		t.Fatalf("empty precondition: %v", err)
	}
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/a", Content: []byte("2"), ExpectedVersionID: "absent"}}, store.MutationContext{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("absent conflict = %v", err)
	}
	if _, err := mem.UpsertPaths(ctx, "", []store.PathWrite{{LogicalPath: "/a", Content: []byte("2"), ExpectedVersionID: "wrong"}}, store.MutationContext{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("version conflict = %v", err)
	}
	if _, err := mem.DeletePaths(ctx, "", []store.PathDelete{{LogicalPath: "/a", ExpectedVersionID: "wrong"}}, store.MutationContext{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete conflict = %v", err)
	}
	if _, err := mem.DeletePaths(ctx, "", []store.PathDelete{{LogicalPath: "/a", ExpectedVersionID: ""}}, store.MutationContext{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := mem.DeletePaths(ctx, "", []store.PathDelete{{LogicalPath: "/never", ExpectedVersionID: "ver-1"}}, store.MutationContext{}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete version conflict = %v", err)
	}
}

// ---- lease coverage ----

type fakeLeaseStore struct {
	mu         sync.Mutex
	data       []byte
	version    string
	readErr    error
	createErr  error
	replaceErr error
	readFn     func(call int) ([]byte, string, error)
	reads      int
	creates    int
	replaces   int
}

func (f *fakeLeaseStore) Read(context.Context, string) ([]byte, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readFn != nil {
		return f.readFn(f.reads)
	}
	return f.data, f.version, f.readErr
}
func (f *fakeLeaseStore) Create(context.Context, string, []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	return f.createErr
}
func (f *fakeLeaseStore) Replace(context.Context, string, []byte, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replaces++
	return f.replaceErr
}

func TestLeaseStatusAndDefaults(t *testing.T) {
	manager := NewLeaseManager(nil, "/lease", "ruler-1", 0, 0, nil)
	if manager.TTL != 30*time.Second || manager.Renew != 10*time.Second {
		t.Fatalf("ttl=%v renew=%v", manager.TTL, manager.Renew)
	}
	if manager.RulerID != "ruler-1" {
		t.Fatalf("ruler = %q", manager.RulerID)
	}
	defaulted := NewLeaseManager(nil, "/lease", "", 0, 0, nil)
	if defaulted.RulerID == "" {
		t.Fatal("expected a hostname ruler id")
	}
	manager.setLeader(true)
	if !manager.Status().Leader || manager.Status().Since == "" {
		t.Fatalf("status = %#v", manager.Status())
	}
	manager.setLeader(false)
	if manager.Status().Leader || manager.Status().Since != "" {
		t.Fatalf("status after stepdown = %#v", manager.Status())
	}
}

func TestLeaseTryAcquireBranches(t *testing.T) {
	now := time.Unix(1780000000, 0).UTC()
	newManager := func(store LeaseStore) *LeaseManager {
		manager := NewLeaseManager(store, "/lease", "ruler-1", time.Minute, time.Second, nil)
		manager.Now = func() time.Time { return now }
		return manager
	}

	// No lease creates one.
	store := &fakeLeaseStore{}
	if ok := newManager(store).TryAcquire(context.Background()); !ok || store.creates != 1 {
		t.Fatalf("create acquire = %v creates=%d", ok, store.creates)
	}

	// Read errors fail closed.
	store = &fakeLeaseStore{readErr: errors.New("boom")}
	if ok := newManager(store).TryAcquire(context.Background()); ok {
		t.Fatal("read error acquired the lease")
	}

	// Create errors fail closed.
	store = &fakeLeaseStore{createErr: errors.New("boom")}
	if ok := newManager(store).TryAcquire(context.Background()); ok {
		t.Fatal("create error acquired the lease")
	}

	// Malformed leases are refused.
	store = &fakeLeaseStore{data: []byte("not-json")}
	if ok := newManager(store).TryAcquire(context.Background()); ok {
		t.Fatal("malformed lease acquired")
	}

	// An active lease from another ruler is respected.
	active, _ := json.Marshal(Lease{RulerID: "other", ExpiresAt: now.Add(time.Minute)})
	store = &fakeLeaseStore{data: active, version: "v1"}
	if ok := newManager(store).TryAcquire(context.Background()); ok || store.replaces != 0 {
		t.Fatalf("active lease acquistion ok=%v replaces=%d", ok, store.replaces)
	}

	// An expired lease from another ruler is taken over.
	expired, _ := json.Marshal(Lease{RulerID: "other", ExpiresAt: now.Add(-time.Minute)})
	store = &fakeLeaseStore{data: expired, version: "v1"}
	if ok := newManager(store).TryAcquire(context.Background()); !ok || store.replaces != 1 {
		t.Fatalf("takeover ok=%v replaces=%d", ok, store.replaces)
	}

	// A replace error fails closed.
	store = &fakeLeaseStore{data: expired, version: "v1", replaceErr: errors.New("boom")}
	if ok := newManager(store).TryAcquire(context.Background()); ok {
		t.Fatal("replace error acquired the lease")
	}

	// Renewing our own lease succeeds.
	own, _ := json.Marshal(Lease{RulerID: "ruler-1", ExpiresAt: now.Add(-time.Minute)})
	store = &fakeLeaseStore{data: own, version: "v1"}
	if ok := newManager(store).TryAcquire(context.Background()); !ok {
		t.Fatal("own lease renewal failed")
	}
}

func TestLeaseRunAcquiresAndStops(t *testing.T) {
	store := &fakeLeaseStore{}
	manager := NewLeaseManager(store, "/lease", "ruler-1", time.Minute, time.Millisecond, nil)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go manager.Run(ctx, func(leaderCtx context.Context) {
		close(started)
		<-leaderCtx.Done()
	})
	<-started
	cancel()
	waitFor(t, func() bool {
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		return !manager.leader
	})
}

func TestLeaseRunErrorAndLostLease(t *testing.T) {
	// Acquire errors are logged and retried until cancellation.
	store := &fakeLeaseStore{readErr: errors.New("boom")}
	var logs bytes.Buffer
	manager := NewLeaseManager(store, "/lease", "ruler-1", time.Minute, time.Millisecond, log.New(&logs, "", 0))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	manager.Run(ctx, func(context.Context) {})
	if logs.Len() == 0 {
		t.Fatal("expected acquire error logs")
	}

	// After acquiring, an active lease owned by someone else steps down.
	store = &fakeLeaseStore{readFn: func(call int) ([]byte, string, error) {
		if call == 1 {
			return nil, "", nil
		}
		data, _ := json.Marshal(Lease{RulerID: "other", ExpiresAt: time.Now().Add(time.Minute)})
		return data, "v1", nil
	}}
	manager = NewLeaseManager(store, "/lease", "ruler-1", time.Minute, time.Millisecond, nil)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Run(ctx, func(leaderCtx context.Context) {
			<-leaderCtx.Done()
			cancel()
		})
	}()
	waitForChannel(t, done)

	// A renewal error keeps leadership and retries until cancellation.
	store = &fakeLeaseStore{readFn: func(call int) ([]byte, string, error) {
		if call == 1 {
			return nil, "", nil
		}
		return nil, "", errors.New("renew failed")
	}}
	manager = NewLeaseManager(store, "/lease", "ruler-1", time.Minute, time.Millisecond, log.New(io.Discard, "", 0))
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	manager.Run(ctx, func(leaderCtx context.Context) { <-leaderCtx.Done() })
	if store.reads < 2 {
		t.Fatalf("expected renewal attempts, got %d", store.reads)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition was not met")
}

func waitForChannel(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the lease loop")
	}
}

func TestLeaseLogf(t *testing.T) {
	manager := NewLeaseManager(nil, "/lease", "ruler-1", time.Minute, time.Second, nil)
	manager.logf("no logger")
	var buf bytes.Buffer
	manager.Logger = log.New(&buf, "", 0)
	manager.logf("hello %s", "world")
	if !strings.Contains(buf.String(), "hello world") {
		t.Fatalf("logs = %q", buf.String())
	}
}

func TestFileLeaseStore(t *testing.T) {
	files := NewMemoryStore()
	leaseStore := &FileLeaseStore{Files: files, Token: "token"}
	ctx := context.Background()
	path := "/doctor/v1/rules/.lease/leader.json"

	if data, version, err := leaseStore.Read(ctx, path); err != nil || data != nil || version != "" {
		t.Fatalf("missing read = %#v %q %v", data, version, err)
	}
	content := []byte(`{"ruler_id":"ruler-1"}`)
	if err := leaseStore.Create(ctx, path, content); err != nil {
		t.Fatalf("create: %v", err)
	}
	// Creating again conflicts because the file exists.
	if err := leaseStore.Create(ctx, path, content); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("duplicate create = %v", err)
	}
	data, version, err := leaseStore.Read(ctx, path)
	if err != nil || string(data) != string(content) || version == "" {
		t.Fatalf("read = %q %q %v", data, version, err)
	}
	if err := leaseStore.Replace(ctx, path, []byte("update"), version); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if err := leaseStore.Replace(ctx, path, []byte("update"), "stale"); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("stale replace = %v", err)
	}

	// A ListVersions failure still returns the data without a version.
	failing := &errFileStore{inner: files, listVersionsErr: errors.New("boom")}
	failingLease := &FileLeaseStore{Files: failing, Token: "token"}
	if data, version, err := failingLease.Read(ctx, path); err != nil || data == nil || version != "" {
		t.Fatalf("version-error read = %q %q %v", data, version, err)
	}

	// Generic store errors map to lease conflicts.
	bad := &errFileStore{inner: files, upsertErr: errors.New("boom")}
	badLease := &FileLeaseStore{Files: bad, Token: "token"}
	if err := badLease.Create(ctx, path, content); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("create error = %v", err)
	}
	if err := badLease.Replace(ctx, path, content, version); !errors.Is(err, ErrLeaseConflict) {
		t.Fatalf("replace error = %v", err)
	}
}

// ---- scheduler coverage ----

type funcEvaluator struct {
	at    func(ctx context.Context, group Group, at time.Time) []EvalResult
	plain func(ctx context.Context, group Group) []EvalResult
}

func (f *funcEvaluator) EvaluateGroupAt(ctx context.Context, group Group, at time.Time) []EvalResult {
	return f.at(ctx, group, at)
}
func (f *funcEvaluator) EvaluateGroup(ctx context.Context, group Group) []EvalResult {
	if f.plain != nil {
		return f.plain(ctx, group)
	}
	return f.at(ctx, group, time.Now())
}

type plainEvaluator struct {
	calls atomic.Int64
}

func (p *plainEvaluator) EvaluateGroup(context.Context, Group) []EvalResult {
	p.calls.Add(1)
	return []EvalResult{{Error: "boom"}}
}

func TestSchedulerHeapAndHelpers(t *testing.T) {
	now := time.Unix(1780000000, 0).UTC()
	h := &groupHeap{
		{next: now.Add(time.Second)},
		{next: now},
	}
	if !h.Less(1, 0) || h.Len() != 2 {
		t.Fatal("heap ordering")
	}
	h.Swap(0, 1)
	if (*h)[0].index != 0 || (*h)[1].index != 1 {
		t.Fatal("heap swap did not update indexes")
	}
	heapLenBefore := h.Len()
	item := &scheduledGroup{next: now.Add(2 * time.Second)}
	pushHeap(h, item)
	if h.Len() != heapLenBefore+1 || item.index != heapLenBefore {
		t.Fatal("heap push")
	}
	popped := popHeap(h)
	if popped != item || item.index != -1 {
		t.Fatal("heap pop")
	}

	if got := groupInterval(GroupRef{}); got != time.Minute {
		t.Fatalf("nil interval = %v", got)
	}
	if got := groupInterval(GroupRef{File: &File{Groups: []Group{{Interval: Duration(30 * time.Second)}}}}); got != 30*time.Second {
		t.Fatalf("interval = %v", got)
	}
	if got := groupForRef(GroupRef{Partition: "p", Group: "g"}); got.Partition != "p" || got.Name != "g" {
		t.Fatalf("groupForRef = %#v", got)
	}
	if got := groupForRef(GroupRef{Partition: "p", Group: "g", File: &File{Groups: []Group{{Name: "g"}}}}); got.Partition != "p" {
		t.Fatalf("groupForRef partition = %#v", got)
	}
	if jitter("k", 0) != 0 || jitter("k", time.Nanosecond) != 0 || jitter("k", 5*time.Millisecond) != 0 {
		t.Fatal("expected zero jitter for tiny intervals")
	}
	if jitter("k", time.Hour) >= time.Hour/10 {
		t.Fatal("jitter exceeded the spread")
	}
}

func pushHeap(h *groupHeap, item *scheduledGroup) { h.Push(item) }
func popHeap(h *groupHeap) *scheduledGroup        { return h.Pop().(*scheduledGroup) }

func TestSchedulerEvaluateTickFallbackAndLogging(t *testing.T) {
	var buf bytes.Buffer
	plain := &plainEvaluator{}
	s := &Scheduler{Evaluator: plain, Logger: log.New(&buf, "", 0)}
	s.evaluateTick(context.Background(), Group{Name: "g"}, time.Now())
	if plain.calls.Load() != 1 || buf.Len() == 0 {
		t.Fatalf("calls=%d logs=%q", plain.calls.Load(), buf.String())
	}
}

func TestSchedulerAllowBudget(t *testing.T) {
	var nilScheduler *Scheduler
	if !nilScheduler.allowBudget(GroupRef{}) {
		t.Fatal("nil scheduler should allow")
	}
	if !(&Scheduler{}).allowBudget(GroupRef{}) {
		t.Fatal("no limits should allow")
	}
	limits := &mutableLimits{quota: policy.RulesQuota{MaxEvaluationCostPerSecond: 0}}
	s := &Scheduler{Limits: limits, budgets: map[string]*ruleBudget{}}
	if !s.allowBudget(GroupRef{Partition: "p"}) {
		t.Fatal("zero cost limit should allow")
	}
	limits.quota = policy.RulesQuota{MaxEvaluationCostPerSecond: 1}
	ref := GroupRef{Partition: "p", File: &File{Groups: []Group{{Rules: []Rule{{}, {}, {}, {}, {}}}}}}
	if !s.allowBudget(ref) {
		t.Fatal("first evaluation should fit")
	}
	if s.allowBudget(ref) {
		t.Fatal("second immediate evaluation should exceed the budget")
	}
	// Changing the limit updates the limiter.
	limits.quota = policy.RulesQuota{MaxEvaluationCostPerSecond: 100}
	time.Sleep(10 * time.Millisecond)
	s.allowBudget(ref)
	budget := s.budgets["p"]
	if budget.limit != 100 {
		t.Fatalf("budget limit = %d", budget.limit)
	}
	if budget.limiter.Burst() < 5 {
		t.Fatalf("burst = %d", budget.limiter.Burst())
	}
}

type mutableLimits struct{ quota policy.RulesQuota }

func (m *mutableLimits) RulesQuota(string) policy.RulesQuota { return m.quota }

func TestSchedulerRunLoadError(t *testing.T) {
	s := &Scheduler{
		Evaluator: &funcEvaluator{at: func(context.Context, Group, time.Time) []EvalResult { return nil }},
		Load:      func(context.Context) ([]GroupRef, error) { return nil, errors.New("load failed") },
		Workers:   1,
		Now:       func() time.Time { return time.Now().UTC() },
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx)
	if s.Stats().LastError != "load failed" {
		t.Fatalf("stats = %#v", s.Stats())
	}
}

func TestSchedulerRunEvaluatesAndReschedules(t *testing.T) {
	group := Group{Name: "g", Partition: "p", Interval: Duration(time.Nanosecond), Rules: []Rule{{Record: "r", Expr: "up"}}}
	refs := []GroupRef{{Partition: "p", Group: "g", File: &File{Groups: []Group{group}}}}
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var calls atomic.Int64
	evaluator := &funcEvaluator{at: func(ctx context.Context, _ Group, _ time.Time) []EvalResult {
		if calls.Add(1) == 1 {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
		}
		return nil
	}}
	s := &Scheduler{
		Evaluator:    evaluator,
		Load:         func(context.Context) ([]GroupRef, error) { return refs, nil },
		Workers:      1,
		PollInterval: time.Hour,
		Now:          func() time.Time { return time.Unix(1780000000, 0).UTC() },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("evaluation did not start")
	}
	// Let the loop observe the running group before releasing it.
	time.Sleep(5 * time.Millisecond)
	close(release)
	waitFor(t, func() bool { return s.Stats().Evaluated >= 1 })
	cancel()
	waitForChannel(t, done)
}

func TestSchedulerRunCatchUp(t *testing.T) {
	base := time.Unix(1780000000, 0).UTC()
	var nowCalls atomic.Int64
	group := Group{Name: "g", Partition: "p", Interval: Duration(5 * time.Second), Rules: []Rule{{Record: "r", Expr: "up"}}}
	refs := []GroupRef{{Partition: "p", Group: "g", File: &File{Groups: []Group{group}}}}
	var calls atomic.Int64
	doneEval := make(chan struct{})
	evaluator := &funcEvaluator{at: func(context.Context, Group, time.Time) []EvalResult {
		if calls.Add(1) >= 3 {
			select {
			case <-doneEval:
			default:
				close(doneEval)
			}
		}
		return nil
	}}
	s := &Scheduler{
		Evaluator:       evaluator,
		Load:            func(context.Context) ([]GroupRef, error) { return refs, nil },
		Workers:         1,
		PollInterval:    time.Hour,
		CatchUp:         20 * time.Second,
		MaxCatchUpTicks: 2,
		Now: func() time.Time {
			if nowCalls.Add(1) == 1 {
				return base
			}
			return base.Add(30 * time.Second)
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	select {
	case <-doneEval:
	case <-time.After(2 * time.Second):
		t.Fatal("catch-up evaluations did not run")
	}
	cancel()
	waitForChannel(t, done)
	if s.Stats().CatchUp == 0 {
		t.Fatal("expected catch-up counter to advance")
	}
}
