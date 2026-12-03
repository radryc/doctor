package incident

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

type tierAAnalyzer struct {
	name     string
	analysis Analysis
	err      error
	called   bool
}

func (a *tierAAnalyzer) Name() string { return a.name }

func (a *tierAAnalyzer) Analyze(context.Context, AnalysisInput) (Analysis, error) {
	a.called = true
	return a.analysis, a.err
}

type tierAFakeEngine struct {
	name string
}

func (e tierAFakeEngine) Name() string { return e.name }
func (e tierAFakeEngine) Metadata() EngineMetadata {
	return EngineMetadata{Name: e.name}
}
func (e tierAFakeEngine) Publish(context.Context, PostmortemDocument) (PostmortemRef, error) {
	return PostmortemRef{}, nil
}

func tierASeedConfiguredSet(t *testing.T, f *fixture, spec PostmortemSpec) AlertSet {
	t.Helper()
	set := AlertSet{
		Tenant:        "default",
		Partition:     "doctor",
		Name:          "platform-critical",
		SeverityFloor: "critical",
		Match:         []alerting.Matcher{{Name: "severity", Operator: "=", Value: "critical"}},
		GroupBy:       []string{"partition", "service"},
		Postmortem:    spec,
	}
	if err := set.Validate(); err != nil {
		t.Fatalf("validate set: %v", err)
	}
	if err := f.store.PutAlertSet(context.Background(), set, "absent"); err != nil {
		t.Fatalf("put set: %v", err)
	}
	return set
}

func tierAOpenConfiguredIncident(t *testing.T, f *fixture, spec PostmortemSpec) Incident {
	t.Helper()
	tierASeedConfiguredSet(t, f, spec)
	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(context.Background(), "default"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	incidents, err := f.store.ListIncidents(context.Background(), "default", "doctor")
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %d, %v", len(incidents), err)
	}
	return incidents[0]
}

func tierAMitigateAndResolve(t *testing.T, f *fixture, id string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.service.Mitigate(ctx, "default", "doctor", id, "alice", "rolled back", true); err != nil {
		t.Fatalf("mitigate: %v", err)
	}
	if _, err := f.service.Resolve(ctx, "default", "doctor", id, "alice", "deploy rolled back"); err != nil {
		t.Fatalf("resolve: %v", err)
	}
}

