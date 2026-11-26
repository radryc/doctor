// Command doctor-slo defines and inspects Doctor SLOs from the shell.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "list", "ls":
		err = cmdList(args)
	case "get", "show":
		err = cmdGet(args)
	case "create", "new":
		err = cmdCreate(args)
	case "apply":
		err = cmdApply(args)
	case "delete", "rm":
		err = cmdDelete(args)
	case "suggest", "suggestions":
		err = cmdSuggest(args)
	case "dismiss":
		err = cmdDismiss(args)
	case "template", "example":
		cmdTemplate()
	case "help", "-h", "--help":
		usage()
		return
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`doctor-slo — define and inspect Doctor SLOs

Usage:
  doctor-slo list [flags]
  doctor-slo get ID [flags]
  doctor-slo create [flags]
  doctor-slo apply -f FILE [flags]
  doctor-slo delete ID [flags]
  doctor-slo suggest [flags]
  doctor-slo dismiss KEY [flags]
  doctor-slo template

Common flags:
  --sentinel-url URL       Sentinel base URL (env DOCTOR_SENTINEL_URL, default http://127.0.0.1:18082)
  --tenant NAME            Tenant (default default)
  --partition NAME         Partition
  --token TOKEN            Service token (env DOCTOR_SENTINEL_SERVICE_TOKEN)
  --identity-secret SECRET HMAC secret for signed identity headers
  --user USER              Signed-in user for identity headers
  --groups CSV             Group list for identity headers
  --admin                  Mark the identity as admin
  --json                   Print the raw JSON response

Create flags:
  --name NAME              SLO name
  --service SERVICE        Component/service label
  --kind KIND              probe_availability, http_errors, http_latency, custom_ratio
  --objective PERCENT      Objective percentage (default 99)
  --window DURATION        SLO window (default 28d)
  --probe NAME             Probe name for probe_availability
  --threshold DURATION     Latency threshold for http_latency (default 500ms)
  --good PROMQL            Good-events expression for custom_ratio
  --valid PROMQL           Valid-events expression for custom_ratio
  --notify CSV             Receiver names (empty uses partition routing)
  --runbook URL            Runbook URL
  --id ID                  SLO id (default derived from the name)

Examples:
  doctor-slo create --partition payments --service payments.app --kind probe_availability
  doctor-slo create --partition payments --service payments.app --kind http_latency --threshold 300ms
  doctor-slo create --partition payments --kind custom_ratio \
    --good 'sum(rate(http_server_request_duration_count{http_response_status_code!~"5.."}[5m]))' \
    --valid 'sum(rate(http_server_request_duration_count[5m]))'
  doctor-slo apply -f slo.yaml
`)
}

type options struct {
	baseURL        string
	tenant         string
	partition      string
	token          string
	identitySecret string
	user           string
	groups         string
	admin          bool
	jsonOut        bool
}

func addCommon(fs *flag.FlagSet, opts *options) {
	fs.StringVar(&opts.baseURL, "sentinel-url", envOr("DOCTOR_SENTINEL_URL", "http://127.0.0.1:18082"), "Sentinel base URL")
	fs.StringVar(&opts.tenant, "tenant", envOr("DOCTOR_SENTINEL_DEFAULT_TENANT", "default"), "Tenant")
	fs.StringVar(&opts.partition, "partition", "", "Partition")
	fs.StringVar(&opts.token, "token", os.Getenv("DOCTOR_SENTINEL_SERVICE_TOKEN"), "Service token")
	fs.StringVar(&opts.identitySecret, "identity-secret", os.Getenv("DOCTOR_SENTINEL_IDENTITY_SECRET"), "Identity HMAC secret")
	fs.StringVar(&opts.user, "user", "", "Signed-in user")
	fs.StringVar(&opts.groups, "groups", "", "Identity groups")
	fs.BoolVar(&opts.admin, "admin", false, "Identity is admin")
	fs.BoolVar(&opts.jsonOut, "json", false, "Print raw JSON")
}

func parsePositional(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs []string
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		name := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			continue
		}
		f := fs.Lookup(name)
		if f == nil || strings.Contains(fmt.Sprintf("%T", f.Value), "boolValue") {
			continue
		}
		if i+1 < len(args) {
			flagArgs = append(flagArgs, args[i+1])
			i++
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return positionals, nil
}

