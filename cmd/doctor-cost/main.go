// Command doctor-cost normalizes AWS CUR exports and runs the showback
// allocation engine.
package main

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/cost"
	"gopkg.in/yaml.v3"
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout, os.Stderr))
}

func realMain(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "normalize":
		return normalizeCommand(args[1:], stdout, stderr)
	case "allocate":
		return allocateCommand(args[1:], stdout, stderr)
	case "summary":
		return summaryCommand(args[1:], stdout, stderr)
	case "export":
		return exportCommand(args[1:], stdout, stderr)
	case "budget":
		return budgetCommand(args[1:], stdout, stderr)
	case "forecast":
		return forecastCommand(args[1:], stdout, stderr)
	case "rightsize":
		return rightsizeCommand(args[1:], stdout, stderr)
	case "anomaly":
		return anomalyCommand(args[1:], stdout, stderr)
	case "merge":
		return mergeCommand(args[1:], stdout, stderr)
	case "publish":
		return publishCommand(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage:
  doctor-cost normalize --file cur.csv [--out rows.json]
  doctor-cost allocate --rows rows.json --rules rules.yaml [--format json|table]
  doctor-cost summary --rows rows.json --rules rules.yaml [--format json|table]
  doctor-cost export --rows rows.json --rules rules.yaml --out showback.csv
  doctor-cost budget --rows rows.json --rules rules.yaml --budgets budgets.yaml [--format json|table]
  doctor-cost forecast --rows rows.json [--format json|table]
  doctor-cost rightsize --usage usage.json [--cpu-price 0.03] [--mem-price 0.004] [--format json|table]
  doctor-cost anomaly --rows rows.json [--z 3] [--min-days 3]
      [--suppress 2026-12-01..2026-12-03,...] [--sentinel-url URL] [--format json|table]
  doctor-cost merge --file rows-a.json --file rows-b.json [--out merged.json]
  doctor-cost publish --rows rows.json --period 2026-12-01 --url http://doctor-query:18080 [--tenant default] [--token T]
`)
}

func normalizeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("normalize", flag.ContinueOnError)
	flags.SetOutput(stderr)
	file := flags.String("file", "", "billing CSV (required)")
	provider := flags.String("provider", "aws", "aws|gcp")
	out := flags.String("out", "", "output JSON file (default stdout)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *file == "" {
		fmt.Fprintln(stderr, "--file is required")
		return 2
	}
	f, err := os.Open(*file)
	if err != nil {
		fmt.Fprintf(stderr, "open CUR: %v\n", err)
		return 1
	}
	defer f.Close()
	var rows []cost.Row
	switch strings.ToLower(strings.TrimSpace(*provider)) {
	case "", "aws", "cur":
		rows, err = cost.ParseCURCSV(f)
	case "gcp", "google":
		rows, err = cost.ParseGCPCSV(f)
	default:
		fmt.Fprintf(stderr, "unsupported provider %q (aws|gcp)\n", *provider)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "normalize: %v\n", err)
		return 1
	}
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "encode rows: %v\n", err)
		return 1
	}
	if *out == "" {
		_, _ = stdout.Write(append(data, '\n'))
		return 0
	}
	if err := os.WriteFile(*out, append(data, '\n'), 0o600); err != nil {
		fmt.Fprintf(stderr, "write rows: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "normalized %d rows to %s\n", len(rows), *out)
	return 0
}

func allocateCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("allocate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	rulesPath := flags.String("rules", "", "allocation rules YAML (required)")
	format := flags.String("format", "json", "json|table")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	rows, rules, code := loadInputs(*rowsPath, *rulesPath, stderr)
	if code != 0 {
		return code
	}
	allocated, coverage := cost.AllocateRows(rows, rules)
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"allocated": allocated, "coverage": coverage})
		return 0
	}
	fmt.Fprintf(stdout, "%-24s %-12s %-10s %s\n", "PARTITION", "AMOUNT", "CURRENCY", "SOURCE")
	for _, item := range allocated {
		fmt.Fprintf(stdout, "%-24s %-12.2f %-10s %s\n", item.Partition, item.Amount, item.Row.Currency, item.Row.ResourceID)
	}
	fmt.Fprintf(stdout, "coverage: %.1f%% (%0.2f allocated, %0.2f untagged)\n", coverage.Ratio*100, coverage.Allocated, coverage.Untagged)
	return 0
}

func summaryCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("summary", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	rulesPath := flags.String("rules", "", "allocation rules YAML (required)")
	format := flags.String("format", "json", "json|table")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	rows, rules, code := loadInputs(*rowsPath, *rulesPath, stderr)
	if code != 0 {
		return code
	}
	allocated, coverage := cost.AllocateRows(rows, rules)
	totals := map[string]float64{}
	currencies := map[string]string{}
	for _, item := range allocated {
		totals[item.Partition] += item.Amount
		currencies[item.Partition] = item.Row.Currency
	}
	names := make([]string, 0, len(totals))
	for name := range totals {
		names = append(names, name)
	}
	sort.Strings(names)
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"totals": totals, "coverage": coverage})
		return 0
	}
	fmt.Fprintf(stdout, "%-24s %-12s %s\n", "PARTITION", "AMOUNT", "CURRENCY")
	for _, name := range names {
		fmt.Fprintf(stdout, "%-24s %-12.2f %s\n", name, totals[name], currencies[name])
	}
	fmt.Fprintf(stdout, "coverage: %.1f%%\n", coverage.Ratio*100)
	return 0
}

func exportCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	rulesPath := flags.String("rules", "", "allocation rules YAML (required)")
	out := flags.String("out", "-", "CSV output file (default stdout)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	rows, rules, code := loadInputs(*rowsPath, *rulesPath, stderr)
	if code != 0 {
		return code
	}
	allocated, _ := cost.AllocateRows(rows, rules)
	target := stdout
	var file *os.File
	if *out != "-" {
		var err error
		file, err = os.Create(*out)
		if err != nil {
			fmt.Fprintf(stderr, "create export: %v\n", err)
			return 1
		}
		defer file.Close()
		target = file
	}
	writer := csv.NewWriter(target)
	_ = writer.Write([]string{"partition", "billingAccount", "provider", "service", "resourceId", "region", "usageStart", "usageEnd", "chargeType", "amount", "currency"})
	for _, item := range allocated {
		_ = writer.Write([]string{
			item.Partition, item.Row.BillingAccount, item.Row.Provider, item.Row.Service,
			item.Row.ResourceID, item.Row.Region,
			item.Row.UsageStart.Format(time.RFC3339), item.Row.UsageEnd.Format(time.RFC3339),
			item.Row.ChargeType, fmt.Sprintf("%.6f", item.Amount), item.Row.Currency,
		})
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		fmt.Fprintf(stderr, "write export: %v\n", err)
		return 1
	}
	if *out != "-" {
		fmt.Fprintf(stdout, "exported %d rows to %s\n", len(allocated), *out)
	}
	return 0
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func loadRowsFile(path string) ([]cost.Row, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var rows []cost.Row
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func anomalyCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("anomaly", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	z := flags.Float64("z", 3, "robust z-score threshold")
	minDays := flags.Int("min-days", 3, "minimum same-weekday samples")
	suppress := flags.String("suppress", "", "comma-separated date ranges to ignore (deploys, experiments)")
	format := flags.String("format", "table", "table|json")
	sentinelURL := flags.String("sentinel-url", "", "doctor-sentinel base URL; posts an Alertmanager alert per anomaly")
	token := flags.String("token", os.Getenv("DOCTOR_SENTINEL_TOKEN"), "bearer token for doctor-sentinel")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *rowsPath == "" {
		fmt.Fprintln(stderr, "--rows is required")
		return 2
	}
	rows, err := loadRowsFile(*rowsPath)
	if err != nil {
		fmt.Fprintf(stderr, "load rows: %v\n", err)
		return 1
	}
	ranges, err := cost.ParseSuppressRanges(*suppress)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	anomalies, err := cost.DetectAnomalies(rows, cost.AnomalyOptions{Z: *z, MinDays: *minDays, Suppress: ranges})
	if err != nil {
		fmt.Fprintf(stderr, "detect anomalies: %v\n", err)
		return 1
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"anomalies": anomalies, "count": len(anomalies)})
	} else {
		for _, anomaly := range anomalies {
			fmt.Fprintf(stdout, "%-12s %-9s amount=%.2f expected=%.2f z=%.2f\n",
				anomaly.Date, anomaly.Weekday, anomaly.Amount, anomaly.Expected, anomaly.Z)
		}
		if len(anomalies) == 0 {
			fmt.Fprintln(stdout, "no cost anomalies")
		}
	}
	if strings.TrimSpace(*sentinelURL) != "" {
		for _, anomaly := range anomalies {
			alert := []map[string]any{{
				"labels": map[string]string{
					"alertname": "CostAnomaly", "severity": "warning",
					"tenant": "default", "partition": "__cost__",
				},
				"annotations": map[string]string{
					"summary":     fmt.Sprintf("cost anomaly on %s", anomaly.Date),
					"description": fmt.Sprintf("spend %.2f vs usual %.2f for %s (z=%.2f)", anomaly.Amount, anomaly.Expected, anomaly.Weekday, anomaly.Z),
				},
				"startsAt": time.Now().UTC().Format(time.RFC3339),
			}}
			body, _ := json.Marshal(alert)
			req, err := http.NewRequest(http.MethodPost, strings.TrimRight(*sentinelURL, "/")+"/api/v2/alerts", bytes.NewReader(body))
			if err != nil {
				fmt.Fprintf(stderr, "alert request: %v\n", err)
				return 1
			}
			req.Header.Set("Content-Type", "application/json")
			if *token != "" {
				req.Header.Set("Authorization", "Bearer "+*token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				fmt.Fprintf(stderr, "post alert: %v\n", err)
				return 1
			}
			_ = resp.Body.Close()
			if resp.StatusCode >= 300 {
				fmt.Fprintf(stderr, "post alert: HTTP %d\n", resp.StatusCode)
				return 1
			}
		}
	}
	return 0
}

func mergeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("merge", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var files stringList
	flags.Var(&files, "file", "normalized rows JSON file (repeatable; one per account)")
	out := flags.String("out", "", "output file (default stdout)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if len(files) == 0 {
		fmt.Fprintln(stderr, "--file is required")
		return 2
	}
	var merged []cost.Row
	for _, file := range files {
		rows, err := loadRowsFile(file)
		if err != nil {
			fmt.Fprintf(stderr, "load %s: %v\n", file, err)
			return 1
		}
		merged = append(merged, rows...)
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].UsageStart.Before(merged[j].UsageStart) })
	data, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "encode rows: %v\n", err)
		return 1
	}
	data = append(data, '\n')
	if strings.TrimSpace(*out) == "" {
		_, _ = stdout.Write(data)
		return 0
	}
	if err := os.WriteFile(*out, data, 0o600); err != nil {
		fmt.Fprintf(stderr, "write rows: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "merged %d rows from %d accounts into %s\n", len(merged), len(files), *out)
	return 0
}

func rightsizeCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("rightsize", flag.ContinueOnError)
	flags.SetOutput(stderr)
	usagePath := flags.String("usage", "", "workload usage JSON (required)")
	cpuPrice := flags.Float64("cpu-price", 0.03, "blended USD per CPU core hour")
	memPrice := flags.Float64("mem-price", 0.004, "blended USD per GiB hour")
	format := flags.String("format", "table", "json|table")
	proposalDir := flags.String("proposal-dir", "", "write Guardian change proposals (YAML) here")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *usagePath == "" {
		fmt.Fprintln(stderr, "--usage is required")
		return 2
	}
	data, err := os.ReadFile(*usagePath)
	if err != nil {
		fmt.Fprintf(stderr, "read usage: %v\n", err)
		return 1
	}
	var usages []cost.WorkloadUsage
	if err := json.Unmarshal(data, &usages); err != nil {
		fmt.Fprintf(stderr, "decode usage: %v\n", err)
		return 1
	}
	suggestions := cost.SuggestRightsize(usages, cost.NodePrice{CPUCoreHour: *cpuPrice, MemGiBHour: *memPrice})
	if *proposalDir != "" {
		if err := os.MkdirAll(*proposalDir, 0o755); err != nil {
			fmt.Fprintf(stderr, "create proposal dir: %v\n", err)
			return 1
		}
		for _, proposal := range cost.BuildProposals(suggestions, time.Now().UTC()) {
			data, err := yaml.Marshal(proposal)
			if err != nil {
				fmt.Fprintf(stderr, "encode proposal: %v\n", err)
				return 1
			}
			path := filepath.Join(*proposalDir, proposal.Metadata.Name+".yaml")
			if err := os.WriteFile(path, data, 0o644); err != nil {
				fmt.Fprintf(stderr, "write proposal: %v\n", err)
				return 1
			}
		}
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"suggestions": suggestions})
		return 0
	}
	fmt.Fprintf(stdout, "%-24s %-10s %-14s %-14s %s\n", "WORKLOAD", "SAVINGS/MO", "CPU REQUEST", "MEM REQUEST", "REASON")
	for _, suggestion := range suggestions {
		fmt.Fprintf(stdout, "%-24s %-10.2f %-14s %-14s %s\n", suggestion.Workload, suggestion.MonthlySavingsUSD,
			fmt.Sprintf("%dm->%dm", suggestion.CurrentCPURequestMilli, suggestion.SuggestedCPURequestMilli),
			fmt.Sprintf("%d->%dMiB", suggestion.CurrentMemRequestBytes/(1<<20), suggestion.SuggestedMemRequestBytes/(1<<20)),
			suggestion.Reason)
	}
	return 0
}

func budgetCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("budget", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	rulesPath := flags.String("rules", "", "allocation rules YAML (required)")
	budgetsPath := flags.String("budgets", "", "budget definitions YAML (required)")
	tenant := flags.String("tenant", "", "tenant applied to allocation inputs")
	sentinelURL := flags.String("sentinel-url", "", "Doctor Sentinel base URL for budget alerts")
	token := flags.String("token", "", "bearer token (or DOCTOR_COST_TOKEN)")
	format := flags.String("format", "table", "json|table")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *budgetsPath == "" {
		fmt.Fprintln(stderr, "--budgets is required")
		return 2
	}
	rows, rules, code := loadInputs(*rowsPath, *rulesPath, stderr)
	if code != 0 {
		return code
	}
	allocated, _ := cost.AllocateRows(rows, rules)
	inputs := make([]cost.BudgetInput, 0, len(allocated))
	for _, item := range allocated {
		inputs = append(inputs, cost.BudgetInput{
			Tenant: *tenant, Partition: item.Partition, Service: item.Row.Service, Amount: item.Amount,
		})
	}
	data, err := os.ReadFile(*budgetsPath)
	if err != nil {
		fmt.Fprintf(stderr, "read budgets: %v\n", err)
		return 1
	}
	var wrapper struct {
		Budgets []cost.Budget `yaml:"budgets" json:"budgets"`
	}
	if err := yaml.Unmarshal(data, &wrapper); err != nil {
		fmt.Fprintf(stderr, "decode budgets: %v\n", err)
		return 1
	}
	statuses := cost.EvaluateBudgets(wrapper.Budgets, inputs)
	if *sentinelURL != "" {
		bearer := *token
		if bearer == "" {
			bearer = os.Getenv("DOCTOR_COST_TOKEN")
		}
		if err := publishBudgetAlerts(*sentinelURL, bearer, *tenant, statuses); err != nil {
			fmt.Fprintf(stderr, "budget alerts: %v\n", err)
			return 1
		}
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(map[string]any{"budgets": statuses})
		return 0
	}
	fmt.Fprintf(stdout, "%-18s %-10s %-8s %-8s %-8s %s\n", "BUDGET", "SPEND", "LIMIT", "PERCENT", "NEXT", "FIRED")
	for _, status := range statuses {
		fmt.Fprintf(stdout, "%-18s %-10.2f %-8.2f %-8.1f %-8d %v\n",
			status.Budget.ID, status.Spend, status.Budget.Amount, status.Percent, status.Next, status.Fired)
	}
	return 0
}

func publishBudgetAlerts(baseURL, token, tenant string, statuses []cost.BudgetStatus) error {
	type alert struct {
		Status      string            `json:"status"`
		Fingerprint string            `json:"fingerprint"`
		Severity    string            `json:"severity"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	}
	alerts := make([]alert, 0, len(statuses))
	for _, status := range statuses {
		labels := map[string]string{
			"alertname": "CostBudget", "budget": status.Budget.ID,
			"owner": status.Budget.Owner, "severity": "warning",
		}
		if status.Budget.Partition != "" {
			labels["partition"] = status.Budget.Partition
		}
		alertStatus := "resolved"
		severity := "info"
		if len(status.Fired) > 0 {
			alertStatus = "firing"
			severity = "warning"
			if status.OverBudget {
				severity = "critical"
			}
			labels["threshold"] = fmt.Sprintf("%d", status.Fired[len(status.Fired)-1])
		}
		labels["severity"] = severity
		alerts = append(alerts, alert{
			Status: alertStatus, Fingerprint: "cost-budget/" + status.Budget.ID, Severity: severity,
			Labels: labels,
			Annotations: map[string]string{
				"summary": fmt.Sprintf("Budget %s at %.1f%% (%.2f/%.2f %s)", status.Budget.ID, status.Percent, status.Spend, status.Budget.Amount, status.Budget.Currency),
				"next":    fmt.Sprintf("%d", status.Next),
			},
		})
	}
	payload, err := json.Marshal(map[string]any{"alerts": alerts})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/v1/alerts/intake/cost"
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sentinel returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func forecastCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("forecast", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	format := flags.String("format", "table", "json|table")
	alpha := flags.Float64("alpha", 0.4, "EWMA smoothing factor (0,1]")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *rowsPath == "" {
		fmt.Fprintln(stderr, "--rows is required")
		return 2
	}
	data, err := os.ReadFile(*rowsPath)
	if err != nil {
		fmt.Fprintf(stderr, "read rows: %v\n", err)
		return 1
	}
	var rows []cost.Row
	if err := json.Unmarshal(data, &rows); err != nil {
		fmt.Fprintf(stderr, "decode rows: %v\n", err)
		return 1
	}
	forecast, err := cost.ForecastDaily(rows, time.Now().UTC(), *alpha)
	if err != nil {
		fmt.Fprintf(stderr, "forecast: %v\n", err)
		return 1
	}
	if strings.EqualFold(*format, "json") {
		_ = json.NewEncoder(stdout).Encode(forecast)
		return 0
	}
	fmt.Fprintf(stdout, "method=%s days=%d next30=%.2f next90=%.2f band=[%.2f,%.2f]\n",
		forecast.Method, forecast.Days, forecast.Next30, forecast.Next90, forecast.Lower, forecast.Upper)
	return 0
}

func publishCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("publish", flag.ContinueOnError)
	flags.SetOutput(stderr)
	rowsPath := flags.String("rows", "", "normalized rows JSON (required)")
	period := flags.String("period", "", "billing day YYYY-MM-DD (required)")
	baseURL := flags.String("url", "", "doctor-query base URL (required)")
	tenant := flags.String("tenant", "default", "tenant")
	source := flags.String("source", "aws-cur", "source label")
	token := flags.String("token", "", "bearer token (or DOCTOR_COST_TOKEN)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *rowsPath == "" || *period == "" || *baseURL == "" {
		fmt.Fprintln(stderr, "--rows, --period, and --url are required")
		return 2
	}
	data, err := os.ReadFile(*rowsPath)
	if err != nil {
		fmt.Fprintf(stderr, "read rows: %v\n", err)
		return 1
	}
	var rows []cost.Row
	if err := json.Unmarshal(data, &rows); err != nil {
		fmt.Fprintf(stderr, "decode rows: %v\n", err)
		return 1
	}
	batch := cost.Batch{Tenant: *tenant, Period: *period, Source: *source, Rows: rows, CreatedAt: time.Now().UTC()}
	body, err := json.Marshal(batch)
	if err != nil {
		fmt.Fprintf(stderr, "encode batch: %v\n", err)
		return 1
	}
	endpoint := strings.TrimRight(*baseURL, "/") + "/v1/cost/ingest"
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(stderr, "request: %v\n", err)
		return 1
	}
	req.Header.Set("Content-Type", "application/json")
	bearer := *token
	if bearer == "" {
		bearer = os.Getenv("DOCTOR_COST_TOKEN")
	}
	if strings.TrimSpace(bearer) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(bearer))
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintf(stderr, "publish: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	responseBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		fmt.Fprintf(stderr, "publish: %s: %s\n", resp.Status, strings.TrimSpace(string(responseBody)))
		return 1
	}
	fmt.Fprintf(stdout, "published %d rows for %s to %s\n", len(rows), *period, *tenant)
	return 0
}