func TestTierAAnalyzeNowPublishesAnalysis(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	analyzer := &tierAAnalyzer{
		name: AnalysisAgent,
		analysis: Analysis{
			Summary:             "Checkout error rate spiked after a deploy.",
			Impact:              "5% of checkout requests failed.",
			RootCause:           "Bad deploy of checkout.",
			ContributingFactors: []string{"no canary"},
			ActionItems:         []ActionItem{{Title: "Add canary", Target: "doctor/checkout", Rationale: "catch regressions", Confidence: 0.8}},
			Evidence:            []EvidenceRef{{Kind: "metrics", Query: "rate(errors[5m])", Summary: "5xx doubled", Source: "doctor"}},
			Confidence:          0.81,
			Provider:            AnalysisAgent,
			Model:               "test-model",
			GeneratedAt:         f.now,
		},
	}
	f.service.Analyzers = map[string]Analyzer{AnalysisAgent: analyzer}
	inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{
		Engine:           EngineBuiltin,
		AnalysisProvider: AnalysisAgent,
		AutoPublish:      true,
	})
	if _, err := f.service.Ack(ctx, "default", "doctor", inc.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	tierAMitigateAndResolve(t, f, inc.ID)

	doc, err := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
	if err != nil || doc == nil {
		t.Fatalf("postmortem = %#v, %v", doc, err)
	}
	if doc.Status != PostmortemAnalyzing || doc.AnalysisProvider != AnalysisAgent {
		t.Fatalf("postmortem before analysis = %+v", doc)
	}
	if err := f.service.AnalyzeNow(ctx, "default", "doctor", inc.ID); err != nil {
		t.Fatalf("AnalyzeNow: %v", err)
	}
	if !analyzer.called {
		t.Fatal("analyzer was not called")
	}
	doc, err = f.service.Postmortem(ctx, "default", "doctor", inc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Analysis == nil || doc.Status != PostmortemPublished || doc.URL == "" {
		t.Fatalf("postmortem after analysis = %+v", doc)
	}
	for _, want := range []string{"Root cause", "Add canary", "5xx doubled", "test-model", "confidence"} {
		if !strings.Contains(doc.Markdown, want) {
			t.Fatalf("markdown missing %q:\n%s", want, doc.Markdown)
		}
	}
	incident := mustIncident(t, f, inc.ID)
	var completed, published bool
	for _, entry := range incident.Timeline {
		switch entry.Kind {
		case EventAnalysisCompleted:
			completed = true
		case EventPostmortemPublished:
			published = true
		}
	}
	if !completed || !published {
		t.Fatalf("timeline missing analysis events: %+v", incident.Timeline)
	}

	updated, err := f.service.UpdatePostmortemDraft(ctx, "default", "doctor", inc.ID, "# operator draft")
	if err != nil || updated.Markdown != "# operator draft" || updated.Status != PostmortemAnalyzed {
		t.Fatalf("UpdatePostmortemDraft = %+v, %v", updated, err)
	}
	kept, err := f.service.UpdatePostmortemDraft(ctx, "default", "doctor", inc.ID, "   ")
	if err != nil || kept.Markdown != "# operator draft" {
		t.Fatalf("UpdatePostmortemDraft(empty) = %+v, %v", kept, err)
	}
	if _, err := f.service.UpdatePostmortemDraft(ctx, "default", "doctor", "missing", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdatePostmortemDraft(missing) = %v", err)
	}
	if _, err := f.service.Publish(ctx, "default", "doctor", inc.ID, "alice"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
}

func TestTierAAnalyzeNowProviderStates(t *testing.T) {
	ctx := context.Background()

	t.Run("none provider", func(t *testing.T) {
		f := newFixture(t)
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisNone})
		tierAMitigateAndResolve(t, f, inc.ID)
		if err := f.service.AnalyzeNow(ctx, "default", "doctor", inc.ID); err != nil {
			t.Fatalf("AnalyzeNow: %v", err)
		}
		doc, _ := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
		if doc == nil || doc.Status != PostmortemDraft {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("provider not configured", func(t *testing.T) {
		f := newFixture(t)
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisAgent})
		tierAMitigateAndResolve(t, f, inc.ID)
		if err := f.service.AnalyzeNow(ctx, "default", "doctor", inc.ID); err != nil {
			t.Fatalf("AnalyzeNow: %v", err)
		}
		doc, _ := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
		if doc == nil || doc.Status != PostmortemFailed || !strings.Contains(doc.Error, "not configured") {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("analyzer error", func(t *testing.T) {
		f := newFixture(t)
		f.service.Analyzers = map[string]Analyzer{AnalysisAgent: &tierAAnalyzer{name: AnalysisAgent, err: errors.New("agent down")}}
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisAgent})
		tierAMitigateAndResolve(t, f, inc.ID)
		if err := f.service.AnalyzeNow(ctx, "default", "doctor", inc.ID); err == nil {
			t.Fatal("AnalyzeNow should return the analyzer error")
		}
		doc, _ := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
		if doc == nil || doc.Status != PostmortemFailed || !strings.Contains(doc.Error, "agent down") {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("missing incident and postmortem", func(t *testing.T) {
		f := newFixture(t)
		inc := tierAOpenIncident(t, f)
		if err := f.service.AnalyzeNow(ctx, "default", "doctor", "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("AnalyzeNow(missing) = %v", err)
		}
		if err := f.service.AnalyzeNow(ctx, "default", "doctor", inc.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("AnalyzeNow(no postmortem) = %v", err)
		}
		if _, err := f.service.Postmortem(ctx, "default", "doctor", "missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Postmortem(missing) = %v", err)
		}
	})
}

func TestTierAPublishEngines(t *testing.T) {
	ctx := context.Background()

	t.Run("webhook success", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]string{"url": "https://out.example/1", "externalId": "ext-1"})
		}))
		defer server.Close()
		f := newFixture(t)
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{
			Engine:           EngineWebhook,
			AnalysisProvider: AnalysisNone,
			Options:          map[string]string{"url": server.URL},
		})
		tierAMitigateAndResolve(t, f, inc.ID)
		doc, err := f.service.Publish(ctx, "default", "doctor", inc.ID, "alice")
		if err != nil {
			t.Fatalf("Publish: %v", err)
		}
		if doc.Status != PostmortemPublished || doc.URL != "https://out.example/1" || doc.ExternalID != "ext-1" || doc.Attempts != 1 {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("webhook failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusBadGateway)
		}))
		defer server.Close()
		f := newFixture(t)
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{
			Engine:           EngineWebhook,
			AnalysisProvider: AnalysisNone,
			Options:          map[string]string{"url": server.URL},
		})
		tierAMitigateAndResolve(t, f, inc.ID)
		if _, err := f.service.Publish(ctx, "default", "doctor", inc.ID, "alice"); err == nil {
			t.Fatal("Publish should fail")
		}
		doc, _ := f.service.Postmortem(ctx, "default", "doctor", inc.ID)
		if doc == nil || doc.Status != PostmortemFailed || !strings.Contains(doc.Error, "502") {
			t.Fatalf("doc = %+v", doc)
		}
	})

	t.Run("unknown engine and missing documents", func(t *testing.T) {
		f := newFixture(t)
		inc := tierAOpenConfiguredIncident(t, f, PostmortemSpec{Engine: EngineBuiltin, AnalysisProvider: AnalysisNone})
		tierAMitigateAndResolve(t, f, inc.ID)
		doc, version, err := f.store.GetPostmortem(ctx, "default", "doctor", inc.ID)
		if err != nil || doc == nil {
			t.Fatal(err)
		}
		doc.Engine = "bogus"
		if err := f.store.SavePostmortem(ctx, *doc, version); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.Publish(ctx, "default", "doctor", inc.ID, "alice"); err == nil {
			t.Fatal("Publish with unknown engine should fail")
		}
		if _, err := f.service.Publish(ctx, "default", "doctor", "missing", "alice"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Publish(missing) = %v", err)
		}

		f2 := newFixture(t)
		open := tierAOpenIncident(t, f2)
		if _, err := f2.service.Publish(ctx, "default", "doctor", open.ID, "alice"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Publish(no postmortem) = %v", err)
		}
	})
}

