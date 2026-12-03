package federation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/ruler"
	doctorstore "github.com/radryc/doctor/internal/store"
)

func TestMetadataFetcher(t *testing.T) {
	ctx := context.Background()
	if fetcher := NewMetadataFetcher(nil); fetcher.MaxRetries != 2 || fetcher.Client == nil {
		t.Fatalf("defaults = %#v", fetcher)
	}
	if _, err := (&MetadataFetcher{}).Fetch(ctx, "", ""); err == nil {
		t.Fatal("empty endpoint should fail")
	}
	if _, err := (&MetadataFetcher{}).Fetch(ctx, "://bad", ""); err == nil {
		t.Fatal("bad endpoint should fail")
	}

	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/v1/aws/meta" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(TargetMeta{MetricNames: []string{"m"}})
	}))
	defer server.Close()
	meta, err := (&MetadataFetcher{}).Fetch(ctx, server.URL+"/", "token")
	if err != nil || len(meta.MetricNames) != 1 {
		t.Fatalf("meta = %#v err=%v", meta, err)
	}

	badJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("{"))
	}))
	defer badJSON.Close()
	if _, err := (&MetadataFetcher{}).Fetch(ctx, badJSON.URL, ""); err == nil {
		t.Fatal("bad JSON should fail")
	}

	clientErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	defer clientErr.Close()
	atomic.StoreInt32(&calls, 0)
	if _, err := (&MetadataFetcher{Client: clientErr.Client(), MaxRetries: 3}).Fetch(ctx, clientErr.URL, ""); err == nil {
		t.Fatal("400 should fail")
	}
	if calls != 1 {
		t.Fatalf("400 retried %d times", calls)
	}

	serverErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer serverErr.Close()
	atomic.StoreInt32(&calls, 0)
	if _, err := (&MetadataFetcher{Client: serverErr.Client(), MaxRetries: 1}).Fetch(ctx, serverErr.URL, ""); err == nil {
		t.Fatal("500 should fail")
	}
	if calls != 2 {
		t.Fatalf("500 attempts = %d", calls)
	}

	rateLimited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer rateLimited.Close()
	atomic.StoreInt32(&calls, 0)
	if _, err := (&MetadataFetcher{Client: rateLimited.Client(), MaxRetries: 0}).Fetch(ctx, rateLimited.URL, ""); err == nil {
		t.Fatal("429 should fail")
	}
	if calls != 1 {
		t.Fatalf("429 attempts = %d", calls)
	}

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	atomic.StoreInt32(&calls, 0)
	if _, err := (&MetadataFetcher{Client: &http.Client{Timeout: time.Second}, MaxRetries: 1}).Fetch(ctx, closedURL, ""); err == nil {
		t.Fatal("connection error should fail")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := (&MetadataFetcher{Client: serverErr.Client(), MaxRetries: 2}).Fetch(cancelled, serverErr.URL, ""); err == nil {
		t.Fatal("cancelled context should fail")
	}
}

