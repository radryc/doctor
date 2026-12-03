package alerting

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAlertValidateBranches(t *testing.T) {
	valid := Alert{Source: "guardian", Tenant: "t", Partition: "p", Status: StatusFiring}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid alert: %v", err)
	}
	if valid.Labels == nil || valid.Annotations == nil || valid.Delivery != DeliverySentinel {
		t.Fatalf("defaults = %#v", valid)
	}
	var nilAlert *Alert
	if err := nilAlert.Validate(); err == nil {
		t.Fatal("nil alert should fail")
	}
	cases := []func(*Alert){
		func(a *Alert) { a.Source = "" },
		func(a *Alert) { a.Tenant = "" },
		func(a *Alert) { a.Partition = "" },
		func(a *Alert) { a.Status = "" },
	}
	for i, mutate := range cases {
		alert := valid
		mutate(&alert)
		if err := alert.Validate(); err == nil {
			t.Fatalf("case %d should fail: %#v", i, alert)
		}
	}
}

func TestMatcherMatchesOperators(t *testing.T) {
	labels := map[string]string{"service": "checkout", "empty": ""}
	cases := []struct {
		matcher Matcher
		want    bool
	}{
		{Matcher{Name: "service", Value: "checkout"}, true},
		{Matcher{Name: "service", Operator: "=", Value: "checkout"}, true},
		{Matcher{Name: "service", Operator: "==", Value: "checkout"}, true},
		{Matcher{Name: "service", Operator: "=", Value: "other"}, false},
		{Matcher{Name: "missing", Operator: "!=", Value: "x"}, true},
		{Matcher{Name: "service", Operator: "!=", Value: "other"}, true},
		{Matcher{Name: "service", Operator: "=~", Value: "^check"}, true},
		{Matcher{Name: "service", Operator: "=~", Value: "^other"}, false},
		{Matcher{Name: "service", Operator: "!~", Value: "^other"}, true},
		{Matcher{Name: "service", Operator: "!~", Value: "^check"}, false},
		{Matcher{Name: "service", Operator: "<", Value: "x"}, false},
	}
	for i, tc := range cases {
		if got := tc.matcher.Matches(labels); got != tc.want {
			t.Fatalf("case %d: got %v want %v", i, got, tc.want)
		}
	}
}

func TestSilenceValidateAndMatches(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var nilSilence *Silence
	if err := nilSilence.Validate(now); err == nil {
		t.Fatal("nil silence should fail")
	}
	base := Silence{Tenant: "t", Partition: "p", Matchers: []Matcher{{Name: "alertname", Value: "x"}}}
	cases := []func(*Silence){
		func(s *Silence) { s.Tenant = "" },
		func(s *Silence) { s.Partition = "" },
		func(s *Silence) { s.Matchers = nil },
		func(s *Silence) { s.Matchers = []Matcher{{Name: ""}} },
		func(s *Silence) {
			start := now
			s.StartsAt = start
			s.EndsAt = start.Add(-time.Hour)
		},
	}
	for i, mutate := range cases {
		silence := base
		mutate(&silence)
		if err := silence.Validate(now); err == nil {
			t.Fatalf("case %d should fail: %#v", i, silence)
		}
	}

	zero := base
	if err := zero.Validate(now); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if !zero.StartsAt.Equal(now) || !zero.EndsAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("default times = %#v", zero)
	}
	if !zero.Active(now) || zero.Active(now.Add(2*time.Hour)) {
		t.Fatal("active window wrong")
	}

	alert := Alert{Tenant: "t", Partition: "p", Labels: map[string]string{"alertname": "x"}}
	if !zero.Matches(alert) {
		t.Fatal("silence should match")
	}
	if zero.Matches(Alert{Tenant: "other", Partition: "p", Labels: alert.Labels}) {
		t.Fatal("tenant mismatch should not match")
	}
	if zero.Matches(Alert{Tenant: "t", Partition: "other", Labels: alert.Labels}) {
		t.Fatal("partition mismatch should not match")
	}
	if zero.Matches(Alert{Tenant: "t", Partition: "p", Labels: map[string]string{"alertname": "y"}}) {
		t.Fatal("label mismatch should not match")
	}
}

func TestReceiverConfigValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  ReceiverConfig
	}{
		{"no name", ReceiverConfig{Receivers: []Receiver{{Type: "webhook"}}}},
		{"duplicate", ReceiverConfig{Receivers: []Receiver{{Name: "a"}, {Name: "a"}}}},
		{"unsupported", ReceiverConfig{Receivers: []Receiver{{Name: "a", Type: "bogus"}}}},
		{"route no name", ReceiverConfig{
			Receivers: []Receiver{{Name: "a"}},
			Routes:    []Route{{Receivers: []string{"a"}}},
		}},
		{"route unknown receiver", ReceiverConfig{
			Receivers: []Receiver{{Name: "a"}},
			Routes:    []Route{{Name: "r", Receivers: []string{"b"}}},
		}},
		{"default unknown", ReceiverConfig{DefaultReceiver: "missing"}},
	}
	for _, tc := range cases {
		if err := tc.cfg.Validate(); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	cfg := ReceiverConfig{
		Receivers:       []Receiver{{Name: "web", Type: ""}, {Name: "pd", Type: "pagerduty"}},
		Routes:          []Route{{Name: "r", Receivers: []string{"web"}}},
		DefaultReceiver: "web",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if cfg.Receivers[0].Type != "webhook" {
		t.Fatalf("type default = %q", cfg.Receivers[0].Type)
	}
	if cfg.Receivers[1].URL != defaultPagerDutyURL {
		t.Fatalf("pagerduty url = %q", cfg.Receivers[1].URL)
	}
}

func TestRouteApplies(t *testing.T) {
	alert := Alert{Tenant: "t", Partition: "p", Labels: map[string]string{"service": "checkout"}}
	if (Route{Default: true}).Applies(alert) {
		t.Fatal("default route should not apply directly")
	}
	if (Route{Tenant: "other"}).Applies(alert) {
		t.Fatal("tenant mismatch should not apply")
	}
	if (Route{Partition: "other"}).Applies(alert) {
		t.Fatal("partition mismatch should not apply")
	}
	if (Route{Matchers: map[string]string{"service": "other"}}).Applies(alert) {
		t.Fatal("matcher mismatch should not apply")
	}
	if (Route{Match: []Matcher{{Name: "service", Operator: "!=", Value: "checkout"}}}).Applies(alert) {
		t.Fatal("match mismatch should not apply")
	}
	if !(Route{Tenant: "t", Partition: "p", Matchers: map[string]string{"service": "checkout"}}).Applies(alert) {
		t.Fatal("route should apply")
	}
}

func TestPartitionRoutingValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  PartitionRouting
	}{
		{"alert route no source", PartitionRouting{
			Receivers:   []Receiver{{Name: "a"}},
			AlertRoutes: []AlertRoute{{Alert: "x", Receivers: []string{"a"}}},
		}},
		{"alert route no alert", PartitionRouting{
			Receivers:   []Receiver{{Name: "a"}},
			AlertRoutes: []AlertRoute{{Source: "guardian", Receivers: []string{"a"}}},
		}},
		{"alert route no receivers", PartitionRouting{
			Receivers:   []Receiver{{Name: "a"}},
			AlertRoutes: []AlertRoute{{Source: "guardian", Alert: "x"}},
		}},
		{"alert route unknown receiver", PartitionRouting{
			Receivers:   []Receiver{{Name: "a"}},
			AlertRoutes: []AlertRoute{{Source: "guardian", Alert: "x", Receivers: []string{"b"}}},
		}},
		{"partition receiver unknown", PartitionRouting{PartitionReceiver: "missing"}},
	}
	for _, tc := range cases {
		if err := tc.cfg.Validate(); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	cfg := PartitionRouting{
		Receivers: []Receiver{{Name: "a"}},
		AlertRoutes: []AlertRoute{
			{Source: "guardian", Alert: "x", Receivers: []string{"a"}},
		},
		PartitionReceiver: "a",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid routing: %v", err)
	}
	if cfg.Routes == nil || cfg.AlertRoutes == nil {
		t.Fatalf("slices not defaulted: %#v", cfg)
	}
}

func TestAlertSpecValidateBranches(t *testing.T) {
	valid := testSpec(SignalErrors)
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid spec: %v", err)
	}

	var nilSpec *AlertSpec
	if err := nilSpec.Validate(); err == nil {
		t.Fatal("nil spec should fail")
	}
	cases := []struct {
		name string
		spec *AlertSpec
	}{
		{"signal", &AlertSpec{Signal: "bogus", Primary: valid.Primary, Condition: valid.Condition}},
		{"primary", &AlertSpec{Signal: SignalErrors, Primary: SignalQuery{}, Condition: valid.Condition}},
		{"denominator", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Denominator: &SignalQuery{}, Condition: valid.Condition}},
		{"condition", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Condition: Condition{Op: "bogus"}}},
		{"absent on errors", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Condition: Condition{Op: "absent"}}},
		{"negative window", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Condition: valid.Condition, Window: Duration(-time.Second)}},
		{"short window", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Condition: valid.Condition, Window: Duration(time.Second)}},
		{"long window", &AlertSpec{Signal: SignalErrors, Primary: valid.Primary, Condition: valid.Condition, Window: Duration(25 * time.Hour)}},
	}
	for _, tc := range cases {
		if err := tc.spec.Validate(); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}

	// Availability may use absent.
	absent := testSpec(SignalAvailability)
	absent.Condition = Condition{Op: "absent"}
	if err := absent.Validate(); err != nil {
		t.Fatalf("absent availability: %v", err)
	}
	if absent.Severity == "" {
		t.Fatal("severity default missing")
	}
	if got := valid.WindowOrDefault(); got != 5*time.Minute {
		t.Fatalf("default window = %s", got)
	}
	custom := valid
	custom.Window = Duration(2 * time.Minute)
	if got := custom.WindowOrDefault(); got != 2*time.Minute {
		t.Fatalf("custom window = %s", got)
	}
}

