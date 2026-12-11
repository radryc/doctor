// Command doctor-status serves a read-only status page (P0-02).
//
// Phase 0 serves stored pages and derives each component's state from an empty
// observation set (unknown) until the Sentinel/probe/SLO wiring lands. Public
// visibility is opt-in via DOCTOR_STATUS_PUBLIC.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/auth"
	"github.com/radryc/doctor/internal/config"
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
	srv := &server{cfg: cfg, store: store}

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
	cfg   config.StatusConfig
	store *status.Store
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/status.json", s.handleAllPages)
	mux.HandleFunc("/status/", s.handlePage)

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
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Tenant     string          `json:"tenant,omitempty"`
	Visibility string          `json:"visibility"`
	Components []componentView `json:"components"`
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
	for i := range pages {
		if !s.visible(&pages[i]) {
			continue
		}
		out = append(out, s.view(&pages[i]))
	}
	writeJSON(w, map[string]any{"pages": out})
}

func (s *server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/status/"), ".json")
	if name == "" {
		writeError(w, http.StatusBadRequest, "page id is required")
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
	writeJSON(w, s.view(page))
}

func (s *server) tenant(r *http.Request) string {
	tenant := strings.TrimSpace(r.URL.Query().Get("tenant"))
	if tenant == "" {
		tenant = s.cfg.DefaultTenant
	}
	return tenant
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

func (s *server) view(page *status.Page) pageView {
	now := time.Now().UTC()
	view := pageView{ID: page.ID, Name: page.Name, Tenant: page.Tenant, Visibility: page.Visibility}
	for _, component := range page.Components {
		state, _ := status.Derive(component, status.Observations{}, nil, now)
		view.Components = append(view.Components, componentView{
			ID: component.ID, Name: component.Name, Group: component.Group,
			State: state, Since: now,
		})
	}
	return view
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
