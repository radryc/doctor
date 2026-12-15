package query

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/appobs"
	"github.com/radryc/doctor/internal/otlp"
	v1 "github.com/radryc/doctor/internal/otlp/profilesv1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// handleProfileOTLP accepts an OTLP profiles export (protobuf or JSON) and
// writes each profile as a pprof chunk. This is the "profiles writer" leg of
// P0-07: the OTLP profiles protocol is still alpha, so both wire formats are
// accepted and the dictionary is expanded into standard pprof.
func (s *Service) handleProfileOTLP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read body: " + err.Error()})
		return
	}
	var export v1.ProfilesData
	if strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") {
		if err := protojson.Unmarshal(body, &export); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid OTLP profiles JSON: " + err.Error()})
			return
		}
	} else if err := proto.Unmarshal(body, &export); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid OTLP profiles protobuf: " + err.Error()})
		return
	}
	tenant := strings.TrimSpace(requestParam(r, "tenant"))
	if tenant == "" {
		tenant = s.tenantFromRequest(r)
	}
	chunks, err := otlp.ConvertProfiles(&export, tenant, time.Now().UTC())
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if len(chunks) > 100 {
		chunks = chunks[:100]
	}
	stored := 0
	for _, chunk := range chunks {
		rec := appobs.ProfileRecord{
			Tenant: chunk.Tenant, Partition: chunk.Partition,
			Meta: appobs.ProfileMeta{
				Service: chunk.Service, Version: chunk.Version, Pod: chunk.Pod,
				Type: chunk.Type, At: chunk.At,
			},
		}
		if err := s.profileStore.Put(r.Context(), rec, chunk.Pprof); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		stored++
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "profiles": stored})
}
