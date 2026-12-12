package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestCostBudgetAndForecast(t *testing.T) {
	dir := t.TempDir()
	rowsPath := filepath.Join(dir, "rows.json")
	rulesPath := filepath.Join(dir, "rules.yaml")
	budgetsPath := filepath.Join(dir, "budgets.yaml")
	if err := os.WriteFile(rulesPath, []byte(rulesFixture), 0o644); err != nil {
		t.Fatal(err)
	}
	rows := `[{"billingAccount":"123","service":"EC2","resourceId":"i-1","usageStart":"2026-12-01T00:00:00Z","cost":1.5,"currency":"USD","tags":{"partition":"payments"}},
	{"billingAccount":"123","service":"S3","resourceId":"b-1","usageStart":"2026-12-02T00:00:00Z","cost":2.5,"currency":"USD","tags":{"partition":"payments"}}]`
	if err := os.WriteFile(rowsPath, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(budgetsPath, []byte("budgets:\n  - id: payments\n    partition: payments\n    amount: 10\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := realMain([]string{"budget", "--rows", rowsPath, "--rules", rulesPath, "--budgets", budgetsPath, "--format", "json"}, &out, &errOut); code != 0 {
		t.Fatalf("budget code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"percent":40`) || !strings.Contains(out.String(), `"id":"payments"`) {
		t.Fatalf("budget out=%s", out.String())
	}
	out.Reset()
	// Forecast needs historical days relative to now; inject them directly.
	var decoded []map[string]any
	if err := json.Unmarshal([]byte(rows), &decoded); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	future := []map[string]any{}
	for i := 0; i < 10; i++ {
		future = append(future, map[string]any{
			"billingAccount": "123", "service": "EC2", "resourceId": "i-1",
			"usageStart": now.AddDate(0, 0, -i).Format(time.RFC3339),
			"cost":       3.0, "currency": "USD", "tags": map[string]string{"partition": "payments"},
		})
	}
	data, _ := json.Marshal(future)
	if err := os.WriteFile(rowsPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := realMain([]string{"forecast", "--rows", rowsPath, "--format", "json"}, &out, &errOut); code != 0 {
		t.Fatalf("forecast code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"next30"`) {
		t.Fatalf("forecast out=%s", out.String())
	}
}

func TestCostRightsize(t *testing.T) {
	dir := t.TempDir()
	usage := filepath.Join(dir, "usage.json")
	body := `[{"partition":"payments","workload":"api","cpuRequestMilli":2000,"cpuP95Milli":400,"memRequestBytes":4294967296,"memP95Bytes":536870912}]`
	if err := os.WriteFile(usage, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	proposalDir := filepath.Join(dir, "proposals")
	if code := realMain([]string{"rightsize", "--usage", usage, "--format", "json", "--proposal-dir", proposalDir}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, errOut.String())
	}
	proposals, err := os.ReadDir(proposalDir)
	if err != nil || len(proposals) != 1 {
		t.Fatalf("proposals=%v err=%v", proposals, err)
	}
	data, _ := os.ReadFile(filepath.Join(proposalDir, proposals[0].Name()))
	if !strings.Contains(string(data), "kind: ChangeProposal") || !strings.Contains(string(data), "approval: required") {
		t.Fatalf("proposal = %s", data)
	}
	if !strings.Contains(out.String(), `"workload":"api"`) || !strings.Contains(out.String(), `"monthlySavingsUsd"`) {
		t.Fatalf("out=%s", out.String())
	}
}

func TestCostPublish(t *testing.T) {
	var auth string
	var batch map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&batch)
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	dir := t.TempDir()
	rowsPath := filepath.Join(dir, "rows.json")
	rows := `[{"service":"EC2","usageStart":"2026-12-01T00:00:00Z","cost":1.5,"currency":"USD","tags":{"partition":"payments"}}]`
	if err := os.WriteFile(rowsPath, []byte(rows), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := realMain([]string{"publish", "--rows", rowsPath, "--period", "2026-12-01", "--url", server.URL, "--token", "tok"}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, errOut.String())
	}
	if auth != "Bearer tok" || batch["period"] != "2026-12-01" {
		t.Fatalf("auth=%q batch=%+v", auth, batch)
	}
	if !strings.Contains(out.String(), "published 1 rows") {
		t.Fatalf("out=%s", out.String())
	}
}

func TestCostNormalizeGCP(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gcp.csv")
	body := `billing_account_id,service.description,sku.id,sku.description,usage_start_time,usage_end_time,project.id,location.region,cost,currency,labels
ABC,Compute Engine,sku-1,N1,2026-12-01T00:00:00Z,2026-12-02T00:00:00Z,payments,us-central1,4.50,USD,"[{""key"":""partition"",""value"":""payments""}]"
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := realMain([]string{"normalize", "--file", path, "--provider", "gcp", "--format", "json"}, &out, &errOut); code != 0 {
		// normalize does not have --format; retry without it.
		out.Reset()
		if code := realMain([]string{"normalize", "--file", path, "--provider", "gcp"}, &out, &errOut); code != 0 {
			t.Fatalf("code=%d stderr=%s", code, errOut.String())
		}
	}
	if !strings.Contains(out.String(), `"provider": "gcp"`) || !strings.Contains(out.String(), `"team"`) && !strings.Contains(out.String(), `"partition"`) {
		t.Fatalf("out=%s", out.String())
	}
}

func TestCostBudgetAlerts(t *testing.T) {
	var payload struct {
		Alerts []struct {
			Status      string            `json:"status"`
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"alerts"`
	}
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&payload)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	dir := t.TempDir()
	rowsPath := filepath.Join(dir, "rows.json")
	rulesPath := filepath.Join(dir, "rules.yaml")
	budgetsPath := filepath.Join(dir, "budgets.yaml")
	os.WriteFile(rulesPath, []byte(rulesFixture), 0o644)
	os.WriteFile(rowsPath, []byte(`[{"service":"EC2","usageStart":"2026-12-01T00:00:00Z","cost":9,"currency":"USD","tags":{"partition":"payments"}}]`), 0o644)
	os.WriteFile(budgetsPath, []byte("budgets:\n  - id: payments\n    partition: payments\n    amount: 10\n    owner: finance\n"), 0o644)
	var out, errOut bytes.Buffer
	if code := realMain([]string{"budget", "--rows", rowsPath, "--rules", rulesPath, "--budgets", budgetsPath,
		"--sentinel-url", server.URL, "--token", "tok"}, &out, &errOut); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, errOut.String())
	}
	if auth != "Bearer tok" || len(payload.Alerts) != 1 {
		t.Fatalf("auth=%q alerts=%+v", auth, payload.Alerts)
	}
	if payload.Alerts[0].Status != "firing" || payload.Alerts[0].Labels["severity"] != "warning" || payload.Alerts[0].Labels["threshold"] != "80" {
		t.Fatalf("alert = %+v", payload.Alerts[0])
	}
	if !strings.Contains(payload.Alerts[0].Annotations["summary"], "90.0%") {
		t.Fatalf("summary = %s", payload.Alerts[0].Annotations["summary"])
	}
}