func cmdTemplate() {
	fmt.Print(`version: 1
id: payments-availability
tenant: default
partition: payments
name: Payments availability
service: payments.app
objective: 99
window: 672h
enabled: true
sli:
  kind: probe_availability
  service: payments.app
burn:
  fast: {window: 1h, threshold: 14.4, for: 2m, keepFiringFor: 10m, severity: critical}
  slow: {window: 6h, threshold: 6, for: 15m, keepFiringFor: 30m, severity: warning}
notify: []
`)
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	_, err := parsePositional(fs, args)
	if err != nil {
		return err
	}
	body, err := do(opts, http.MethodGet, withQuery("/v1/slos", opts.tenant, opts.partition), nil)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
		return nil
	}
	var response struct {
		SLOs []alerting.SLOView `json:"slos"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return err
	}
	if len(response.SLOs) == 0 {
		fmt.Println("no SLOs")
		return nil
	}
	fmt.Printf("%-24s %-18s %-8s %-8s %-8s %-12s %s\n", "ID", "SERVICE", "TARGET", "SLI", "BUDGET", "STATE", "PARTITION")
	for _, view := range response.SLOs {
		sli, budget, state := "-", "-", "-"
		if view.Status != nil {
			sli = fmt.Sprintf("%.4f", view.Status.SLI)
			budget = fmt.Sprintf("%.0f%%", view.Status.BudgetRemaining*100)
			state = view.Status.State
		}
		fmt.Printf("%-24s %-18s %-8.2f %-8s %-8s %-12s %s\n",
			view.SLO.ID, first(view.SLO.Service, view.SLO.SLI.Service), view.SLO.Objective, sli, budget, state, view.SLO.Partition)
	}
	return nil
}

func cmdGet(args []string) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	args, err := parsePositional(fs, args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: doctor-slo get ID --partition NAME")
	}
	body, err := do(opts, http.MethodGet, withQuery("/v1/slos/"+args[0], opts.tenant, opts.partition), nil)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
		return nil
	}
	var view alerting.SLOView
	if err := json.Unmarshal(body, &view); err != nil {
		return err
	}
	pretty, _ := json.MarshalIndent(view, "", "  ")
	fmt.Println(string(pretty))
	return nil
}

func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	name := fs.String("name", "", "SLO name")
	service := fs.String("service", "", "Service/component")
	kind := fs.String("kind", "", "SLI kind")
	objective := fs.Float64("objective", 99, "Objective percentage")
	window := fs.String("window", "28d", "SLO window")
	probe := fs.String("probe", "", "Probe name")
	threshold := fs.String("threshold", "500ms", "Latency threshold")
	good := fs.String("good", "", "Good events PromQL")
	valid := fs.String("valid", "", "Valid events PromQL")
	notify := fs.String("notify", "", "Comma-separated receivers")
	runbook := fs.String("runbook", "", "Runbook URL")
	id := fs.String("id", "", "SLO id")
	if _, err := parsePositional(fs, args); err != nil {
		return err
	}
	win, err := parseDuration(*window)
	if err != nil {
		return err
	}
	slo := alerting.SLO{
		ID:         strings.TrimSpace(*id),
		Tenant:     opts.tenant,
		Partition:  opts.partition,
		Name:       *name,
		Service:    *service,
		Objective:  *objective,
		Window:     alerting.Duration(win),
		Enabled:    boolPtr(true),
		RunbookURL: *runbook,
		SLI: alerting.SLISpec{
			Kind:      *kind,
			Service:   *service,
			Probe:     *probe,
			Threshold: *threshold,
			Good:      *good,
			Valid:     *valid,
		},
		Notify: splitCSV(*notify),
	}
	if slo.SLI.Kind == "" {
		if slo.SLI.Good != "" || slo.SLI.Valid != "" {
			slo.SLI.Kind = alerting.SLIKindCustomRatio
		} else {
			slo.SLI.Kind = alerting.SLIKindProbeAvailability
		}
	}
	if err := slo.EnsureDefaults(); err != nil {
		return err
	}
	payload, err := json.Marshal(slo)
	if err != nil {
		return err
	}
	path := withQuery("/v1/slos", opts.tenant, opts.partition)
	body, err := do(opts, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
		return nil
	}
	var created alerting.SLO
	if err := json.Unmarshal(body, &created); err != nil {
		return err
	}
	fmt.Printf("created SLO %s in %s/%s (objective %.2f%%, window %s)\n", created.ID, created.Tenant, created.Partition, created.Objective, time.Duration(created.Window))
	return nil
}

func cmdApply(args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	file := fs.String("f", "", "SLO YAML/JSON file")
	if _, err := parsePositional(fs, args); err != nil {
		return err
	}
	if *file == "" {
		return fmt.Errorf("usage: doctor-slo apply -f FILE")
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	slo, err := alerting.ParseSLO(data)
	if err != nil {
		return err
	}
	if opts.tenant != "" {
		slo.Tenant = opts.tenant
	}
	if opts.partition != "" {
		slo.Partition = opts.partition
	}
	payload, err := json.Marshal(slo)
	if err != nil {
		return err
	}
	path := withQuery("/v1/slos/"+slo.ID, slo.Tenant, slo.Partition)
	body, err := do(opts, http.MethodPut, path, payload)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
		return nil
	}
	fmt.Printf("applied SLO %s in %s/%s\n", slo.ID, slo.Tenant, slo.Partition)
	return nil
}

func cmdDelete(args []string) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	args, err := parsePositional(fs, args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: doctor-slo delete ID --partition NAME")
	}
	body, err := do(opts, http.MethodDelete, withQuery("/v1/slos/"+args[0], opts.tenant, opts.partition), nil)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
	} else {
		fmt.Printf("deleted SLO %s\n", args[0])
	}
	return nil
}

func cmdSuggest(args []string) error {
	fs := flag.NewFlagSet("suggest", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	if _, err := parsePositional(fs, args); err != nil {
		return err
	}
	body, err := do(opts, http.MethodGet, withQuery("/v1/slos/suggestions", opts.tenant, opts.partition), nil)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
		return nil
	}
	var response struct {
		Suggestions []alerting.SLOSuggestion `json:"suggestions"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return err
	}
	if len(response.Suggestions) == 0 {
		fmt.Println("no suggestions")
		return nil
	}
	for _, suggestion := range response.Suggestions {
		mode := ""
		if suggestion.ProbeMode != "" {
			mode = " (" + suggestion.ProbeMode + ")"
		}
		fmt.Printf("%-24s %-18s %-18s %s%s\n", suggestion.Key, suggestion.Partition, suggestion.Service, suggestion.Reason, mode)
	}
	return nil
}

