package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const curFixture = `bill/BillingAccountId,lineItem/UnblendedCost,lineItem/UsageStartDate,lineItem/UsageEndDate,product/ProductName,lineItem/ResourceId,lineItem/UsageType,product/region,lineItem/CurrencyCode,lineItem/LineItemType,resourceTags/user/partition
123,1.50,2026-01-01T00:00:00Z,2026-01-02T00:00:00Z,Amazon EC2,i-1,BoxUsage,us-east-1,USD,Usage,payments
123,2.25,2026-01-01T00:00:00Z,2026-01-02T00:00:00Z,Amazon S3,b-1,TimedStorage,us-east-1,USD,Usage,
`

const rulesFixture = `
rules:
  - match:
      tag: partition
    allocate:
      by: tag
      key: partition
`

func TestCostNormalizeAllocateExport(t *testing.T) {
	dir := t.TempDir()
	curPath := filepath.Join(dir, "cur.csv")
	rowsPath := filepath.Join(dir, "rows.json")
	rulesPath := filepath.Join(dir, "rules.yaml")
	exportPath := filepath.Join(dir, "showback.csv")
	if err := os.WriteFile(curPath, []byte(curFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rulesPath, []byte(rulesFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := realMain([]string{"normalize", "--file", curPath, "--out", rowsPath}, &out, &errOut); code != 0 {
		t.Fatalf("normalize code=%d stderr=%s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := realMain([]string{"allocate", "--rows", rowsPath, "--rules", rulesPath, "--format", "table"}, &out, &errOut); code != 0 {
		t.Fatalf("allocate code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "payments") || !strings.Contains(out.String(), "40.0%") {
		t.Fatalf("allocate out=%s", out.String())
	}
	out.Reset()
	if code := realMain([]string{"summary", "--rows", rowsPath, "--rules", rulesPath, "--format", "json"}, &out, &errOut); code != 0 {
		t.Fatalf("summary code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"payments":1.5`) || !strings.Contains(out.String(), `"__untagged__":2.25`) {
		t.Fatalf("summary out=%s", out.String())
	}
	out.Reset()
	if code := realMain([]string{"export", "--rows", rowsPath, "--rules", rulesPath, "--out", exportPath}, &out, &errOut); code != 0 {
		t.Fatalf("export code=%d stderr=%s", code, errOut.String())
	}
	data, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "partition,billingAccount") || !strings.Contains(string(data), "payments") {
		t.Fatalf("export = %s", data)
	}
}
