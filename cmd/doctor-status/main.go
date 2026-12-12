// Command doctor-status serves a read-only status page (P0-02).
//
// Phase 0 serves stored pages and derives each component's state from an empty
// observation set (unknown) until the Sentinel/probe/SLO wiring lands. Public
// visibility is opt-in via DOCTOR_STATUS_PUBLIC.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/auth"
	"github.com/radryc/doctor/internal/config"
	"github.com/radryc/doctor/internal/netguard"
	"github.com/radryc/doctor/internal/status"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
	"github.com/radryc/doctor/internal/telemetry"
	"github.com/radryc/doctor/internal/tlsconfig"
	"github.com/radryc/monofs/pkg/authz"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg := config.LoadStatus("doctor-status")
	if !cfg.Enabled {
		log.Fatal("doctor-status is disabled (DOCTOR_STATUS_ENABLED=false)")
	}
	if _, err := tlsconfig.Load(); err != nil {
		log.Fatalf("load STRATA_TLS_* configuration: %v", err)
	}
	telemetryCfg, err := telemetry.LoadConfig("doctor-status")
	if err != nil {
		log.Fatal(err)
	}
	telemetryHandle, err := telemetry.Setup(ctx, telemetryCfg)
	if err != nil {
		log.Fatal(err)
	}
	if telemetryHandle.Enabled() {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = telemetryHandle.Shutdown(shutdownCtx)
		}()
	}
	heartbeat, err := telemetry.RegisterComponentHeartbeat("doctor.status")
	if err != nil {
		log.Fatal(err)
	}
	if heartbeat != nil {
		defer func() { _ = heartbeat.Unregister() }()
	}
	if strings.TrimSpace(cfg.MonoFSAddr) == "" {
		log.Fatal("DOCTOR_STATUS_MONOFS_ADDR (or DOCTOR_MONOFS_LOGENGINE_ADDR) is required")
	}
	if strings.TrimSpace(cfg.MonoFSToken) == "" {
		log.Fatal("DOCTOR_STATUS_MONOFS_TOKEN (or DOCTOR_MONOFS_TOKEN) is required")
	}

	files, err := monofsstore.NewGRPCClient(ctx, monofsstore.ClientConfig{
		RouterAddr: cfg.MonoFSAddr,
		ClientID:   cfg.MonoFSClientID,
		Token:      cfg.MonoFSToken,
		Role:       "doctor",
	})
	if err != nil {
		log.Fatalf("connect to monofs: %v", err)
	}
	defer func() { _ = files.Close() }()

	store := status.NewStore(files, cfg.MonoFSToken, cfg.StoreRoot)
	policy := netguard.Policy{AllowPrivate: cfg.WebhookAllowPrivate, AllowLoopback: cfg.WebhookAllowPrivate}
	notifier := &status.Notifier{
		Client: &http.Client{Timeout: 10 * time.Second},
		Policy: policy,
		Secret: cfg.WebhookSecret,
	}
	if strings.TrimSpace(cfg.SMTPAddr) != "" && strings.TrimSpace(cfg.SMTPFrom) != "" {
		notifier.Email = &status.SMTPSender{
			Addr: cfg.SMTPAddr, Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword, From: cfg.SMTPFrom,
		}
	}
	srv := &server{cfg: cfg, store: store, notifier: notifier}
	if strings.TrimSpace(cfg.MirrorURL) != "" {
		srv.mirror = &status.Mirrorer{
			URL: cfg.MirrorURL, Kind: cfg.MirrorKind, Token: cfg.MirrorToken,
			Client: &http.Client{Timeout: 10 * time.Second},
			Policy: netguard.Policy{AllowPrivate: cfg.MirrorAllowPrivate, AllowLoopback: cfg.MirrorAllowPrivate},
		}
	}

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	go srv.reconcileLoop(ctx)
	go srv.outboxLoop(ctx)
	log.Printf("doctor-status listening on %s (public=%v root=%s)", cfg.HTTPAddr, cfg.Public, cfg.StoreRoot)
	if cfg.TLSCertFile != "" && cfg.TLSKeyFile != "" {
		err = httpServer.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
	} else {
		err = httpServer.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}

