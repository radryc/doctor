package query

import (
	"net/http"

	"github.com/radryc/monofs/pkg/backup"
)

// handleBackupCatalog serves the RTO/RPO catalog used by the backups UI.
func (s *Service) handleBackupCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"catalog":      backup.Catalog,
		"restoreOrder": backup.RestoreOrder,
	})
}
