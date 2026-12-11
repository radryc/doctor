// Command doctor-oncall resolves who is on call for a schedule.
//
// Phase 0 is read-only: it serves GET endpoints for schedules, overrides,
// escalation policies, and the current responder. Mutations and the escalation
// timer engine ship in later phases behind the same API surface.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/auth"
	"github.com/radryc/doctor/internal/config"
	"github.com/radryc/doctor/internal/oncall"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
	"github.com/radryc/doctor/internal/telemetry"
	"github.com/radryc/doctor/internal/tlsconfig"
	"github.com/radryc/monofs/pkg/authz"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg := config.LoadOnCall("doctor-oncall")
	if !cfg.Enabled {
		log.Fatal("doctor-oncall is disabled (DOCTOR_ONCALL_ENABLED=false)")
	}
	if _, err := tlsconfig.Load(); err != nil {
		log.Fatalf("load STRATA_TLS_* configuration: %v", err)
	}
	telemetryCfg, err := telemetry.LoadConfig("doctor-oncall")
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
	heartbeat, err := telemetry.RegisterComponentHeartbeat("doctor.oncall")
	if err != nil {
		log.Fatal(err)
	}
	if heartbeat != nil {
		defer func() { _ = heartbeat.Unregister() }()
	}
	if strings.TrimSpace(cfg.MonoFSAddr) == "" {
		log.Fatal("DOCTOR_ONCALL_MONOFS_ADDR (or DOCTOR_MONOFS_LOGENGINE_ADDR) is required")
	}
	if strings.TrimSpace(cfg.MonoFSToken) == "" {
		log.Fatal("DOCTOR_ONCALL_MONOFS_TOKEN (or DOCTOR_MONOFS_TOKEN) is required")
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

	store := oncall.NewStore(files, cfg.MonoFSToken, cfg.StoreRoot)
	fallback := &oncall.StaticResolver{User: cfg.StaticUser}
	resolver, err := oncall.NewResolver(cfg.Provider, store, oncall.ResolverConfig{
		StaticUser: cfg.StaticUser,
		GoAlert: oncall.ProviderOptions{
			BaseURL: cfg.GoAlertBaseURL, Token: cfg.GoAlertToken,
			Timeout: cfg.ProviderTimeout, Fallback: fallback,
		},
		FCB: oncall.ProviderOptions{
			BaseURL: cfg.FCBBaseURL, Token: cfg.FCBToken,
			Timeout: cfg.ProviderTimeout, Fallback: fallback,
		},
		PagerDuty: oncall.ProviderOptions{
			BaseURL: cfg.PagerDutyBaseURL, Token: cfg.PagerDutyToken,
			Timeout: cfg.ProviderTimeout, Fallback: fallback,
		},
	})
	if err != nil {
		log.Fatalf("select on-call provider: %v", err)
	}

	timers := oncall.NewMonoFSTimerStore(files, cfg.MonoFSToken, cfg.StoreRoot)
	engine := &oncall.Engine{
		Timers:     timers,
		Policies:   store,
		Resolver:   resolver,
		Pager:      oncall.PagerFunc(pagerLog),
		MaxRepeats: 10,
		Logger:     log.Default(),
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n, err := engine.Scan(ctx); err != nil {
					log.Printf("oncall: scan: %v", err)
				} else if n > 0 {
					log.Printf("oncall: fired %d escalation steps", n)
				}
			}
		}
	}()

	srv := &server{cfg: cfg, store: store, resolver: resolver, engine: engine}
	handler := srv.handler()

	httpServer := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	log.Printf("doctor-oncall listening on %s (provider=%s root=%s)", cfg.HTTPAddr, resolver.Name(), cfg.StoreRoot)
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
	cfg      config.OnCallConfig
	store    *oncall.Store
	resolver oncall.Resolver
	engine   *oncall.Engine
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/v1/meta", s.handleMeta)
	mux.HandleFunc("/v1/oncall/resolve", s.handleResolve)
	mux.HandleFunc("/v1/oncall/schedules", s.handleSchedules)
	mux.HandleFunc("/v1/oncall/schedules/", s.handleSchedule)
	mux.HandleFunc("/v1/oncall/overrides", s.handleOverrides)
	mux.HandleFunc("/v1/oncall/escalations", s.handleEscalations)
	mux.HandleFunc("/v1/oncall/escalations/", s.handleEscalation)
	mux.HandleFunc("/v1/oncall/ack/", s.handleAck)
	mux.HandleFunc("/v1/oncall/trigger", s.handleTrigger)

	verifiers := make([]authz.TokenVerifier, 0, 1)
	if strings.TrimSpace(s.cfg.ServiceToken) != "" {
		verifier := authz.NewStaticTokenVerifier()
		verifier.Add(s.cfg.ServiceToken, authz.Identity{
			Subject:  "doctor-oncall",
			ClientID: "doctor-oncall",
			Groups:   []string{"oncall"},
		})
		verifiers = append(verifiers, verifier)
	}
	require := s.cfg.AuthRequire && len(verifiers) > 0
	return auth.NewMiddleware(authz.NewChainVerifier(verifiers...), require, []string{"/healthz", "/metrics"}, log.Default()).Wrap(mux)
}

func (s *server) handleMeta(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, map[string]string{
		"component":  "doctor-oncall",
		"provider":   s.resolver.Name(),
		"runbookUrl": s.cfg.RunbookURL,
	})
}

