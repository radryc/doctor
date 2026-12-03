package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"testing"
	"time"
)

func tierAScheduler() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func TestRuleSchedulerRunAndStats(t *testing.T) {
	ctx := context.Background()
	file := tierARuleFile()
	refs := []RuleGroupRef{
		{Tenant: "default", Partition: "payments", Group: "checkout", File: file},
		{Tenant: "default", Partition: "search", Group: "nil-file", File: nil},
	}
	var evaluated int
	scheduler := &RuleScheduler{
		Interval: time.Hour,
		Logger:   tierAScheduler(),
		ShardIndex: 0, ShardCount: 2,
		Load: func(context.Context) ([]RuleGroupRef, error) {
			return refs, nil
		},
		Evaluate: func(_ context.Context, group RuleGroup) []RuleEvalResult {
			evaluated++
			return []RuleEvalResult{{Group: group.Name, Rule: "bad", Error: "boom"}}
		},
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	scheduler.Run(cancelled)
	stats := scheduler.Stats()
	if stats.Groups != len(refs) || stats.LastLoad.IsZero() || stats.LastError != "" {
		t.Fatalf("stats = %#v", stats)
	}

	// Load errors are recorded and logged.
	failing := &RuleScheduler{
		Logger: tierAScheduler(),
		Load: func(context.Context) ([]RuleGroupRef, error) {
			return nil, errors.New("load failed")
		},
		Evaluate: func(context.Context, RuleGroup) []RuleEvalResult { return nil },
	}
	failing.Run(cancelled)
	stats = failing.Stats()
	if stats.LastError == "" || stats.Groups != 0 {
		t.Fatalf("failing stats = %#v", stats)
	}

	// A shard mismatch skips evaluation.
	skipped := &RuleScheduler{
		Logger:     tierAScheduler(),
		ShardIndex: 1, ShardCount: 1,
		Load: func(context.Context) ([]RuleGroupRef, error) {
			return []RuleGroupRef{{Tenant: "default", Partition: "payments", Group: "checkout", File: file}}, nil
		},
		Evaluate: func(context.Context, RuleGroup) []RuleEvalResult {
			evaluated++
			return nil
		},
	}
	skipped.evaluateAll(ctx)
	if evaluated != 0 {
		t.Fatalf("shard-mismatched group evaluated")
	}
}

func TestRuleResolveAlertsBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewStore(NewMemoryStore(), "token", "/doctor/v1/alerts")
	service := &Service{
		Store: store, DefaultTenant: "default", DeliveryEnabled: false,
		Querier: &fakeQuerier{data: map[string]any{"data": map[string]any{"result": []any{}}}},
		Now:     func() time.Time { return now },
	}

	seed := func(alert Alert) {
		alert.Source = "sentinel"
		alert.Tenant = "default"
		alert.Partition = "payments"
		alert.Severity = "warning"
		if alert.Status == "" {
			alert.Status = StatusFiring
		}
		alert.StartsAt = now.Add(-time.Hour)
		if _, err := service.Apply(ctx, alert); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	seed(Alert{Fingerprint: "match", Labels: map[string]string{"rule": "X", "rule_group": "checkout"}})
	seed(Alert{Fingerprint: "other-rule", Labels: map[string]string{"rule": "Y", "rule_group": "checkout"}})
	seed(Alert{Fingerprint: "other-group", Labels: map[string]string{"rule": "X", "rule_group": "other"}})
	seed(Alert{Fingerprint: "resolved", Status: StatusResolved, Labels: map[string]string{"rule": "X", "rule_group": "checkout"}})
	lastSeen := now
	seed(Alert{Fingerprint: "keep", Labels: map[string]string{"rule": "Keep", "rule_group": "checkout"}, LastSeenAt: &lastSeen})

	group := RuleGroup{
		Name: "checkout", Tenant: "default", Partition: "payments", Interval: Duration(time.Minute),
		Rules: []AlertRule{
			{Alert: "X", Expr: "up", Mode: ModePromQL},
			{Alert: "Keep", Expr: "up", Mode: ModePromQL, KeepFiringFor: Duration(time.Hour)},
		},
	}
	results := service.EvaluateRuleGroup(ctx, group)
	if len(results) != 2 {
		t.Fatalf("results = %#v", results)
	}
	if result, err := store.GetAlert(ctx, "default", "payments", "match"); err != nil || result.Status != StatusResolved {
		t.Fatalf("match alert = %#v err=%v", result, err)
	}
	if result, err := store.GetAlert(ctx, "default", "payments", "keep"); err != nil || result.Status != StatusFiring {
		t.Fatalf("keep-firing alert = %#v err=%v", result, err)
	}

	// Partial data does not resolve anything.
	service.Querier = &fakeQuerier{data: map[string]any{"data": map[string]any{"result": []any{}}}, partial: true}
	results = service.EvaluateRuleGroup(ctx, RuleGroup{
		Name: "checkout", Tenant: "default", Partition: "payments",
		Rules: []AlertRule{{Alert: "X", Expr: "up"}},
	})
	if len(results) != 1 || !results[0].Partial {
		t.Fatalf("partial results = %#v", results)
	}
}

func TestRuleFileValidationBranches(t *testing.T) {
	valid := tierARuleFile()
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	cloned := func() *RuleFile {
		file := *valid
		file.Groups = append([]RuleGroup(nil), valid.Groups...)
		file.Groups[0].Rules = append([]AlertRule(nil), valid.Groups[0].Rules...)
		return &file
	}

	cases := []struct {
		name   string
		mutate func(*RuleFile)
	}{
		{"no groups", func(f *RuleFile) { f.Groups = nil }},
		{"no group name", func(f *RuleFile) { f.Groups[0].Name = "" }},
		{"duplicate group", func(f *RuleFile) { f.Groups = append(f.Groups, f.Groups[0]) }},
		{"no partition", func(f *RuleFile) { f.Groups[0].Partition = "" }},
		{"short interval", func(f *RuleFile) { f.Groups[0].Interval = Duration(time.Second) }},
		{"no rules", func(f *RuleFile) { f.Groups[0].Rules = nil }},
		{"no alert", func(f *RuleFile) { f.Groups[0].Rules[0].Alert = "" }},
		{"invalid alert", func(f *RuleFile) { f.Groups[0].Rules[0].Alert = "bad name" }},
		{"guided no spec", func(f *RuleFile) {
			f.Groups[0].Rules[0].Mode = ModeGuided
			f.Groups[0].Rules[0].Spec = nil
		}},
		{"duplicate alert", func(f *RuleFile) {
			f.Groups[0].Rules = append(f.Groups[0].Rules, f.Groups[0].Rules[0])
		}},
		{"negative duration", func(f *RuleFile) {
			f.Groups[0].Rules[0].Mode = ModePromQL
			f.Groups[0].Rules[0].Spec = nil
			f.Groups[0].Rules[0].Expr = "up"
			f.Groups[0].Rules[0].For = Duration(-time.Second)
		}},
		{"promql no expr", func(f *RuleFile) {
			f.Groups[0].Rules[0].Mode = ModePromQL
			f.Groups[0].Rules[0].Spec = nil
			f.Groups[0].Rules[0].Expr = ""
		}},
		{"bad mode", func(f *RuleFile) { f.Groups[0].Rules[0].Mode = "bogus" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := cloned()
			tc.mutate(file)
			if err := file.Validate(); err == nil {
				t.Fatalf("expected error: %#v", file)
			}
		})
	}

	if _, err := ParseRuleFile([]byte("version: 2\ngroups: []\n")); err == nil {
		t.Fatal("unsupported version should fail")
	}
	if _, err := ParseRuleFile([]byte(":::")); err == nil {
		t.Fatal("invalid YAML should fail")
	}
	if interval := (RuleGroup{}).IntervalOrDefault(); interval != time.Minute {
		t.Fatalf("default interval = %s", interval)
	}
	if interval := (RuleGroup{Interval: Duration(2 * time.Minute)}).IntervalOrDefault(); interval != 2*time.Minute {
		t.Fatalf("custom interval = %s", interval)
	}
}

func TestRuleStoreBranches(t *testing.T) {
	ctx := context.Background()
	store := tierAStore(t)

	if _, err := store.GetRuleGroup(ctx, "default", "payments", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing group err = %v", err)
	}
	tierAWriteFile(t, store, store.rulePath("default", "payments", "broken"), "::: not yaml")
	if _, err := store.GetRuleGroup(ctx, "default", "payments", "broken"); err == nil {
		t.Fatal("corrupt group should fail")
	}

	file := tierARuleFile()
	if err := store.PutRuleGroup(ctx, "default", "payments", "checkout", file); err != nil {
		t.Fatal(err)
	}
	// Invalid files are rejected before writing.
	bad := tierARuleFile()
	bad.Groups[0].Name = ""
	if err := store.PutRuleGroup(ctx, "default", "payments", "bad", bad); err == nil {
		t.Fatal("invalid file should fail")
	}

	// Add a group without tenant/partition annotations so Get fills them in.
	tierAWriteFile(t, store, store.rulePath("default", "search", "legacy"), `version: 1
groups:
  - name: legacy
    partition: search
    rules:
      - alert: Legacy
        mode: promql
        expr: up
`)
	groups, err := store.ListRuleGroups(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %#v", groups)
	}
	var legacy *RuleFile
	for _, ref := range groups {
		if ref.Group == "legacy" {
			legacy = ref.File
		}
	}
	if legacy == nil || legacy.Groups[0].Tenant != "default" || legacy.Groups[0].Partition != "search" {
		t.Fatalf("legacy group = %#v", legacy)
	}

	// Tenant-scoped listing and corrupt entries are skipped.
	groups, err = store.ListRuleGroups(ctx, "default")
	if err != nil || len(groups) != 2 {
		t.Fatalf("tenant groups = %#v err=%v", groups, err)
	}
	groups, err = store.ListRuleGroups(ctx, "other")
	if err != nil || len(groups) != 0 {
		t.Fatalf("other tenant groups = %#v err=%v", groups, err)
	}
	tierAWriteFile(t, store, store.rulePath("default", "payments", "notes.txt"), "ignored")
	groups, err = store.ListRuleGroups(ctx, "default")
	if err != nil || len(groups) != 2 {
		t.Fatalf("non-yaml groups = %#v err=%v", groups, err)
	}

	if err := store.DeleteRuleGroup(ctx, "default", "payments", "checkout"); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRuleGroup(ctx, "default", "payments", "never"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing group err = %v", err)
	}

	empty := tierAStore(t)
	if groups, err := empty.ListRuleGroups(ctx, ""); err != nil || groups != nil {
		t.Fatalf("empty groups = %#v err=%v", groups, err)
	}
}

func TestRuleNumericHelpers(t *testing.T) {
	if got := prometheusResultSlice(nil); got != nil {
		t.Fatalf("nil result = %#v", got)
	}
	unwrapped := prometheusResultSlice(map[string]any{"result": []any{"a"}})
	if len(unwrapped) != 1 {
		t.Fatalf("unwrapped = %#v", unwrapped)
	}
	enveloped := prometheusResultSlice(map[string]any{"data": map[string]any{"result": []any{"a"}}})
	if len(enveloped) != 1 {
		t.Fatalf("enveloped = %#v", enveloped)
	}

	if _, _, err := promSampleValue(map[string]any{}); err == nil {
		t.Fatal("malformed sample should fail")
	}
	if _, _, err := promSampleValue(map[string]any{"value": []any{"bad", 1.0}}); err == nil {
		t.Fatal("bad timestamp should fail")
	}
	if _, _, err := promSampleValue(map[string]any{"value": []any{1.0, "bad"}}); err == nil {
		t.Fatal("bad value should fail")
	}
	if value, ts, err := promSampleValue(map[string]any{"value": []any{1.5, "2.5"}}); err != nil || value != 2.5 || ts != 1.5 {
		t.Fatalf("sample = %v %v %v", value, ts, err)
	}
	if _, err := numericValue(true); err == nil {
		t.Fatal("bool should fail numeric conversion")
	}
	if _, err := numericValue("nope"); err == nil {
		t.Fatal("bad string should fail")
	}
}

func TestDurationJSONBranches(t *testing.T) {
	var duration Duration
	if err := json.Unmarshal([]byte(`"90s"`), &duration); err != nil || time.Duration(duration) != 90*time.Second {
		t.Fatalf("string duration = %s %v", time.Duration(duration), err)
	}
	if err := json.Unmarshal([]byte(`12`), &duration); err != nil || time.Duration(duration) != 12*time.Second {
		t.Fatalf("numeric duration = %s %v", time.Duration(duration), err)
	}
	if err := json.Unmarshal([]byte(`"nope"`), &duration); err == nil {
		t.Fatal("bad string duration should fail")
	}
	if err := json.Unmarshal([]byte(`true`), &duration); err == nil {
		t.Fatal("bool duration should fail")
	}
	data, err := json.Marshal(Duration(2 * time.Minute))
	if err != nil || string(data) != `"2m"` {
		t.Fatalf("marshal = %s %v", data, err)
	}
}