func TestMetadataCache(t *testing.T) {
	ctx := context.Background()
	files := ruler.NewMemoryStore()
	path := "/root/default/controller/metadata.json"

	cache, err := LoadMetadataCache(ctx, nil, path)
	if err != nil || cache == nil {
		t.Fatalf("nil files = %#v %v", cache, err)
	}
	cache, err = LoadMetadataCache(ctx, files, "")
	if err != nil || cache == nil {
		t.Fatalf("empty path = %#v %v", cache, err)
	}
	cache, err = LoadMetadataCache(ctx, files, path)
	if err != nil || len(cache.Snapshot()) != 0 {
		t.Fatalf("missing file = %#v %v", cache, err)
	}

	doc, _ := json.Marshal(metadataCacheDocument{Entries: map[string]MetadataCacheEntry{
		"aws-a": {Meta: TargetMeta{MetricNames: []string{"m"}}, FetchedAt: time.Now()},
	}})
	if _, err := files.UpsertPaths(ctx, "", []doctorstore.PathWrite{{
		LogicalPath: path, Content: doc, ExpectedVersionID: "",
	}}, doctorstore.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	cache, err = LoadMetadataCache(ctx, files, path)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := cache.Get("aws-a"); !ok || len(entry.Meta.MetricNames) != 1 {
		t.Fatalf("entry = %#v %v", entry, ok)
	}
	if _, ok := cache.Get("missing"); ok {
		t.Fatal("missing entry found")
	}
	cache.Put("aws-b", MetadataCacheEntry{FetchedAt: time.Now()})
	if !cache.Dirty() || len(cache.Snapshot()) != 2 {
		t.Fatal("put did not mark dirty")
	}
	cache.MarkSaved()
	if cache.Dirty() {
		t.Fatal("mark saved did not clear dirty")
	}

	corruptFiles := ruler.NewMemoryStore()
	if _, err := corruptFiles.UpsertPaths(ctx, "", []doctorstore.PathWrite{{
		LogicalPath: path, Content: []byte("{"), ExpectedVersionID: "",
	}}, doctorstore.MutationContext{}); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMetadataCache(ctx, corruptFiles, path); err == nil {
		t.Fatal("corrupt cache should fail")
	}

	var nilCache *MetadataCache
	if _, ok := nilCache.Get("x"); ok {
		t.Fatal("nil cache get")
	}
	nilCache.Put("x", MetadataCacheEntry{})
	if nilCache.Snapshot() != nil || nilCache.Dirty() {
		t.Fatal("nil cache state")
	}
	nilCache.MarkSaved()

	if base := metadataTTL(0, "name"); base <= 0 {
		t.Fatalf("default ttl = %s", base)
	}
	if jitter := metadataTTL(time.Hour, "name"); jitter < time.Hour || jitter > time.Hour+6*time.Minute {
		t.Fatalf("jittered ttl = %s", jitter)
	}
	if tiny := metadataTTL(time.Nanosecond, "name"); tiny != time.Nanosecond {
		t.Fatalf("tiny ttl = %s", tiny)
	}
}

type tierAMetadataSource struct {
	calls int32
	err   error
}

func (s *tierAMetadataSource) Fetch(_ context.Context, endpoint, token string) (TargetMeta, error) {
	atomic.AddInt32(&s.calls, 1)
	if s.err != nil {
		return TargetMeta{}, s.err
	}
	if strings.Contains(endpoint, "fail") {
		return TargetMeta{}, errors.New("fetch failed")
	}
	return TargetMeta{MetricNames: []string{endpoint}}, nil
}

func TestControllerRefreshMetadata(t *testing.T) {
	ctx := context.Background()
	source := &tierAMetadataSource{}
	controller := &Controller{
		Config: ControllerConfig{
			MetadataConcurrency: 2,
			MetadataTTL:         time.Hour,
			MetadataTimeout:     time.Second,
		},
		Metadata: source,
	}
	pushers := []PusherInfo{
		{Name: "aws-a", Provider: "aws", Account: "1", Region: "us-east-1", Endpoint: "http://a", Version: "v1"},
		{Name: "blank", Provider: "aws", Account: "1", Region: "us-east-1"},
		{Name: "gcp", Provider: "gcp", Account: "1", Region: "us-east-1", Endpoint: "http://gcp"},
		{Name: "fail", Provider: "aws", Account: "1", Region: "us-east-1", Endpoint: "fail", Version: "v1"},
	}
	meta, warnings := controller.refreshMetadata(ctx, pushers, map[string]string{"aws-a": "token"})
	if len(meta) != 1 || meta["aws-a"].MetricNames[0] != "http://a" {
		t.Fatalf("meta = %#v", meta)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "fetch failed") {
		t.Fatalf("warnings = %#v", warnings)
	}
	if source.calls != 2 {
		t.Fatalf("calls = %d", source.calls)
	}
	if controller.MetadataCache == nil || !controller.MetadataCache.Dirty() {
		t.Fatal("cache should be dirty after refresh")
	}

	// Fresh cache entries with matching versions are skipped.
	source.calls = 0
	controller.MetadataCache.Put("aws-a", MetadataCacheEntry{
		Meta:          TargetMeta{MetricNames: []string{"cached"}},
		FetchedAt:     time.Now().UTC(),
		PusherVersion: "v1",
	})
	meta, warnings = controller.refreshMetadata(ctx, []PusherInfo{pushers[0]}, nil)
	if source.calls != 0 || len(warnings) != 0 || meta["aws-a"].MetricNames[0] != "cached" {
		t.Fatalf("cached refresh = %#v %#v calls=%d", meta, warnings, source.calls)
	}

	// A different pusher version forces a refresh.
	source.calls = 0
	pusher := pushers[0]
	pusher.Version = "v2"
	if _, _ = controller.refreshMetadata(ctx, []PusherInfo{pusher}, nil); source.calls != 1 {
		t.Fatalf("version change calls = %d", source.calls)
	}

	// Zero concurrency falls back to a worker.
	controller.Config.MetadataConcurrency = 0
	source.calls = 0
	p := pushers[0]
	p.Name = "aws-other"
	if _, _ = controller.refreshMetadata(ctx, []PusherInfo{p}, nil); source.calls != 1 {
		t.Fatalf("default concurrency calls = %d", source.calls)
	}

	// Cache is created when nil and errors are surfaced as warnings.
	controller.MetadataCache = nil
	source.calls = 0
	source.err = errors.New("upstream down")
	meta, warnings = controller.refreshMetadata(ctx, []PusherInfo{pushers[0]}, nil)
	if controller.MetadataCache == nil || len(meta) != 0 || len(warnings) != 1 {
		t.Fatalf("error refresh = %#v %#v", meta, warnings)
	}
}

func TestControllerSaveMetadataCache(t *testing.T) {
	ctx := context.Background()
	files := ruler.NewMemoryStore()
	controller := &Controller{
		Config: ControllerConfig{
			SnapshotRoot: "/doctor/v1/federation",
			Tenant:       "default",
			MonoFSToken:  "",
			Holder:       "test",
		},
		Files: files,
	}
	if err := controller.saveMetadataCache(ctx); err != nil {
		t.Fatal(err)
	}
	if err := controller.saveMetadataCache(ctx); err != nil {
		t.Fatal(err)
	}

	controller.MetadataCache = &MetadataCache{entries: map[string]MetadataCacheEntry{}}
	controller.MetadataCache.Put("aws-a", MetadataCacheEntry{
		Meta:      TargetMeta{MetricNames: []string{"m"}},
		FetchedAt: time.Now().UTC(),
	})
	if err := controller.saveMetadataCache(ctx); err != nil {
		t.Fatal(err)
	}
	if controller.MetadataCache.Dirty() {
		t.Fatal("cache still dirty after save")
	}
	raw, err := files.ReadFile(ctx, controller.metadataPath())
	if err != nil || len(raw) == 0 {
		t.Fatalf("saved cache = %q err=%v", raw, err)
	}

	// Nil file store and nil cache paths.
	controller.Files = nil
	if err := controller.writeFile(ctx, controller.metadataPath(), []byte("x"), "reason"); err == nil {
		t.Fatal("nil file store should fail")
	}
	controller.MetadataCache = nil
	if err := controller.saveMetadataCache(ctx); err != nil {
		t.Fatal(err)
	}
	if path := controller.metadataPath(); !strings.Contains(path, "controller/metadata.json") {
		t.Fatalf("metadata path = %q", path)
	}
}
