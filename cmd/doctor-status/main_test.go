package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/doctor/internal/config"
	"github.com/radryc/doctor/internal/netguard"
	"github.com/radryc/doctor/internal/status"
)

func statusTestServer(t *testing.T) (*server, *status.Store, time.Time) {
	t.Helper()
	store := status.NewStore(alerting.NewMemoryStore(), "tok", "")
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	srv := &server{
		cfg:   config.StatusConfig{Public: true, DefaultTenant: "default"},
		store: store,
		now:   func() time.Time { return now },
	}
	page := status.Page{
		ID: "public", Name: "Public status", Tenant: "default", Visibility: "public",
		Components: []status.Component{{
			ID: "api", Name: "Public API",
			Sources: []status.Source{{Kind: "partition", Partition: "api"}},
		}},
	}
	if err := store.PutPage(context.Background(), page, "absent"); err != nil {
		t.Fatalf("put page: %v", err)
	}
	updates := []status.Update{
		{ID: "old", Tenant: "default", Page: "public", Status: status.UpdateInvestigating, Body: "looking", Published: true, PublishAt: now.Add(-10 * time.Minute)},
		{ID: "new", Tenant: "default", Page: "public", Status: status.UpdateMonitoring, Body: "recovering", Published: true, PublishAt: now.Add(-time.Minute)},
		{ID: "draft", Tenant: "default", Page: "public", Status: status.UpdateIdentified, Body: "secret draft", Published: false, PublishAt: now.Add(-time.Minute)},
		{ID: "future", Tenant: "default", Page: "public", Status: status.UpdateMonitoring, Body: "scheduled", Published: true, PublishAt: now.Add(time.Hour)},
	}
	for _, update := range updates {
		if err := store.PutUpdate(context.Background(), update); err != nil {
			t.Fatalf("put update %s: %v", update.ID, err)
		}
	}
	return srv, store, now
}

func statusRequest(t *testing.T, srv *server, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	return rec
}

func TestStatusJSONCacheAndVisibility(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	rec := statusRequest(t, srv, http.MethodGet, "/status.json", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status.json = %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "public") {
		t.Fatalf("cache-control = %q", got)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status.json", nil, map[string]string{"If-None-Match": etag})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET = %d", rec.Code)
	}

	srv.cfg.Public = false
	rec = statusRequest(t, srv, http.MethodGet, "/status/public", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("public page with DOCTOR_STATUS_PUBLIC=false = %d", rec.Code)
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status/missing", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing page = %d", rec.Code)
	}
}