func TestSignalQueryValidateBranches(t *testing.T) {
	valid := SignalQuery{Metric: "http_requests_total"}
	cases := []struct {
		name  string
		query SignalQuery
	}{
		{"metric", SignalQuery{Metric: "bad metric"}},
		{"label", SignalQuery{Metric: "m", Filters: []Matcher{{Name: "bad name", Operator: "="}}}},
		{"operator", SignalQuery{Metric: "m", Filters: []Matcher{{Name: "good", Operator: "<"}}}},
		{"function", SignalQuery{Metric: "m", Function: "bogus"}},
		{"reduce", SignalQuery{Metric: "m", Reduce: "bogus"}},
		{"by", SignalQuery{Metric: "m", By: []string{"bad-by"}}},
		{"quantile", SignalQuery{Metric: "m", Quantile: 2}},
		{"rate window", SignalQuery{Metric: "m", Function: "rate"}},
	}
	for _, tc := range cases {
		if err := tc.query.Validate(5 * time.Second); err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
	}
	if err := valid.Validate(0); err != nil {
		t.Fatalf("zero window: %v", err)
	}
	rate := SignalQuery{Metric: "m", Function: "rate"}
	if err := rate.Validate(30 * time.Second); err != nil {
		t.Fatalf("rate window: %v", err)
	}
}

func TestCompileSpecVariants(t *testing.T) {
	specs := []struct {
		name string
		spec *AlertSpec
	}{
		{"errors denominator", func() *AlertSpec {
			s := testSpec(SignalErrors)
			s.Denominator = &SignalQuery{Metric: "http_requests_total", Filters: []Matcher{{Name: "partition", Operator: "=", Value: "payments"}}, Function: "rate", Reduce: "sum"}
			return s
		}()},
		{"latency", func() *AlertSpec {
			s := testSpec(SignalLatency)
			s.Primary.Metric = "http_request_duration_seconds_bucket"
			s.Primary.Quantile = 0
			s.Condition.Unit = "ms"
			return s
		}()},
		{"traffic", testSpec(SignalTraffic)},
		{"saturation", func() *AlertSpec {
			s := testSpec(SignalSaturation)
			s.Primary.Metric = "container_cpu_usage_seconds_total"
			return s
		}()},
		{"availability absent", func() *AlertSpec {
			s := testSpec(SignalAvailability)
			s.Condition = Condition{Op: "absent"}
			return s
		}()},
	}
	for _, tc := range specs {
		if _, err := CompileSpec(tc.spec); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}

	badLatency := testSpec(SignalLatency)
	if _, err := CompileSpec(badLatency); err == nil {
		t.Fatal("latency without bucket should fail")
	}
	badOp := testSpec(SignalErrors)
	badOp.Condition.Op = "bogus"
	if _, err := CompileSpec(badOp); err == nil {
		t.Fatal("bad condition should fail")
	}
	badDenominator := testSpec(SignalErrors)
	badDenominator.Denominator = &SignalQuery{}
	if _, err := CompileSpec(badDenominator); err == nil {
		t.Fatal("bad denominator should fail")
	}
}

func TestComparisonAndLatencyScale(t *testing.T) {
	cases := map[string]string{
		"gt": ">", ">": ">", "gte": ">=", ">=": ">=", "lt": "<", "<": "<",
		"lte": "<=", "<=": "<=", "eq": "==", "==": "==", "neq": "!=", "!=": "!=", "absent": "",
	}
	for in, want := range cases {
		got, err := comparison(in)
		if err != nil || got != want {
			t.Fatalf("comparison(%q) = %q %v", in, got, err)
		}
	}
	if _, err := comparison("bogus"); err == nil {
		t.Fatal("expected comparison error")
	}

	scales := map[string]float64{"": 1000, "ms": 1000, "s": 1, "sec": 1, "seconds": 1, "us": 1_000_000, "µs": 1_000_000, "microseconds": 1_000_000}
	for unit, want := range scales {
		got, ok := latencyScale(unit)
		if !ok || got != want {
			t.Fatalf("latencyScale(%q) = %v %v", unit, got, ok)
		}
	}
	if _, ok := latencyScale("bogus"); ok {
		t.Fatal("expected latencyScale failure")
	}

	durations := map[time.Duration]string{
		0: "0s", 2 * time.Hour: "2h", 3 * time.Minute: "3m", 5 * time.Second: "5s", 1500 * time.Millisecond: "1.5s",
	}
	for in, want := range durations {
		if got := formatDuration(in); got != want {
			t.Fatalf("formatDuration(%s) = %q want %q", in, got, want)
		}
	}
}