func (s *server) handleResolve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	at := time.Now().UTC()
	if raw := strings.TrimSpace(r.URL.Query().Get("at")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid at (want RFC3339)")
			return
		}
		at = parsed
	}
	res, err := s.resolver.Resolve(r.Context(), oncall.Request{
		Tenant:    tenant,
		Partition: partition,
		Schedule:  strings.TrimSpace(r.URL.Query().Get("schedule")),
		At:        at,
	})
	if err != nil {
		writeResolveError(w, err)
		return
	}
	writeJSON(w, res)
}

func (s *server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	list, err := s.store.ListSchedules(r.Context(), tenant, partition)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"schedules": list})
}

func (s *server) handleSchedule(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	id := strings.TrimPrefix(r.URL.Path, "/v1/oncall/schedules/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "schedule id is required")
		return
	}
	sched, _, err := s.store.GetSchedule(r.Context(), tenant, partition, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if sched == nil {
		writeError(w, http.StatusNotFound, "schedule not found")
		return
	}
	writeJSON(w, sched)
}

func (s *server) handleOverrides(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	list, err := s.store.ListOverrides(r.Context(), tenant, partition)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Optional window filter: from/to inclusive of any overlapping override.
	if raw := strings.TrimSpace(r.URL.Query().Get("from")); raw != "" {
		if from, err := time.Parse(time.RFC3339, raw); err == nil {
			filtered := list[:0]
			for _, ov := range list {
				if ov.To.After(from) {
					filtered = append(filtered, ov)
				}
			}
			list = filtered
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("to")); raw != "" {
		if to, err := time.Parse(time.RFC3339, raw); err == nil {
			filtered := list[:0]
			for _, ov := range list {
				if ov.From.Before(to) {
					filtered = append(filtered, ov)
				}
			}
			list = filtered
		}
	}
	writeJSON(w, map[string]any{"overrides": list})
}

func (s *server) handleEscalations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	list, err := s.store.ListEscalations(r.Context(), tenant, partition)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"escalations": list})
}

func (s *server) handleEscalation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tenant, partition := s.scope(r)
	id := strings.TrimPrefix(r.URL.Path, "/v1/oncall/escalations/")
	if id == "" {
		writeError(w, http.StatusBadRequest, "escalation id is required")
		return
	}
	policy, _, err := s.store.GetEscalation(r.Context(), tenant, partition, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if policy == nil {
		writeError(w, http.StatusNotFound, "escalation not found")
		return
	}
	writeJSON(w, policy)
}

func pagerLog(_ context.Context, req oncall.PageRequest) error {
	log.Printf("oncall: page policy=%s partition=%s alert=%s step=%d user=%q notify=%v",
		req.PolicyID, req.Partition, req.AlertFingerprint, req.Step, req.ResolvedUser, req.Target.Notify)
	return nil
}

func (s *server) handleAck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.engine == nil {
		writeError(w, http.StatusServiceUnavailable, "escalation engine unavailable")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	if s.cfg.AckSecret != "" {
		signature := r.Header.Get("X-Doctor-Signature")
		if signature == "" {
			signature = r.Header.Get("X-Signature")
		}
		if !oncall.VerifyHMAC(s.cfg.AckSecret, body, signature) {
			writeError(w, http.StatusUnauthorized, "invalid signature")
			return
		}
	}
	payload, err := oncall.ParseAck(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	fingerprint := strings.TrimPrefix(r.URL.Path, "/v1/oncall/ack/")
	if fingerprint == "" {
		fingerprint = payload.Fingerprint
	}
	tenant, partition := s.scope(r)
	var ackErr error
	switch payload.Action {
	case "resolve":
		ackErr = s.engine.Resolve(r.Context(), tenant, partition, fingerprint)
	case "silence":
		ackErr = s.engine.Silence(r.Context(), tenant, partition, fingerprint)
	default:
		ackErr = s.engine.Ack(r.Context(), tenant, partition, fingerprint, payload.Actor)
	}
	if ackErr != nil {
		writeResolveError(w, ackErr)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "fingerprint": fingerprint, "action": payload.Action})
}

func (s *server) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.engine == nil {
		writeError(w, http.StatusServiceUnavailable, "escalation engine unavailable")
		return
	}
	var body struct {
		Tenant      string            `json:"tenant"`
		Partition   string            `json:"partition"`
		Policy      string            `json:"policy"`
		Fingerprint string            `json:"fingerprint"`
		Severity    string            `json:"severity"`
		Labels      map[string]string `json:"labels"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "decode body: "+err.Error())
		return
	}
	tenant := strings.TrimSpace(body.Tenant)
	if tenant == "" {
		tenant = s.cfg.DefaultTenant
	}
	policy, err := s.store.GetPolicy(r.Context(), tenant, body.Partition, body.Policy)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if policy == nil {
		writeError(w, http.StatusNotFound, "policy not found")
		return
	}
	esc, err := s.engine.Start(r.Context(), *policy, oncall.AlertRef{
		Tenant: tenant, Partition: body.Partition,
		Fingerprint: body.Fingerprint, Severity: body.Severity, Labels: body.Labels,
	})
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, esc)
}

func (s *server) scope(r *http.Request) (tenant, partition string) {
	tenant = strings.TrimSpace(r.URL.Query().Get("tenant"))
	if tenant == "" {
		tenant = s.cfg.DefaultTenant
	}
	partition = strings.TrimSpace(r.URL.Query().Get("partition"))
	return tenant, partition
}

func writeResolveError(w http.ResponseWriter, err error) {
	if errors.Is(err, oncall.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