func TestStatusIncidentsOnlyPublished(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	rec := statusRequest(t, srv, http.MethodGet, "/status/public/incidents", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("incidents = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Page      string       `json:"page"`
		Incidents []updateView `json:"incidents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Page != "public" || len(body.Incidents) != 2 {
		t.Fatalf("incidents = %+v", body)
	}
	if body.Incidents[0].ID != "new" || body.Incidents[1].ID != "old" {
		t.Fatalf("incident order = %+v", body.Incidents)
	}
	if strings.Contains(rec.Body.String(), "secret draft") || strings.Contains(rec.Body.String(), "scheduled") {
		t.Fatalf("unpublished/future update leaked: %s", rec.Body.String())
	}
}

func TestStatusFeed(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	rec := statusRequest(t, srv, http.MethodGet, "/status/public/feed.xml", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("feed = %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "rss") {
		t.Fatalf("content-type = %q", got)
	}
	if !strings.Contains(rec.Body.String(), "recovering") || strings.Contains(rec.Body.String(), "secret draft") {
		t.Fatalf("feed body = %s", rec.Body.String())
	}
}

func TestStatusManualUpdatePublish(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	rec := statusRequest(t, srv, http.MethodPost, "/status/public/updates", map[string]any{
		"status": "investigating", "body": "investigating a regression", "incident": "inc-1",
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create update = %d %s", rec.Code, rec.Body.String())
	}
	var created updateView
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Published {
		t.Fatal("new update should be a draft")
	}
	// The draft must not appear publicly.
	rec = statusRequest(t, srv, http.MethodGet, "/status/public/incidents", nil, nil)
	if strings.Contains(rec.Body.String(), "investigating a regression") {
		t.Fatal("draft leaked into incidents")
	}
	rec = statusRequest(t, srv, http.MethodPost, "/status/public/updates/"+created.ID+"/publish", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("publish = %d %s", rec.Code, rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status/public/incidents", nil, nil)
	if !strings.Contains(rec.Body.String(), "investigating a regression") {
		t.Fatalf("published update missing: %s", rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodPost, "/status/public/updates/missing/publish", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("publish missing = %d", rec.Code)
	}
}

func TestMaintenanceWindowDerivesState(t *testing.T) {
	srv, _, now := statusTestServer(t)
	body := maintenanceRequest{
		ID: "mw-1", Components: []string{"api"},
		From: now.Add(-time.Minute), To: now.Add(time.Hour), Description: "database upgrade",
	}
	rec := statusRequest(t, srv, http.MethodPost, "/status/public/maintenance", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create maintenance = %d %s", rec.Code, rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status/public", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("page = %d %s", rec.Code, rec.Body.String())
	}
	var view pageView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Components) != 1 || view.Components[0].State != status.StateMaintenance {
		t.Fatalf("components = %+v", view.Components)
	}
	if len(view.Maintenance) != 1 || !view.Maintenance[0].Active {
		t.Fatalf("maintenance = %+v", view.Maintenance)
	}

	expired := maintenanceRequest{ID: "mw-old", From: now.Add(-2 * time.Hour), To: now.Add(-time.Hour)}
	if rec := statusRequest(t, srv, http.MethodPost, "/status/public/maintenance", expired, nil); rec.Code != http.StatusCreated {
		t.Fatalf("expired create = %d %s", rec.Code, rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status/public/maintenance", nil, nil)
	var list struct {
		Maintenance []maintenanceView `json:"maintenance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Maintenance) != 2 {
		t.Fatalf("maintenance list = %+v", list.Maintenance)
	}
	active := 0
	for _, window := range list.Maintenance {
		if window.Active {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("active windows = %d, want 1", active)
	}
}

func TestPageUpsert(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	page := status.Page{
		ID: "platform", Name: "Platform", Tenant: "default", Visibility: "internal",
		Components: []status.Component{{ID: "api", Name: "API", Sources: []status.Source{{Kind: "partition", Partition: "api"}}}},
	}
	rec := statusRequest(t, srv, http.MethodPost, "/status/pages", page, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create page = %d %s", rec.Code, rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodGet, "/status/pages", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"platform"`) {
		t.Fatalf("list pages = %d %s", rec.Code, rec.Body.String())
	}
	page.Name = "Platform v2"
	rec = statusRequest(t, srv, http.MethodPost, "/status/pages", page, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("update page = %d %s", rec.Code, rec.Body.String())
	}
	invalid := status.Page{ID: "bad", Tenant: "default", Visibility: "internal"}
	rec = statusRequest(t, srv, http.MethodPost, "/status/pages", invalid, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid page = %d %s", rec.Code, rec.Body.String())
	}
}

func TestObservationPrecedence(t *testing.T) {
	srv, _, now := statusTestServer(t)
	page := status.Page{
		ID: "obs", Name: "Observability", Tenant: "default", Visibility: "internal",
		Components: []status.Component{{
			ID: "api", Name: "API",
			Sources: []status.Source{
				{Kind: "partition", Partition: "api", Mapping: map[string]status.State{"failing": status.StateMajorOutage}},
				{Kind: "slo", SLO: "api-avail", Mapping: map[string]status.State{"fast_burn": status.StateDegraded}},
			},
		}},
	}
	if rec := statusRequest(t, srv, http.MethodPost, "/status/pages", page, nil); rec.Code != http.StatusCreated {
		t.Fatalf("page = %d %s", rec.Code, rec.Body.String())
	}
	putObservation := func(body map[string]any) *httptest.ResponseRecorder {
		return statusRequest(t, srv, http.MethodPut, "/status/obs/observations", body, nil)
	}
	stateOf := func() status.State {
		rec := statusRequest(t, srv, http.MethodGet, "/status/obs", nil, nil)
		var view pageView
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		return view.Components[0].State
	}

	if rec := putObservation(map[string]any{"component": "api", "partitionState": "failing"}); rec.Code != http.StatusOK {
		t.Fatalf("partition observation = %d %s", rec.Code, rec.Body.String())
	}
	if got := stateOf(); got != status.StateMajorOutage {
		t.Fatalf("partition state = %s", got)
	}
	if rec := putObservation(map[string]any{"component": "api", "sloState": "fast_burn"}); rec.Code != http.StatusOK {
		t.Fatalf("slo observation = %d", rec.Code)
	}
	if got := stateOf(); got != status.StateDegraded {
		t.Fatalf("slo state = %s", got)
	}
	// Incident overrides both the SLO and an active maintenance window.
	if rec := statusRequest(t, srv, http.MethodPost, "/status/obs/maintenance", maintenanceRequest{
		ID: "mw", From: now.Add(-time.Minute), To: now.Add(time.Hour),
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("maintenance = %d", rec.Code)
	}
	if got := stateOf(); got != status.StateMaintenance {
		t.Fatalf("maintenance state = %s", got)
	}
	if rec := putObservation(map[string]any{"component": "api", "incident": "degraded_performance"}); rec.Code != http.StatusOK {
		t.Fatalf("incident observation = %d", rec.Code)
	}
	if got := stateOf(); got != status.StateDegraded {
		t.Fatalf("incident state = %s", got)
	}
	if rec := putObservation(map[string]any{"component": "nope"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown component = %d", rec.Code)
	}
}

func TestReconcileAppliesHysteresis(t *testing.T) {
	srv, store, now := statusTestServer(t)
	page := status.Page{
		ID: "hyst", Name: "Hysteresis", Tenant: "default", Visibility: "internal",
		Components: []status.Component{{
			ID: "api", Name: "API", DegradeAfter: "30s", RecoverAfter: "1m",
			Sources: []status.Source{{Kind: "partition", Partition: "api", Mapping: map[string]status.State{"failing": status.StateMajorOutage}}},
		}},
	}
	if err := store.PutPage(context.Background(), page, "absent"); err != nil {
		t.Fatal(err)
	}
	operational := status.StateOperational
	obs := status.Observation{
		Tenant: "default", Page: "hyst", Component: "api",
		PartitionState: "failing", State: &operational, Since: now.Add(-time.Hour),
	}
	if err := store.PutObservation(context.Background(), obs, "absent"); err != nil {
		t.Fatal(err)
	}
	if err := srv.reconcileStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, _, _ := store.GetObservation(context.Background(), "default", "hyst", "api")
	if stored.State == nil || *stored.State != status.StateOperational {
		t.Fatalf("state before delay = %+v", stored)
	}
	if stored.Pending == nil || *stored.Pending != status.StateMajorOutage {
		t.Fatalf("pending = %+v", stored.Pending)
	}
	srv.now = func() time.Time { return now.Add(40 * time.Second) }
	if err := srv.reconcileStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, _, _ = store.GetObservation(context.Background(), "default", "hyst", "api")
	if stored.State == nil || *stored.State != status.StateMajorOutage {
		t.Fatalf("state after delay = %+v", stored)
	}
}

func TestSubscriberDoubleOptInAndWebhookDelivery(t *testing.T) {
	srv, _, _ := statusTestServer(t)
	var delivered string
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		delivered = string(data)
		w.WriteHeader(http.StatusOK)
	}))
	defer hook.Close()
	srv.notifier = &status.Notifier{
		Client: hook.Client(), Policy: netguard.Policy{AllowLoopback: true}, Secret: "s",
	}

	rec := statusRequest(t, srv, http.MethodPost, "/status/public/subscribers", map[string]string{"kind": "webhook", "address": hook.URL}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("subscribe = %d %s", rec.Code, rec.Body.String())
	}
	var subscription struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		ConfirmURL string `json:"confirmUrl"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &subscription); err != nil {
		t.Fatal(err)
	}
	if subscription.Status != "pending" || !strings.Contains(subscription.ConfirmURL, "/confirm?token=") {
		t.Fatalf("subscription = %+v", subscription)
	}
	// Pending subscribers do not receive updates.
	if rec := statusRequest(t, srv, http.MethodPost, "/status/public/updates", map[string]any{
		"status": "investigating", "body": "first", "publish": true,
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	_ = srv.processOutbox(context.Background())
	if delivered != "" {
		t.Fatalf("pending subscriber received %q", delivered)
	}
	if rec := statusRequest(t, srv, http.MethodGet, "http://example"+subscription.ConfirmURL, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("confirm = %d %s", rec.Code, rec.Body.String())
	}
	if rec := statusRequest(t, srv, http.MethodPost, "/status/public/updates", map[string]any{
		"status": "monitoring", "body": "second", "publish": true,
	}, nil); rec.Code != http.StatusCreated {
		t.Fatalf("second update = %d", rec.Code)
	}
	if err := srv.processOutbox(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(delivered, `"updateId"`) || !strings.Contains(delivered, "second") {
		t.Fatalf("delivered = %q", delivered)
	}
}

func TestEmbedTokenAndGating(t *testing.T) {
	srv, _, now := statusTestServer(t)
	srv.cfg.EmbedSecret = "secret"
	token, expires, err := srv.issueEmbedToken("public", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !expires.After(now) || !srv.verifyEmbedToken("public", token) {
		t.Fatalf("token=%q expires=%s", token, expires)
	}
	if srv.verifyEmbedToken("other", token) {
		t.Fatal("token should be page-bound")
	}
	if srv.verifyEmbedToken("public", token+"x") {
		t.Fatal("tampered token should fail")
	}
	srv.now = func() time.Time { return now.Add(2 * time.Minute) }
	if srv.verifyEmbedToken("public", token) {
		t.Fatal("expired token should fail")
	}
	srv.now = func() time.Time { return now }

	srv.cfg.Public = false
	if rec := statusRequest(t, srv, http.MethodGet, "/status/public", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("without token = %d", rec.Code)
	}
	if rec := statusRequest(t, srv, http.MethodGet, "/status/public?embed="+url.QueryEscape(token), nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("with token = %d %s", rec.Code, rec.Body.String())
	}
}

func TestCustomDomainRoot(t *testing.T) {
	srv, store, _ := statusTestServer(t)
	page := status.Page{
		ID: "domain", Name: "Domain status", Tenant: "default", Visibility: "public", Domain: "status.example.com",
		Components: []status.Component{{ID: "api", Name: "API", Sources: []status.Source{{Kind: "partition", Partition: "api"}}}},
	}
	if err := store.PutPage(context.Background(), page, "absent"); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Public = true
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "status.example.com"
	rec := httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Domain status") {
		t.Fatalf("domain = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "unknown.example.com"
	rec = httptest.NewRecorder()
	srv.handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown domain = %d", rec.Code)
	}
}

func TestSentinelDraftsRespectRequireHuman(t *testing.T) {
	srv, store, _ := statusTestServer(t)
	page := status.Page{
		ID: "human", Name: "Human gate", Tenant: "default", Visibility: "internal",
		Components: []status.Component{
			{ID: "api", Name: "API", RequireHuman: true, Sources: []status.Source{{Kind: "partition", Partition: "api"}}},
			{ID: "web", Name: "Web", Sources: []status.Source{{Kind: "partition", Partition: "web"}}},
		},
	}
	if err := store.PutPage(context.Background(), page, "absent"); err != nil {
		t.Fatal(err)
	}
	rec := statusRequest(t, srv, http.MethodPost, "/status/human/updates", map[string]any{
		"source": "sentinel", "status": "investigating", "body": "auto",
		"components": []string{"api", "web"},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"web"`) || strings.Contains(rec.Body.String(), `"api"`) {
		t.Fatalf("components = %s", rec.Body.String())
	}
	rec = statusRequest(t, srv, http.MethodPost, "/status/human/updates", map[string]any{
		"source": "sentinel", "status": "investigating", "body": "auto", "components": []string{"api"},
	}, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("all-human = %d %s", rec.Code, rec.Body.String())
	}
	// A human update can still target the gated component.
	rec = statusRequest(t, srv, http.MethodPost, "/status/human/updates", map[string]any{
		"status": "investigating", "body": "manual", "components": []string{"api"},
	}, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("manual = %d %s", rec.Code, rec.Body.String())
	}
}