func loadInputs(rowsPath, rulesPath string, stderr io.Writer) ([]cost.Row, []cost.AllocationRule, int) {
	if rowsPath == "" || rulesPath == "" {
		fmt.Fprintln(stderr, "--rows and --rules are required")
		return nil, nil, 2
	}
	rowsData, err := os.ReadFile(rowsPath)
	if err != nil {
		fmt.Fprintf(stderr, "read rows: %v\n", err)
		return nil, nil, 1
	}
	var rows []cost.Row
	if err := json.Unmarshal(rowsData, &rows); err != nil {
		fmt.Fprintf(stderr, "decode rows: %v\n", err)
		return nil, nil, 1
	}
	rulesData, err := os.ReadFile(rulesPath)
	if err != nil {
		fmt.Fprintf(stderr, "read rules: %v\n", err)
		return nil, nil, 1
	}
	var wrapper struct {
		Rules []cost.AllocationRule `yaml:"rules" json:"rules"`
	}
	var rules []cost.AllocationRule
	if err := yaml.Unmarshal(rulesData, &wrapper); err == nil && len(wrapper.Rules) > 0 {
		rules = wrapper.Rules
	} else if err := yaml.Unmarshal(rulesData, &rules); err != nil {
		fmt.Fprintf(stderr, "decode rules: %v\n", err)
		return nil, nil, 1
	}
	return rows, rules, 0
}
