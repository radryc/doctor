package query

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBackupCatalog(t *testing.T) {
	svc := &Service{}
	rec := httptest.NewRecorder()
	svc.handleBackupCatalog(rec, httptest.NewRequest(http.MethodGet, "/v1/backup/catalog", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	var out struct {
		Catalog []struct {
			Component string `json:"component"`
			RPO       int64  `json:"rpo"`
			RTO       int64  `json:"rto"`
		} `json:"catalog"`
		RestoreOrder []string `json:"restoreOrder"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Catalog) == 0 || out.Catalog[0].Component == "" {
		t.Fatalf("catalog = %+v", out.Catalog)
	}
	if len(out.RestoreOrder) == 0 {
		t.Fatal("restore order is empty")
	}
}
