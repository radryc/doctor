package cost

import (
	"strings"
	"testing"
)

const gcpCSV = `billing_account_id,service.description,sku.id,sku.description,usage_start_time,usage_end_time,project.id,location.region,cost,currency,labels
ABC-123,Compute Engine,sku-1,N1 Preemptible,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,payments,us-central1,4.50,USD,"[{""key"":""partition"",""value"":""payments""},{""key"":""team"",""value"":""core""}]"
ABC-123,Cloud Storage,sku-2,Standard,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,web,us-east1,1.25,USD,""
`

func TestParseGCPCSV(t *testing.T) {
	rows, err := ParseGCPCSV(strings.NewReader(gcpCSV))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].Provider != "gcp" || rows[0].Service != "Compute Engine" || rows[0].Cost != 4.5 {
		t.Fatalf("row0 = %+v", rows[0])
	}
	if rows[0].Tags["partition"] != "payments" || rows[0].Tags["team"] != "core" {
		t.Fatalf("tags = %+v", rows[0].Tags)
	}
	if rows[1].Tags["partition"] != "web" {
		t.Fatalf("fallback partition = %+v", rows[1].Tags)
	}
	if rows[0].UsageStart.IsZero() || rows[0].Currency != "USD" {
		t.Fatalf("row0 = %+v", rows[0])
	}
}