type server struct {
	cfg      config.StatusConfig
	store    *status.Store
	notifier *status.Notifier
	mirror   *status.Mirrorer
	now      func() time.Time
}

func (s *server) currentTime() time.Time {
	if s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/status.json", s.handleAllPages)
	mux.HandleFunc("/status/pages", s.handlePages)
	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/status/", s.handleStatusRoute)

	verifiers := make([]authz.TokenVerifier, 0, 1)
	if strings.TrimSpace(s.cfg.ServiceToken) != "" {
		verifier := authz.NewStaticTokenVerifier()
		verifier.Add(s.cfg.ServiceToken, authz.Identity{
			Subject:  "doctor-status",
			ClientID: "doctor-status",
			Groups:   []string{"status"},
		})
		verifiers = append(verifiers, verifier)
	}
	require := s.cfg.AuthRequire && len(verifiers) > 0
	return auth.NewMiddleware(authz.NewChainVerifier(verifiers...), require, []string{"/healthz", "/metrics"}, log.Default()).Wrap(mux)
}

type componentView struct {
	ID    string       `json:"id"`
	Name  string       `json:"name"`
	Group string       `json:"group,omitempty"`
	State status.State `json:"state"`
	Since time.Time    `json:"since"`
}

type pageView struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Tenant      string            `json:"tenant,omitempty"`
	Visibility  string            `json:"visibility"`
	UpdatedAt   time.Time         `json:"updatedAt,omitempty"`
	Components  []componentView   `json:"components"`
	Maintenance []maintenanceView `json:"maintenance,omitempty"`
}

