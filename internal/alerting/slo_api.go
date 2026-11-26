package alerting

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// handleSLOs serves the SLO collection.
func (a *API) handleSLOs(w http.ResponseWriter, r *http.Request) {
	if a.SLOs == nil {
		writeError(w, http.StatusServiceUnavailable, "slo service is not configured")
		return
	}
	tenant, partition := tenantPartition(r)
	identity := a.identity(r)
	switch r.Method {
	case http.MethodGet:
		if !identity.Can(CapSLORead, tenant, partition) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		views, err := a.SLOs.List(r.Context(), tenant, partition)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"slos": views, "returned": len(views)})
	case http.MethodPost:
		if !identity.Can(CapSLOWrite, tenant, partition) {
			writeError(w, http.StatusForbidden, "slo write requires an admin or rule editor")
			return
		}
		var slo SLO
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&slo); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(slo.Tenant) == "" {
			slo.Tenant = tenant
		}
		if strings.TrimSpace(slo.Partition) == "" {
			slo.Partition = partition
		}
		if !identity.Can(CapSLOWrite, slo.Tenant, slo.Partition) {
			writeError(w, http.StatusForbidden, "slo write is not allowed for this partition")
			return
		}
		created, err := a.SLOs.Put(r.Context(), slo)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, created)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleSLORoute serves one SLO and the suggestion sub-resources.
func (a *API) handleSLORoute(w http.ResponseWriter, r *http.Request) {
	if a.SLOs == nil {
		writeError(w, http.StatusServiceUnavailable, "slo service is not configured")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/slos/")
	tenant, partition := tenantPartition(r)
	identity := a.identity(r)

	switch {
	case path == "suggestions":
		a.handleSLOSuggestions(w, r, tenant, partition, identity)
		return
	case path == "suggestions/dismiss":
		a.handleSLODismissSuggestion(w, r, tenant, partition, identity)
		return
	}

	if parts := strings.Split(strings.Trim(path, "/"), "/"); len(parts) == 2 && parts[1] == "series" {
		a.handleSLOSeries(w, r, tenant, partition, parts[0], identity)
		return
	}

	id := strings.Trim(strings.TrimSpace(path), "/")
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if !identity.Can(CapSLORead, tenant, partition) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		view, err := a.SLOs.Get(r.Context(), tenant, partition, id)
		if err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, view)
	case http.MethodPut:
		if !identity.Can(CapSLOWrite, tenant, partition) {
			writeError(w, http.StatusForbidden, "slo write requires an admin or rule editor")
			return
		}
		var slo SLO
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&slo); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		slo.ID = id
		if strings.TrimSpace(slo.Tenant) == "" {
			slo.Tenant = tenant
		}
		if strings.TrimSpace(slo.Partition) == "" {
			slo.Partition = partition
		}
		if !identity.Can(CapSLOWrite, slo.Tenant, slo.Partition) {
			writeError(w, http.StatusForbidden, "slo write is not allowed for this partition")
			return
		}
		updated, err := a.SLOs.Put(r.Context(), slo)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
	case http.MethodDelete:
		if !identity.Can(CapSLOWrite, tenant, partition) {
			writeError(w, http.StatusForbidden, "slo write requires an admin or rule editor")
			return
		}
		if err := a.SLOs.Delete(r.Context(), tenant, partition, id); err != nil {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleSLOSeries returns step-sized buckets for one SLO so the UI can chart
// the day or hour that contributed failures. from/to accept RFC3339 or unix
// seconds; step accepts a Go duration or seconds.
func (a *API) handleSLOSeries(w http.ResponseWriter, r *http.Request, tenant, partition, id string, identity Identity) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !identity.Can(CapSLORead, tenant, partition) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	now := a.now()
	to := now
	if raw := strings.TrimSpace(r.URL.Query().Get("to")); raw != "" {
		parsed, err := parseSLOTime(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid to: "+err.Error())
			return
		}
		to = parsed
	}
	from := to.Add(-24 * time.Hour)
	if raw := strings.TrimSpace(r.URL.Query().Get("from")); raw != "" {
		parsed, err := parseSLOTime(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid from: "+err.Error())
			return
		}
		from = parsed
	}
	if !to.After(from) {
		writeError(w, http.StatusBadRequest, "to must be after from")
		return
	}
	if to.Sub(from) > 90*24*time.Hour {
		writeError(w, http.StatusBadRequest, "range is limited to 90 days")
		return
	}
	step := time.Hour
	if raw := strings.TrimSpace(r.URL.Query().Get("step")); raw != "" {
		parsed, err := parseSLOStep(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid step: "+err.Error())
			return
		}
		step = parsed
	}
	if step < 30*time.Second {
		step = 30 * time.Second
	}
	if step > to.Sub(from) {
		step = to.Sub(from)
	}
	series, err := a.SLOs.Series(r.Context(), tenant, partition, id, from, to, step)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, series)
}

func parseSLOTime(raw string) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC(), nil
	}
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
		return time.UnixMilli(int64(seconds * 1000)).UTC(), nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 or unix seconds")
}

func parseSLOStep(raw string) (time.Duration, error) {
	if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
		return time.Duration(seconds * float64(time.Second)), nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("expected duration (for example 1h) or seconds")
	}
	return parsed, nil
}

func (a *API) handleSLOSuggestions(w http.ResponseWriter, r *http.Request, tenant, partition string, identity Identity) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !identity.Can(CapSLORead, tenant, partition) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	suggestions, err := a.SLOs.Suggestions(r.Context(), tenant, partition)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": suggestions, "returned": len(suggestions)})
}

func (a *API) handleSLODismissSuggestion(w http.ResponseWriter, r *http.Request, tenant, partition string, identity Identity) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var body struct {
		Key       string `json:"key"`
		Tenant    string `json:"tenant"`
		Partition string `json:"partition"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(body.Tenant) == "" {
		body.Tenant = tenant
	}
	if strings.TrimSpace(body.Partition) == "" {
		body.Partition = partition
	}
	if !identity.Can(CapSLOWrite, body.Tenant, body.Partition) {
		writeError(w, http.StatusForbidden, "slo write requires an admin or rule editor")
		return
	}
	if strings.TrimSpace(body.Key) == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}
	if err := a.SLOs.Store.DismissSuggestion(r.Context(), body.Tenant, body.Partition, body.Key); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "dismissed", "key": body.Key})
}
