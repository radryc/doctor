package query

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxAtlasEvents = 2000

// handleAtlasEvents ingests and serves Atlas PlacementPlan decision timeline
// events so Atlas capacity decisions appear alongside Guardian deployments.
func (s *Service) handleAtlasEvents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		var event map[string]any
		if err := decodeJSONBody(r, &event); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if event == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "event body is required"})
			return
		}
		if _, ok := event["timestamp"]; !ok {
			event["timestamp"] = time.Now().UTC().Format(time.RFC3339)
		}
		if kind, _ := event["kind"].(string); strings.TrimSpace(kind) == "" {
			event["kind"] = "atlas.decision"
		}
		s.atlasEventsMu.Lock()
		s.atlasEventSeq++
		id := s.atlasEventSeq
		event["id"] = id
		event["receivedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
		s.atlasEvents = append(s.atlasEvents, event)
		if len(s.atlasEvents) > maxAtlasEvents {
			s.atlasEvents = s.atlasEvents[len(s.atlasEvents)-maxAtlasEvents:]
		}
		s.atlasEventsMu.Unlock()
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "id": id})
	case http.MethodGet:
		workloadKey := strings.TrimSpace(r.URL.Query().Get("workloadKey"))
		partition := strings.TrimSpace(r.URL.Query().Get("partition"))
		trigger := strings.TrimSpace(r.URL.Query().Get("trigger"))
		limit := 200
		if raw := r.URL.Query().Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > maxAtlasEvents {
			limit = maxAtlasEvents
		}
		s.atlasEventsMu.RLock()
		events := make([]map[string]any, 0, len(s.atlasEvents))
		for _, ev := range s.atlasEvents {
			if workloadKey != "" && !strings.Contains(stringField(ev, "workloadKey"), workloadKey) {
				continue
			}
			if partition != "" {
				wk := stringField(ev, "workloadKey")
				if wk != "" && !strings.Contains(wk, "/"+partition+"/") {
					continue
				}
				if p := stringField(ev, "partition"); p != "" && p != partition {
					continue
				}
			}
			if trigger != "" && stringField(ev, "trigger") != trigger {
				continue
			}
			events = append(events, ev)
		}
		s.atlasEventsMu.RUnlock()
		sort.SliceStable(events, func(i, j int) bool {
			return stringField(events[i], "timestamp") > stringField(events[j], "timestamp")
		})
		if len(events) > limit {
			events = events[:limit]
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

func stringField(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

var _ = json.Marshal