func TestTierAEngineRegistry(t *testing.T) {
	registry := NewEngineRegistry()
	if len(registry.List()) != 3 {
		t.Fatalf("engines = %#v", registry.List())
	}
	if registry.Get(" BUILTIN ") == nil || registry.Get("webhook") == nil || registry.Get("google-docs") == nil {
		t.Fatal("built-in engines should be registered")
	}
	if registry.Get("missing") != nil {
		t.Fatal("missing engine should be nil")
	}
	registry.Register(nil)
	registry.Register(tierAFakeEngine{name: "   "})
	registry.Register(tierAFakeEngine{name: "custom"})
	registry.Register(tierAFakeEngine{name: "CUSTOM"})
	if len(registry.List()) != 4 {
		t.Fatalf("engines after register = %#v", registry.List())
	}
	if got := registry.Get("custom"); got == nil {
		t.Fatal("custom engine should be registered")
	}
	var nilRegistry *EngineRegistry
	if nilRegistry.Get("x") != nil || nilRegistry.List() != nil {
		t.Fatal("nil registry should return nil")
	}
}

func TestTierAWebhookEngine(t *testing.T) {
	ctx := context.Background()
	var signature string
	var received []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signature = r.Header.Get("X-Doctor-Signature")
		received, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("TIER_A_HOOK_URL", server.URL)
	t.Setenv("TIER_A_HOOK_SECRET", "topsecret")
	doc := PostmortemDocument{
		Incident:   Incident{ID: "inc-1"},
		Postmortem: Postmortem{EngineOptions: map[string]string{"urlEnv": "TIER_A_HOOK_URL", "secretEnv": "TIER_A_HOOK_SECRET"}},
		Markdown:   "# hello",
	}
	ref, err := WebhookEngine{}.Publish(ctx, doc)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ref.URL != server.URL {
		t.Fatalf("ref = %+v", ref)
	}
	if !strings.HasPrefix(signature, "sha256=") || len(received) == 0 {
		t.Fatalf("signature = %q body = %q", signature, received)
	}

	if _, err := (WebhookEngine{}).Publish(ctx, PostmortemDocument{Postmortem: Postmortem{}}); err == nil {
		t.Fatal("Publish without url should fail")
	}
	if _, err := (WebhookEngine{}).Publish(ctx, PostmortemDocument{Postmortem: Postmortem{EngineOptions: map[string]string{"url": "://bad"}}}); err == nil {
		t.Fatal("Publish with invalid url should fail")
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusTeapot)
	}))
	defer bad.Close()
	if _, err := (WebhookEngine{}).Publish(ctx, PostmortemDocument{Postmortem: Postmortem{EngineOptions: map[string]string{"url": bad.URL}}}); err == nil {
		t.Fatal("Publish with non-2xx should fail")
	}

	if metadata := (WebhookEngine{}).Metadata(); len(metadata.Fields) == 0 {
		t.Fatal("webhook metadata should list options")
	}
	if metadata := (GoogleDocsEngine{}).Metadata(); len(metadata.Fields) == 0 {
		t.Fatal("google docs metadata should list options")
	}
}

func tierARSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return key
}

func tierAPKCS1PEM(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func tierAPKCS8PEM(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestTierASignJWT(t *testing.T) {
	key := tierARSAKey(t)
	claims := map[string]any{"iss": "svc@example.com", "scope": "scope"}
	if _, err := signJWT("not a pem", claims); err == nil {
		t.Fatal("signJWT(non-PEM) should fail")
	}
	if _, err := signJWT("-----BEGIN RSA PRIVATE KEY-----\nZm9v\n-----END RSA PRIVATE KEY-----", claims); err == nil {
		t.Fatal("signJWT(bad PKCS1) should fail")
	}
	first, err := signJWT(tierAPKCS1PEM(t, key), claims)
	if err != nil || len(strings.Split(first, ".")) != 3 {
		t.Fatalf("signJWT(PKCS1) = %q, %v", first, err)
	}
	second, err := signJWT(tierAPKCS8PEM(t, key), claims)
	if err != nil || len(strings.Split(second, ".")) != 3 {
		t.Fatalf("signJWT(PKCS8) = %q, %v", second, err)
	}

	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if _, err := signJWT(ecPEM, claims); err == nil {
		t.Fatal("signJWT(non-RSA) should fail")
	}
}

type tierARewriteTransport struct {
	base *url.URL
	fn   http.RoundTripper
}

func (t tierARewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	rewritten := *req.URL
	rewritten.Scheme = t.base.Scheme
	rewritten.Host = t.base.Host
	clone.URL = &rewritten
	return t.fn.RoundTrip(clone)
}

func tierAGoogleEngine(t *testing.T, handler http.HandlerFunc) (GoogleDocsEngine, PostmortemDocument) {
	t.Helper()
	key := tierARSAKey(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := json.Marshal(map[string]string{
		"client_email": "svc@example.com",
		"private_key":  tierAPKCS1PEM(t, key),
		"token_uri":    server.URL + "/token",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(path, credentials, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIER_A_GOOGLE_CREDENTIALS", path)
	doc := PostmortemDocument{
		Incident: Incident{ID: "inc-1", Title: "Checkout outage"},
		Postmortem: Postmortem{
			EngineOptions: map[string]string{
				"credentialsEnv": "TIER_A_GOOGLE_CREDENTIALS",
				"folderId":       "folder-1",
				"shareWith":      "a@example.com, ,b@example.com",
				"subject":        "user@example.com",
				"documentTitle":  "Postmortem title",
			},
		},
		Markdown: "# postmortem",
	}
	engine := GoogleDocsEngine{Client: &http.Client{Transport: tierARewriteTransport{base: base, fn: http.DefaultTransport}}}
	return engine, doc
}

func TestTierAGoogleDocsPublish(t *testing.T) {
	var tokenRequests, createRequests, insertRequests, shareRequests int
	var createBody map[string]any
	engine, doc := tierAGoogleEngine(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			tokenRequests++
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse token form: %v", err)
			}
			if r.Form.Get("assertion") == "" {
				t.Error("token request missing assertion")
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "token-1"})
		case r.URL.Path == "/drive/v3/files":
			createRequests++
			_ = json.NewDecoder(r.Body).Decode(&createBody)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-1"})
		case strings.Contains(r.URL.Path, ":batchUpdate"):
			insertRequests++
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/permissions"):
			shareRequests++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	})
	if engine.Name() != EngineGoogleDocs {
		t.Fatalf("name = %q", engine.Name())
	}
	ref, err := engine.Publish(context.Background(), doc)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if ref.URL != "https://docs.google.com/document/d/file-1/edit" || ref.ExternalID != "file-1" {
		t.Fatalf("ref = %+v", ref)
	}
	if tokenRequests != 1 || createRequests != 1 || insertRequests != 1 || shareRequests != 2 {
		t.Fatalf("requests: token=%d create=%d insert=%d share=%d", tokenRequests, createRequests, insertRequests, shareRequests)
	}
	if parents, ok := createBody["parents"]; !ok || len(parents.([]any)) != 1 {
		t.Fatalf("create body = %#v", createBody)
	}
}

func TestTierAGoogleDocsPublishErrors(t *testing.T) {
	if _, err := (GoogleDocsEngine{}).Publish(context.Background(), PostmortemDocument{}); err == nil {
		t.Fatal("missing credentials env should fail")
	}
	t.Setenv("TIER_A_GOOGLE_MISSING", filepath.Join(t.TempDir(), "nope.json"))
	if _, err := (GoogleDocsEngine{}).Publish(context.Background(), PostmortemDocument{
		Postmortem: Postmortem{EngineOptions: map[string]string{"credentialsEnv": "TIER_A_GOOGLE_MISSING"}},
	}); err == nil {
		t.Fatal("missing credentials file should fail")
	}

	badJSON := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(badJSON, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIER_A_GOOGLE_BAD", badJSON)
	if _, err := (GoogleDocsEngine{}).Publish(context.Background(), PostmortemDocument{
		Postmortem: Postmortem{EngineOptions: map[string]string{"credentialsEnv": "TIER_A_GOOGLE_BAD"}},
	}); err == nil {
		t.Fatal("invalid credentials json should fail")
	}

	emptyJSON := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyJSON, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIER_A_GOOGLE_EMPTY", emptyJSON)
	if _, err := (GoogleDocsEngine{}).Publish(context.Background(), PostmortemDocument{
		Postmortem: Postmortem{EngineOptions: map[string]string{"credentialsEnv": "TIER_A_GOOGLE_EMPTY"}},
	}); err == nil {
		t.Fatal("incomplete credentials should fail")
	}

	cases := []struct {
		name string
		mode string
		want string
	}{
		{"token 500", "token500", "google token HTTP 500"},
		{"token empty", "tokenEmpty", "no access_token"},
		{"create 500", "create500", "google create doc HTTP 500"},
		{"create empty", "createEmpty", "returned no id"},
		{"insert 500", "insert500", "google insert text HTTP 500"},
		{"share 500", "share500", "google share HTTP 500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			engine, doc := tierAGoogleEngine(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/token":
					if mode == "token500" {
						http.Error(w, "boom", http.StatusInternalServerError)
						return
					}
					if mode == "tokenEmpty" {
						_ = json.NewEncoder(w).Encode(map[string]string{"access_token": ""})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "token-1"})
				case r.URL.Path == "/drive/v3/files":
					if mode == "create500" {
						http.Error(w, "boom", http.StatusInternalServerError)
						return
					}
					if mode == "createEmpty" {
						_ = json.NewEncoder(w).Encode(map[string]string{})
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "file-1"})
				case strings.Contains(r.URL.Path, ":batchUpdate"):
					if mode == "insert500" {
						http.Error(w, "boom", http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				case strings.HasSuffix(r.URL.Path, "/permissions"):
					if mode == "share500" {
						http.Error(w, "boom", http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			})
			_, err := engine.Publish(context.Background(), doc)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Publish error = %v, want contains %q", err, tc.want)
			}
		})
	}
}

func tierAAPIServer(t *testing.T) (*httptest.Server, *fixture) {
	t.Helper()
	f := newFixture(t)
	api := &API{Store: f.store, Service: f.service, AllowAll: true}
	server := httptest.NewServer(api.Handler())
	t.Cleanup(server.Close)
	return server, f
}

func tierADo(t *testing.T, server *httptest.Server, method, path, body string) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, server.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestTierAAPISurface(t *testing.T) {
	ctx := context.Background()
	server, f := tierAAPIServer(t)
	setBody := `{"name":"platform-critical","tenant":"default","partition":"doctor","severityFloor":"critical","match":[{"name":"severity","operator":"=","value":"critical"}],"groupBy":["partition","service"],"postmortem":{"engine":"builtin","analysisProvider":"none"}}`

	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents", `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/incidents = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets?tenant=default&partition=doctor", setBody); code != http.StatusCreated {
		t.Fatalf("create set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets?tenant=default&partition=doctor", setBody); code != http.StatusConflict {
		t.Fatalf("duplicate set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets?tenant=default&partition=doctor", `{`); code != http.StatusBadRequest {
		t.Fatalf("bad json set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets?tenant=default&partition=doctor", `{"name":"bad name"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodDelete, "/v1/alert-sets?tenant=default&partition=doctor", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /v1/alert-sets = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets?tenant=default", ""); code != http.StatusOK {
		t.Fatalf("list sets = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets?tenant=default&partition=other", ""); code != http.StatusOK {
		t.Fatalf("list filtered sets = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", ""); code != http.StatusOK {
		t.Fatalf("get set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/missing?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("get missing set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", setBody); code != http.StatusOK {
		t.Fatalf("update set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/alert-sets/missing?tenant=default&partition=doctor", setBody); code != http.StatusNotFound {
		t.Fatalf("update missing set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", `{`); code != http.StatusBadRequest {
		t.Fatalf("update bad json = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", `{"severityFloor":"emergency","match":[{"name":"x"}]}`); code != http.StatusBadRequest {
		t.Fatalf("update invalid set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPatch, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("patch set = %d", code)
	}

	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets/preview?tenant=default&partition=doctor", setBody); code != http.StatusOK {
		t.Fatalf("preview = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets/preview?tenant=default&partition=doctor", `{`); code != http.StatusBadRequest {
		t.Fatalf("preview bad json = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/alert-sets/preview?tenant=default&partition=doctor", `{"name":"bad name"}`); code != http.StatusBadRequest {
		t.Fatalf("preview invalid = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/preview?tenant=default&partition=doctor", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET preview = %d", code)
	}

	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incident-policy?tenant=default&partition=doctor", ""); code != http.StatusOK {
		t.Fatalf("get policy = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/incident-policy?tenant=default&partition=doctor", `{"mitigateDelay":"5m"}`); code != http.StatusOK {
		t.Fatalf("put policy = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPut, "/v1/incident-policy?tenant=default&partition=doctor", `{`); code != http.StatusBadRequest {
		t.Fatalf("put bad policy = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incident-policy?tenant=default", ""); code != http.StatusBadRequest {
		t.Fatalf("policy without partition = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodDelete, "/v1/incident-policy?tenant=default&partition=doctor", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("delete policy = %d", code)
	}

	if code, _ := tierADo(t, server, http.MethodGet, "/v1/postmortem-engines", ""); code != http.StatusOK {
		t.Fatalf("engines = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/postmortem-engines", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("post engines = %d", code)
	}

	f.seedAlert(t, "fp1", "CheckoutDown", "checkout", alerting.StatusFiring)
	if err := f.service.ReconcileTenant(ctx, "default"); err != nil {
		t.Fatal(err)
	}
	incidents, err := f.store.ListIncidents(ctx, "default", "doctor")
	if err != nil || len(incidents) != 1 {
		t.Fatalf("incidents = %d, %v", len(incidents), err)
	}
	id := incidents[0].ID

	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents?tenant=default&partition=doctor&state=open&set=platform-critical&severity=critical", ""); code != http.StatusOK {
		t.Fatalf("filtered incidents = %d", code)
	}
	if code, body := tierADo(t, server, http.MethodGet, "/v1/incidents?tenant=default&state=resolved", ""); code != http.StatusOK || !strings.Contains(string(body), `"returned":0`) {
		t.Fatalf("tenant incidents = %d %s", code, body)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents/"+id+"?tenant=default&partition=doctor", ""); code != http.StatusOK {
		t.Fatalf("get incident = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/incidents/missing?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("get missing incident = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodPost, "/v1/incidents/"+id+"?tenant=default&partition=doctor", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("post incident = %d", code)
	}

	action := func(verb, body string) (int, []byte) {
		return tierADo(t, server, http.MethodPost, "/v1/incidents/"+id+"/"+verb+"?tenant=default&partition=doctor", body)
	}
	if code, _ := action("ack", ""); code != http.StatusOK {
		t.Fatalf("ack = %d", code)
	}
	if code, _ := action("unack", ""); code != http.StatusOK {
		t.Fatalf("unack = %d", code)
	}
	if code, _ := action("notes", `{"message":"investigating"}`); code != http.StatusOK {
		t.Fatalf("notes = %d", code)
	}
	if code, _ := action("notes", `{"message":""}`); code != http.StatusInternalServerError {
		t.Fatalf("empty note = %d", code)
	}
	if code, _ := action("mitigate", `{"note":"manual"}`); code != http.StatusConflict {
		t.Fatalf("mitigate firing = %d", code)
	}
	if code, _ := action("mitigate", `{"note":"manual","override":true}`); code != http.StatusOK {
		t.Fatalf("mitigate override = %d", code)
	}
	if code, _ := action("resolve", `{"resolution":"fixed"}`); code != http.StatusOK {
		t.Fatalf("resolve = %d", code)
	}
	if code, _ := action("resolve", `{"resolution":"again"}`); code != http.StatusConflict {
		t.Fatalf("resolve resolved = %d", code)
	}
	if code, _ := action("reopen", ""); code != http.StatusOK {
		t.Fatalf("reopen = %d", code)
	}
	if code, _ := action("bogus", ""); code != http.StatusNotFound {
		t.Fatalf("unknown action = %d", code)
	}

	pm := func(method, suffix, body string) (int, []byte) {
		return tierADo(t, server, method, "/v1/incidents/"+id+"/postmortem"+suffix+"?tenant=default&partition=doctor", body)
	}
	if code, _ := pm(http.MethodGet, "", ""); code != http.StatusOK {
		t.Fatalf("get postmortem = %d", code)
	}
	if code, _ := pm(http.MethodPut, "", `{"markdown":"# operator"}`); code != http.StatusOK {
		t.Fatalf("put postmortem = %d", code)
	}
	if code, _ := pm(http.MethodPut, "", `{`); code != http.StatusBadRequest {
		t.Fatalf("put bad postmortem = %d", code)
	}
	if code, _ := pm(http.MethodDelete, "", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("delete postmortem = %d", code)
	}
	if code, _ := pm(http.MethodPost, "/analyze", ""); code != http.StatusOK {
		t.Fatalf("analyze postmortem = %d", code)
	}
	if code, _ := pm(http.MethodGet, "/analyze", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("get analyze = %d", code)
	}
	if code, _ := pm(http.MethodPost, "/publish", ""); code != http.StatusOK {
		t.Fatalf("publish postmortem = %d", code)
	}
	if code, _ := pm(http.MethodGet, "/publish", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("get publish = %d", code)
	}
	if code, _ := pm(http.MethodPost, "/bogus", ""); code != http.StatusNotFound {
		t.Fatalf("unknown postmortem action = %d", code)
	}

	if code, _ := tierADo(t, server, http.MethodDelete, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", ""); code != http.StatusOK {
		t.Fatalf("delete set = %d", code)
	}
	if code, _ := tierADo(t, server, http.MethodGet, "/v1/alert-sets/platform-critical?tenant=default&partition=doctor", ""); code != http.StatusNotFound {
		t.Fatalf("get deleted set = %d", code)
	}
}

func TestTierAAPIPermissionDenials(t *testing.T) {
	f := newFixture(t)
	api := &API{Store: f.store, Service: f.service, AllowAll: false}
	handler := api.Handler()
	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/incidents?tenant=default&partition=doctor", ""},
		{http.MethodPost, "/v1/alert-sets?tenant=default&partition=doctor", `{}`},
		{http.MethodGet, "/v1/alert-sets/platform?tenant=default&partition=doctor", ""},
		{http.MethodGet, "/v1/incident-policy?tenant=default&partition=doctor", ""},
		{http.MethodGet, "/v1/incidents/x/postmortem?tenant=default&partition=doctor", ""},
		{http.MethodPut, "/v1/incidents/x/postmortem?tenant=default&partition=doctor", `{}`},
		{http.MethodPost, "/v1/incidents/x/ack?tenant=default&partition=doctor", ""},
		{http.MethodPost, "/v1/alert-sets/preview?tenant=default&partition=doctor", `{}`},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

func TestTierARenderPostmortemEmptyIncident(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	markdown := renderPostmortem(Incident{ID: "inc-1", Title: "Checkout", OpenedAt: now}, nil)
	if !strings.Contains(markdown, "Analysis pending.") {
		t.Fatalf("markdown = %s", markdown)
	}
}
