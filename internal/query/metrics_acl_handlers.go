package query

import "net/http"

// handleMetricsAccessPreview reports what the caller may see for metrics. It
// backs the "what can a user see" preview used before enforcement is enabled:
// the reviewer signs in as a user and sees exactly which partitions that user
// would be scoped to.
func (s *Service) handleMetricsAccessPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id := identityFromContext(r.Context())
	resp := map[string]any{
		"subject":      id.Subject,
		"enforced":     false,
		"restricted":   false,
		"unrestricted": true,
		"partitions":   []string{},
	}
	if s.policyGate != nil {
		enforced := s.policyGate.MetricsEnforced()
		resp["enforced"] = enforced
		if enforced {
			partitions, restricted := s.policyGate.VisibleMetricsPartitions(id)
			resp["restricted"] = restricted
			resp["unrestricted"] = !restricted
			if partitions != nil {
				resp["partitions"] = partitions
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}