func TestInventoryAPIBranches(t *testing.T) {
	api, store := testAPI(t)
	ctx := context.Background()

	file := tierARuleFile()
	if err := store.PutRuleGroup(ctx, "default", "payments", "checkout", file); err != nil {
		t.Fatal(err)
	}

	for _, seed := range []struct {
		fp        string
		status    string
		severity  string
		source    string
		alertname string
		summary   string
	}{
		{"rule-fp", StatusFiring, "critical", "sentinel", "CheckoutErrors", "rule summary"},
		{"guardian-fp", StatusPending, "warning", "guardian", "GuardianPartitionError", ""},
		{"aws-fp", StatusFiring, "warning", "aws", "HighCPU", "aws alarm"},
		{"gcp-fp", StatusResolved, "warning", "gcp", "InstanceDown", "gcp alarm"},
		{"unmanaged-fp-long", StatusSilenced, "warning", "test", "", ""},
	} {
		labels := map[string]string{"partition": "payments"}
		if seed.alertname != "" {
			labels["alertname"] = seed.alertname
		}
		alert := Alert{
			Fingerprint: seed.fp, Source: seed.source, Tenant: "default", Partition: "payments",
			Status: seed.status, Severity: seed.severity, Labels: labels,
			Annotations: map[string]string{"summary": seed.summary},
		}
		if _, err := api.Service.Apply(ctx, alert); err != nil {
			t.Fatalf("apply %s: %v", seed.fp, err)
		}
	}

	rec := tierAReq(t, api, http.MethodGet, "/v1/alerts/inventory?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("inventory = %d %s", rec.Code, rec.Body.String())
	}
	var inventory struct {
		Tenant      string            `json:"tenant"`
		Partition   string            `json:"partition"`
		Definitions []AlertDefinition `json:"definitions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &inventory); err != nil {
		t.Fatal(err)
	}
	if inventory.Tenant != "default" || inventory.Partition != "payments" {
		t.Fatalf("inventory envelope = %#v", inventory)
	}
	byName := map[string]AlertDefinition{}
	for _, def := range inventory.Definitions {
		byName[def.Source+"/"+def.Name] = def
	}
	if def, ok := byName["sentinel/CheckoutErrors"]; !ok || def.Instances.Firing != 1 {
		t.Fatalf("rule definition = %#v", byName)
	}
	if def, ok := byName["guardian/GuardianPartitionError"]; !ok || def.Instances.Pending != 1 {
		t.Fatalf("guardian definition = %#v", byName)
	}
	if def, ok := byName["aws/aws-cloudwatch"]; !ok || def.Instances.Firing != 1 {
		t.Fatalf("aws definition = %#v", byName)
	}
	if def, ok := byName["gcp/gcp-monitoring"]; !ok || def.Instances.Resolved != 1 {
		t.Fatalf("gcp definition = %#v", byName)
	}
	var unmanaged *AlertDefinition
	for i := range inventory.Definitions {
		if inventory.Definitions[i].Engine == "source" {
			unmanaged = &inventory.Definitions[i]
		}
	}
	if unmanaged == nil || unmanaged.Defined || unmanaged.Instances.Silenced != 1 {
		t.Fatalf("unmanaged definition = %#v", unmanaged)
	}
	if unmanaged.Name != "unmanaged-fp" {
		t.Fatalf("unmanaged name = %q", unmanaged.Name)
	}

	// Tenant defaults to the service tenant when omitted.
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/inventory?partition=payments", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "CheckoutErrors") {
		t.Fatalf("default tenant inventory = %d %s", rec.Code, rec.Body.String())
	}

	rec = tierAReq(t, api, http.MethodPost, "/v1/alerts/inventory?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("inventory POST = %d", rec.Code)
	}
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/inventory?tenant=default", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("inventory missing partition = %d", rec.Code)
	}
	api.AllowAll = false
	rec = tierAReq(t, api, http.MethodGet, "/v1/alerts/inventory?tenant=default&partition=payments", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("anon inventory = %d", rec.Code)
	}
}