type maintenanceView struct {
	ID          string    `json:"id"`
	Components  []string  `json:"components,omitempty"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Description string    `json:"description,omitempty"`
	Active      bool      `json:"active"`
}

type maintenanceRequest struct {
	ID          string    `json:"id,omitempty"`
	Components  []string  `json:"components,omitempty"`
	From        time.Time `json:"from"`
	To          time.Time `json:"to"`
	Description string    `json:"description,omitempty"`
}

type updateView struct {
	ID         string              `json:"id"`
	Incident   string              `json:"incident,omitempty"`
	Status     status.UpdateStatus `json:"status"`
	Components []string            `json:"components,omitempty"`
	Body       string              `json:"body"`
	Author     string              `json:"author,omitempty"`
	PublishAt  time.Time           `json:"publishAt"`
	Published  bool                `json:"published"`
}

type updateRequest struct {
	ID         string              `json:"id,omitempty"`
	Source     string              `json:"source,omitempty"`
	Incident   string              `json:"incident,omitempty"`
	Status     status.UpdateStatus `json:"status"`
	Components []string            `json:"components,omitempty"`
	Body       string              `json:"body"`
	Publish    bool                `json:"publish,omitempty"`
	PublishAt  time.Time           `json:"publishAt,omitempty"`
}

func (s *server) handleStatusRoute(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/status/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	pageName := strings.TrimSuffix(parts[0], ".json")
	switch {
	case len(parts) == 1:
		s.handlePage(w, r, pageName)
	case len(parts) == 2 && parts[1] == "subscribers":
		s.handleSubscribers(w, r, pageName)
	case len(parts) == 2 && parts[1] == "embed-token":
		s.handleEmbedToken(w, r, pageName)
	case len(parts) == 2 && parts[1] == "confirm":
		s.handleConfirm(w, r, pageName)
	case len(parts) == 2 && parts[1] == "unsubscribe":
		s.handleUnsubscribe(w, r, pageName)
	case len(parts) == 2 && (parts[1] == "incidents" || parts[1] == "incidents.json"):
		s.handleIncidents(w, r, pageName)
	case len(parts) == 2 && parts[1] == "feed.xml":
		s.handleFeed(w, r, pageName)
	case len(parts) == 2 && parts[1] == "maintenance":
		s.handleMaintenance(w, r, pageName)
	case len(parts) == 2 && parts[1] == "observations":
		s.handleObservations(w, r, pageName)
	case len(parts) == 2 && parts[1] == "updates" && r.Method == http.MethodPost:
		s.handleCreateUpdate(w, r, pageName)
	case len(parts) >= 3 && parts[1] == "updates":
		s.handleUpdateRoute(w, r, pageName, parts[2], parts[3:])
	default:
		http.NotFound(w, r)
	}
}

func (s *server) handlePages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		pages, err := s.store.ListPages(r.Context(), s.tenant(r))
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"pages": pages})
	case http.MethodPost:
		var page status.Page
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&page); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if strings.TrimSpace(page.Tenant) == "" {
			page.Tenant = s.tenant(r)
		}
		if err := page.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		existing, version, err := s.store.GetPage(r.Context(), page.Tenant, page.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if existing == nil {
			version = "absent"
		}
		if err := s.store.PutPage(r.Context(), page, version); err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONStatus(w, http.StatusCreated, s.view(r.Context(), &page))
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *server) handleAllPages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	pages, err := s.store.ListPages(r.Context(), s.tenant(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]pageView, 0, len(pages))
	allPublic := true
	for i := range pages {
		if !s.visible(&pages[i]) {
			continue
		}
		if pages[i].Visibility != "public" {
			allPublic = false
		}
		out = append(out, s.view(r.Context(), &pages[i]))
	}
	body := map[string]any{"pages": out}
	s.writeJSONCached(w, r, body, allPublic)
}

func (s *server) handlePage(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.pageVisibleWithToken(r, page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	s.writeJSONCached(w, r, s.view(r.Context(), page), page.Visibility == "public" && s.visible(page))
}

func (s *server) handleIncidents(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	updates, err := s.publishedUpdates(r, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]updateView, 0, len(updates))
	for _, update := range updates {
		views = append(views, updateViewOf(update))
	}
	s.writeJSONCached(w, r, map[string]any{"page": name, "incidents": views}, page.Visibility == "public")
}

func (s *server) handleFeed(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	updates, err := s.publishedUpdates(r, name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	body.WriteString(`<rss version="2.0"><channel>`)
	writeXMLText(&body, "title", page.Name+" status")
	writeXMLText(&body, "link", "/status/"+page.ID+"/incidents")
	writeXMLText(&body, "description", "Status updates for "+page.Name)
	for _, update := range updates {
		body.WriteString("<item>")
		title := string(update.Status)
		if strings.TrimSpace(update.Incident) != "" {
			title += " · " + update.Incident
		}
		writeXMLText(&body, "title", title)
		writeXMLText(&body, "description", update.Body)
		writeXMLText(&body, "guid", update.ID)
		if !update.PublishAt.IsZero() {
			writeXMLText(&body, "pubDate", update.PublishAt.Format(time.RFC1123Z))
		}
		body.WriteString("</item>")
	}
	body.WriteString("</channel></rss>")
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	s.setCacheHeaders(w, page.Visibility == "public", body.String())
	if r.Header.Get("If-None-Match") == w.Header().Get("ETag") {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write([]byte(body.String()))
}

func (s *server) reconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.reconcileStatus(ctx); err != nil {
			log.Printf("status reconciliation failed: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// reconcileStatus applies precedence and hysteresis to every stored
// observation and persists the derived state.
func (s *server) reconcileStatus(ctx context.Context) error {
	tenant := strings.TrimSpace(s.cfg.DefaultTenant)
	if tenant == "" {
		tenant = "default"
	}
	pages, err := s.store.ListPages(ctx, tenant)
	if err != nil {
		return err
	}
	now := s.currentTime()
	for _, page := range pages {
		windows, _ := s.store.ListMaintenance(ctx, tenant, page.ID)
		active := map[string]bool{}
		for _, window := range windows {
			if !window.Covers(now) {
				continue
			}
			if len(window.Components) == 0 {
				active["*"] = true
				continue
			}
			for _, component := range window.Components {
				active[component] = true
			}
		}
		observations, err := s.store.ListObservations(ctx, tenant, page.ID)
		if err != nil {
			return err
		}
		stored := make(map[string]status.Observation, len(observations))
		for _, obs := range observations {
			stored[obs.Component] = obs
		}
		for _, component := range page.Components {
			current := stored[component.ID]
			obs := status.Observations{Maintenance: active["*"] || active[component.ID]}
			obs.Incident = current.Incident
			obs.SLOState = current.SLOState
			obs.ProbeUp = current.ProbeUp
			obs.PartitionState = current.PartitionState
			obs.Stale = current.Stale
			var prev *status.Observed
			if current.State != nil {
				prev = &status.Observed{State: *current.State, Since: current.Since, PendingSince: current.PendingSince}
				if current.Pending != nil {
					prev.Pending = *current.Pending
				}
			}
			state, next := status.Derive(component, obs, prev, now)
			unchanged := current.Component != "" && current.State != nil && *current.State == state &&
				current.Since.Equal(next.Since) && current.PendingSince.Equal(next.PendingSince) &&
				((current.Pending == nil) == (next.Pending == "")) &&
				(current.Pending == nil || *current.Pending == next.Pending)
			if unchanged {
				continue
			}
			current.Tenant = tenant
			current.Page = page.ID
			current.Component = component.ID
			current.State = &state
			current.Since = next.Since
			current.PendingSince = next.PendingSince
			if next.Pending != "" {
				pending := next.Pending
				current.Pending = &pending
			} else {
				current.Pending = nil
			}
			if _, version, err := s.store.GetObservation(ctx, tenant, page.ID, component.ID); err == nil {
				if version == "" {
					version = "absent"
				}
				if err := s.store.PutObservation(ctx, current, version); err != nil {
					log.Printf("status observation %s/%s: %v", page.ID, component.ID, err)
				}
			}
		}
	}
	return nil
}

func (s *server) handleObservations(w http.ResponseWriter, r *http.Request, pageName string) {
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), pageName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	if r.Method != http.MethodPut {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var obs status.Observation
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&obs); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	obs.Tenant = s.tenant(r)
	obs.Page = pageName
	if err := obs.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	found := false
	for _, component := range page.Components {
		if component.ID == obs.Component {
			found = true
			break
		}
	}
	if !found {
		writeError(w, http.StatusBadRequest, "unknown component "+obs.Component)
		return
	}
	_, version, err := s.store.GetObservation(r.Context(), obs.Tenant, pageName, obs.Component)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if version == "" {
		version = "absent"
	}
	if err := s.store.PutObservation(r.Context(), obs, version); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSONStatus(w, http.StatusOK, obs)
}

func (s *server) handleMaintenance(w http.ResponseWriter, r *http.Request, pageName string) {
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), pageName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		windows, err := s.store.ListMaintenance(r.Context(), s.tenant(r), pageName)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		now := s.currentTime()
		out := make([]maintenanceView, 0, len(windows))
		for _, window := range windows {
			out = append(out, maintenanceView{
				ID: window.ID, Components: window.Components,
				From: window.From, To: window.To, Description: window.Description, Active: window.Covers(now),
			})
		}
		s.writeJSONCached(w, r, map[string]any{"page": pageName, "maintenance": out}, page.Visibility == "public")
	case http.MethodPost:
		var req maintenanceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if strings.TrimSpace(req.ID) == "" {
			req.ID = fmt.Sprintf("mw-%d", s.currentTime().UnixNano())
		}
		window := status.Maintenance{
			Version: 1, ID: req.ID, Tenant: s.tenant(r), Page: pageName,
			Components: req.Components, From: req.From, To: req.To, Description: req.Description,
		}
		if err := s.store.PutMaintenance(r.Context(), window); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONStatus(w, http.StatusCreated, maintenanceView{
			ID: window.ID, Components: window.Components,
			From: window.From, To: window.To, Description: window.Description,
			Active: window.Covers(s.currentTime()),
		})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *server) handleCreateUpdate(w http.ResponseWriter, r *http.Request, pageName string) {
	page, _, err := s.store.GetPage(r.Context(), s.tenant(r), pageName)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if page == nil || !s.visible(page) {
		writeError(w, http.StatusNotFound, "page not found")
		return
	}
	var req updateRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	requested := req.Components
	if strings.EqualFold(strings.TrimSpace(req.Source), "sentinel") {
		requested = filterAutomatedComponents(page, requested)
		if len(requested) == 0 {
			writeError(w, http.StatusConflict, "all affected components require human updates")
			return
		}
	}
	now := s.currentTime()
	update := status.Update{
		Version: 1, ID: strings.TrimSpace(req.ID), Tenant: s.tenant(r), Page: pageName,
		Incident: strings.TrimSpace(req.Incident), Status: req.Status, Components: requested,
		Body: strings.TrimSpace(req.Body), Author: s.author(r), Published: req.Publish,
		PublishAt: req.PublishAt,
	}
	if update.ID == "" {
		update.ID = "upd-" + now.Format("20060102T150405.000000000")
	}
	if update.PublishAt.IsZero() {
		update.PublishAt = now
	}
	if update.Published && update.PublishAt.After(now) {
		// Scheduled publish: keep the explicit timestamp.
	}
	update.Body = status.SanitizeMarkdown(update.Body)
	update.Incident = status.SanitizeMarkdown(update.Incident)
	if err := s.store.PutUpdate(r.Context(), update); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.maybeNotify(r.Context(), pageName, update)
	writeJSONStatus(w, http.StatusCreated, updateViewOf(update))
}

func (s *server) handleUpdateRoute(w http.ResponseWriter, r *http.Request, pageName, updateID string, rest []string) {
	update, _, err := s.store.GetUpdate(r.Context(), s.tenant(r), pageName, updateID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if update == nil {
		writeError(w, http.StatusNotFound, "update not found")
		return
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodPut:
		var req updateRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		update.Status = req.Status
		update.Components = req.Components
		update.Body = strings.TrimSpace(req.Body)
		update.Incident = strings.TrimSpace(req.Incident)
		update.Published = req.Publish
		if !req.PublishAt.IsZero() {
			update.PublishAt = req.PublishAt
		}
		update.Author = s.author(r)
		update.Body = status.SanitizeMarkdown(update.Body)
		update.Incident = status.SanitizeMarkdown(update.Incident)
		if err := s.store.PutUpdate(r.Context(), *update); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.maybeNotify(r.Context(), pageName, *update)
		writeJSONStatus(w, http.StatusOK, updateViewOf(*update))
	case len(rest) == 1 && rest[0] == "publish" && r.Method == http.MethodPost:
		update.Published = true
		if update.PublishAt.IsZero() || update.PublishAt.After(s.currentTime()) {
			update.PublishAt = s.currentTime()
		}
		update.Author = s.author(r)
		if err := s.store.PutUpdate(r.Context(), *update); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.maybeNotify(r.Context(), pageName, *update)
		writeJSONStatus(w, http.StatusOK, updateViewOf(*update))
	default:
		http.NotFound(w, r)
	}
}

func filterAutomatedComponents(page *status.Page, requested []string) []string {
	human := map[string]bool{}
	for _, component := range page.Components {
		if component.RequireHuman {
			human[component.ID] = true
		}
	}
	filtered := make([]string, 0, len(requested))
	for _, id := range requested {
		if !human[id] {
			filtered = append(filtered, id)
		}
	}
	return filtered
}

func (s *server) maybeNotify(ctx context.Context, pageName string, update status.Update) {
	if !update.Published || update.PublishAt.After(s.currentTime()) {
		return
	}
	if s.notifier != nil {
		s.enqueueUpdate(ctx, pageName, update)
	}
	if s.mirror != nil {
		go func() {
			mirrorCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := s.mirror.Mirror(mirrorCtx, pageName, update); err != nil {
				log.Printf("status mirror %s: %v", pageName, err)
			}
		}()
	}
}

func (s *server) publishedUpdates(r *http.Request, page string) ([]status.Update, error) {
	updates, err := s.store.ListUpdates(r.Context(), s.tenant(r), page)
	if err != nil {
		return nil, err
	}
	now := s.currentTime()
	out := make([]status.Update, 0, len(updates))
	for _, update := range updates {
		if !update.Published || update.PublishAt.After(now) {
			continue
		}
		out = append(out, update)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].PublishAt.Equal(out[j].PublishAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].PublishAt.After(out[j].PublishAt)
	})
	return out, nil
}

func (s *server) tenant(r *http.Request) string {
	tenant := strings.TrimSpace(r.URL.Query().Get("tenant"))
	if tenant == "" {
		tenant = s.cfg.DefaultTenant
	}
	return tenant
}

func (s *server) author(r *http.Request) string {
	id, _ := authz.IdentityFromContext(r.Context())
	for _, value := range []string{id.Email, id.Subject, id.ClientID} {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return "operator"
}

// visible enforces the internal/public gate.
func (s *server) visible(page *status.Page) bool {
	if page == nil {
		return false
	}
	if page.Visibility == "public" {
		return s.cfg.Public
	}
	return true
}

func (s *server) view(ctx context.Context, page *status.Page) pageView {
	now := s.currentTime()
	view := pageView{ID: page.ID, Name: page.Name, Tenant: page.Tenant, Visibility: page.Visibility, UpdatedAt: page.UpdatedAt}
	windows, _ := s.store.ListMaintenance(ctx, s.tenantFromContext(ctx, page), page.ID)
	active := map[string]bool{}
	for _, window := range windows {
		isActive := window.Covers(now)
		view.Maintenance = append(view.Maintenance, maintenanceView{
			ID: window.ID, Components: window.Components,
			From: window.From, To: window.To, Description: window.Description, Active: isActive,
		})
		if !isActive {
			continue
		}
		if len(window.Components) == 0 {
			active["*"] = true
			continue
		}
		for _, component := range window.Components {
			active[component] = true
		}
	}
	for _, component := range page.Components {
		obs := status.Observations{Maintenance: active["*"] || active[component.ID]}
		if stored, _, err := s.store.GetObservation(ctx, s.tenantFromContext(ctx, page), page.ID, component.ID); err == nil && stored != nil {
			obs.Incident = stored.Incident
			obs.SLOState = stored.SLOState
			obs.ProbeUp = stored.ProbeUp
			obs.PartitionState = stored.PartitionState
			obs.Stale = stored.Stale
		}
		state, _ := status.Derive(component, obs, nil, now)
		view.Components = append(view.Components, componentView{
			ID: component.ID, Name: component.Name, Group: component.Group,
			State: state, Since: now,
		})
	}
	return view
}

func (s *server) tenantFromContext(ctx context.Context, page *status.Page) string {
	if page != nil && strings.TrimSpace(page.Tenant) != "" {
		return page.Tenant
	}
	return "default"
}

func (s *server) writeJSONCached(w http.ResponseWriter, r *http.Request, value any, public bool) {
	body, err := json.Marshal(value)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.setCacheHeaders(w, public, string(body))
	if r.Header.Get("If-None-Match") == w.Header().Get("ETag") {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *server) setCacheHeaders(w http.ResponseWriter, public bool, body string) {
	sum := sha256.Sum256([]byte(body))
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	if public {
		w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=60")
	} else {
		w.Header().Set("Cache-Control", "private, no-store")
	}
}

func updateViewOf(update status.Update) updateView {
	return updateView{
		ID: update.ID, Incident: status.SanitizeMarkdown(update.Incident), Status: update.Status,
		Components: update.Components, Body: status.SanitizeMarkdown(update.Body), Author: update.Author,
		PublishAt: update.PublishAt, Published: update.Published,
	}
}

func writeXMLText(w *strings.Builder, tag, value string) {
	w.WriteString("<" + tag + ">")
	_ = xml.EscapeText(w, []byte(value))
	w.WriteString("</" + tag + ">")
}

func writeJSON(w http.ResponseWriter, value any) {
	writeJSONStatus(w, http.StatusOK, value)
}

func writeJSONStatus(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