func cmdDismiss(args []string) error {
	fs := flag.NewFlagSet("dismiss", flag.ContinueOnError)
	var opts options
	addCommon(fs, &opts)
	args, err := parsePositional(fs, args)
	if err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: doctor-slo dismiss KEY --partition NAME")
	}
	payload, _ := json.Marshal(map[string]string{
		"key":       args[0],
		"tenant":    opts.tenant,
		"partition": opts.partition,
	})
	body, err := do(opts, http.MethodPost, "/v1/slos/suggestions/dismiss", payload)
	if err != nil {
		return err
	}
	if opts.jsonOut {
		fmt.Println(string(body))
	} else {
		fmt.Printf("dismissed suggestion %s\n", args[0])
	}
	return nil
}

func do(opts options, method, path string, payload []byte) ([]byte, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequest(method, strings.TrimRight(opts.baseURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if opts.token != "" {
		req.Header.Set("Authorization", "Bearer "+opts.token)
	}
	if opts.user != "" {
		admin := "false"
		if opts.admin {
			admin = "true"
		}
		req.Header.Set("X-Doctor-User", opts.user)
		req.Header.Set("X-Doctor-Admin", admin)
		req.Header.Set("X-Doctor-Groups", opts.groups)
		partitions := opts.partition
		if opts.admin {
			partitions = "*"
		}
		req.Header.Set("X-Doctor-Partition-Access", partitions)
		if opts.identitySecret != "" {
			req.Header.Set("X-Doctor-Identity-Sig", alerting.SignIdentityWithPartitions(
				opts.identitySecret, opts.user, admin, opts.groups, partitions))
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

func withQuery(path, tenant, partition string) string {
	values := []string{}
	if tenant != "" {
		values = append(values, "tenant="+tenant)
	}
	if partition != "" {
		values = append(values, "partition="+partition)
	}
	if len(values) == 0 {
		return path
	}
	return path + "?" + strings.Join(values, "&")
}

func parseDuration(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 28 * 24 * time.Hour, nil
	}
	if strings.HasSuffix(raw, "d") {
		days, err := time.ParseDuration(strings.TrimSuffix(raw, "d") + "h")
		if err != nil {
			return 0, err
		}
		return days * 24, nil
	}
	return time.ParseDuration(raw)
}

func splitCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func first(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return "-"
}

func boolPtr(value bool) *bool { return &value }
