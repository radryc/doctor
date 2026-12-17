package query

import "net/http"

// handleMetricsAccessPreview reports what the caller may see for metrics. It
// backs the "what can a user see" preview used before enforcement is enabled:
// the reviewer signs in as a user and sees exactly which partitions that user
// would be scoped to.
// requireMetricsACL closes the legacy always-visible path: when the metrics
// ACL is enforced without any policy source, metrics reads fail closed instead
// of falling back to "every partition is visible".
func (s *Service) requireMetricsACL(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.metricsDenyAll {
			id := identityFromContext(r.Context())
			if !s.operationalAuthorizer().IsAdmin(id) {
				writeJSON(w, http.StatusForbidden, map[string]string{
					"error": "metrics access control is enforced but no policy is configured",
				})
				return
			}
		}
		next(w, r)
	}
}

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
	if s.metricsDenyAll {
		resp["enforced"] = true
		if s.operationalAuthorizer().IsAdmin(id) || s.operationalAuthorizer().Unrestricted() {
			// Fail-closed applies to ordinary identities; admins/operators
			// retain unrestricted metrics access even without a loaded policy.
			resp["restricted"] = false
			resp["unrestricted"] = true
		} else {
			resp["restricted"] = true
			resp["unrestricted"] = false
		}
		writeJSON(w, http.StatusOK, resp)
		return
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
	} else if !s.operationalAuthorizer().Unrestricted() && !s.operationalAuthorizer().IsAdmin(id) {
		// No policy is configured and operational authorization is fail-closed
		// by default: report that state instead of advertising unrestricted
		// access.
		resp["enforced"] = true
		resp["restricted"] = true
		resp["unrestricted"] = false
	}
	writeJSON(w, http.StatusOK, resp)
}
