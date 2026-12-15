package query

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/appobs"
	"github.com/radryc/doctor/internal/rum"
	"github.com/radryc/monofs/pkg/authz"
)

// SetRUM wires RUM ingestion and aggregation.
func (s *Service) SetRUM(store *rum.Store, policy rum.Policy, limiter *rum.Limiter) {
	s.rumStore = store
	s.rumPolicy = policy
	s.rumLimiter = limiter
}

type rumIngestRequest struct {
	Tenant string      `json:"tenant,omitempty"`
	Events []rum.Event `json:"events"`
}

func (s *Service) handleRUMIngest(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if !s.rumPolicy.Allow(origin) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "origin not allowed"})
		return
	}
	if origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.rumStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "RUM is not configured"})
		return
	}
	var req rumIngestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}
	tenant := strings.TrimSpace(req.Tenant)
	if tenant == "" {
		tenant = s.tenantFromRequest(r)
	}
	if !s.rumLimiter.Allow(tenant) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}
	id, err := s.rumStore.Put(r.Context(), tenant, req.Events)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// Browser error events also feed the grouped error-issue store so the
	// Errors UI has deduplicated issues with occurrence counts and status.
	if observer, ok := s.errorStore.(interface {
		Observe(context.Context, string, string, string, string, []appobs.Frame, time.Time) (appobs.Issue, error)
	}); ok {
		for _, event := range req.Events {
			if event.Type != rum.EventError || strings.TrimSpace(event.Partition) == "" || strings.TrimSpace(event.Message) == "" {
				continue
			}
			at := event.Timestamp
			if at.IsZero() {
				at = time.Now().UTC()
			}
			if _, err := observer.Observe(r.Context(), tenant, event.Partition, "web", event.Message, rumStackFrames(event.Stack), at); err != nil {
				log.Printf("rum: observe error issue failed: %v", err)
			}
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "id": id})
}

// rumStackFrames parses a browser stack trace in the common
// "at function (file:line:col)" or "at file:line:col" forms.
func rumStackFrames(stack string) []appobs.Frame {
	var frames []appobs.Frame
	for _, raw := range strings.Split(strings.TrimSpace(stack), "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "at "))
		if line == "" || line == "at" {
			continue
		}
		frame := appobs.Frame{}
		if open := strings.Index(line, " ("); open > 0 && strings.HasSuffix(line, ")") {
			frame.Function = strings.TrimSpace(line[:open])
			line = strings.TrimSpace(line[open+2 : len(line)-1])
		}
		if colon := strings.LastIndex(line, ":"); colon > 0 {
			if n, err := strconv.Atoi(line[colon+1:]); err == nil {
				frame.Line = n
				line = line[:colon]
				if colon2 := strings.LastIndex(line, ":"); colon2 > 0 {
					if _, err := strconv.Atoi(line[colon2+1:]); err == nil {
						line = line[:colon2]
					}
				}
			}
		}
		frame.File = line
		if frame.File != "" || frame.Function != "" {
			frames = append(frames, frame)
		}
	}
	return frames
}

func (s *Service) handleRUMSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if s.rumStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "RUM is not configured"})
		return
	}
	from, to := costRange(r)
	events, err := s.rumStore.List(r.Context(), s.tenantFromRequest(r), from, to)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}
	// RUM is tenant-scoped, but an event that names a partition must respect
	// the same access policy as logs and traces. Events without a partition
	// stay visible to the tenant (backward compatible).
	if s.policyGate != nil && s.policyGate.Enforced() {
		if identity, ok := authz.IdentityFromContext(r.Context()); ok {
			filtered := events[:0]
			for _, event := range events {
				if event.Partition == "" || s.policyGate.CanSeePartition(identity, event.Partition) {
					filtered = append(filtered, event)
				}
			}
			events = filtered
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from": from, "to": to,
		"summary": rum.Summarize(events),
	})
}

func (s *Service) handleRUMSDK(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write([]byte(rumSDK))
}

// rumSDK is the dependency-free browser collector. It respects DNT, keeps a
// session id (never a user id), sends web vitals and JS errors to
// /v1/rum/ingest, and strips query strings before sending URLs.
const rumSDK = `(function () {
  if (navigator.doNotTrack === "1" || window.doNotTrack === "1") return;
  var cfg = window.STRATA_RUM || {};
  var endpoint = cfg.endpoint || "/v1/rum/ingest";
  var tenant = cfg.tenant || "default";
  var partition = cfg.partition || "";
  var queue = [];
  var session = (function () {
    try {
      var id = sessionStorage.getItem("strata.rum.session");
      if (!id) { id = "s-" + Math.random().toString(36).slice(2) + "-" + Date.now().toString(36); sessionStorage.setItem("strata.rum.session", id); }
      return id;
    } catch (e) { return "s-" + Date.now().toString(36); }
  })();
  function clean(url) { try { var u = new URL(url, location.href); return u.origin + u.pathname; } catch (e) { return String(url || "").split("?")[0]; } }
  function push(event) { event.sessionId = session; if (partition) event.partition = partition; event.timestamp = new Date().toISOString(); queue.push(event); }
  function flush() {
    if (!queue.length) return;
    var payload = JSON.stringify({ tenant: tenant, events: queue.splice(0, 50) });
    if (navigator.sendBeacon) { navigator.sendBeacon(endpoint, new Blob([payload], { type: "application/json" })); }
    else { fetch(endpoint, { method: "POST", headers: { "Content-Type": "application/json" }, body: payload, keepalive: true }); }
  }
  push({ type: "page", url: clean(location.href) });
  try {
    new PerformanceObserver(function (list) {
      list.getEntries().forEach(function (entry) { push({ type: "vital", name: "LCP", value: entry.startTime, url: clean(location.href) }); });
    }).observe({ type: "largest-contentful-paint", buffered: true });
    var cls = 0;
    new PerformanceObserver(function (list) {
      list.getEntries().forEach(function (entry) { if (!entry.hadRecentInput) cls += entry.value; });
    }).observe({ type: "layout-shift", buffered: true });
    // INP: the longest interaction, reported on hide so the page is not
    // penalised while it is still open.
    var inp = 0;
    try {
      new PerformanceObserver(function (list) {
        list.getEntries().forEach(function (entry) { if (entry.duration > inp) inp = entry.duration; });
      }).observe({ type: "event", durationThreshold: 40, buffered: true });
    } catch (e) {}
    // FCP and TTFB give the waterfall a start.
    new PerformanceObserver(function (list) {
      list.getEntries().forEach(function (entry) {
        if (entry.name === "first-contentful-paint") push({ type: "vital", name: "FCP", value: entry.startTime, url: clean(location.href) });
      });
    }).observe({ type: "paint", buffered: true });
    var nav = performance.getEntriesByType && performance.getEntriesByType("navigation")[0];
    if (nav) push({ type: "vital", name: "TTFB", value: nav.responseStart, url: clean(location.href) });
    // Resource timing: counts and durations by initiator, capped so one page
    // cannot flood the batch.
    var resources = 0;
    try {
      new PerformanceObserver(function (list) {
        list.getEntries().forEach(function (entry) {
          if (resources++ >= 50) return;
          push({ type: "resource", name: entry.initiatorType || "other", value: entry.duration, url: clean(entry.name) });
        });
      }).observe({ type: "resource", buffered: true });
    } catch (e) {}
    window.addEventListener("visibilitychange", function () {
      if (document.visibilityState === "hidden") {
        push({ type: "vital", name: "CLS", value: cls, url: clean(location.href) });
        if (inp > 0) push({ type: "vital", name: "INP", value: inp, url: clean(location.href) });
        flush();
      }
    });
  } catch (e) {}
  window.addEventListener("error", function (event) {
    push({ type: "error", url: clean(location.href), message: String(event.message || "error"), stack: event.error && event.error.stack ? String(event.error.stack) : "", traceparent: event.traceparent || "" });
    flush();
  });
  window.addEventListener("unhandledrejection", function (event) {
    push({ type: "error", url: clean(location.href), message: String(event.reason && event.reason.message || event.reason || "unhandled rejection") });
    flush();
  });
  setInterval(flush, 15000);
  window.addEventListener("pagehide", flush);
})();`
