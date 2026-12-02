package alerting

import (
	"testing"
	"time"
)

func TestSilenceHelpers(t *testing.T) {
	t.Parallel()

	if silenceStateRank("active") != 1 || silenceStateRank("pending") != 2 || silenceStateRank("expired") != 3 {
		t.Fatal("silenceStateRank is wrong")
	}

	silence := Silence{
		Matchers: []Matcher{
			{Name: "service", Operator: "=", Value: "api"},
			{Name: "env", Value: "prod"},
		},
	}
	if !silenceMatchesFilter(silence, nil) {
		t.Fatal("empty filter did not match")
	}
	if !silenceMatchesFilter(silence, []Matcher{{Name: "service", Value: "api"}}) {
		t.Fatal("default operator did not match")
	}
	if silenceMatchesFilter(silence, []Matcher{{Name: "service", Value: "web"}}) {
		t.Fatal("mismatched value matched")
	}
	if silenceMatchesFilter(silence, []Matcher{{Name: "missing", Value: "x"}}) {
		t.Fatal("missing matcher matched")
	}
	if silenceMatchesFilter(silence, []Matcher{{Name: "service", Operator: "=~", Value: "api"}}) {
		t.Fatal("operator mismatch matched")
	}
}

func TestParseAlertmanagerMatchers(t *testing.T) {
	t.Parallel()

	matchers, err := parseAlertmanagerMatchers([]string{
		`foo="bar"`,
		`tier=~"prod|stage"`,
		`region!=us-east-1`,
		`env!='dev'`,
		`  `,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(matchers) != 4 {
		t.Fatalf("matchers = %+v", matchers)
	}
	if matchers[0].Name != "foo" || matchers[0].Value != "bar" || matchers[0].Operator != "=" {
		t.Fatalf("matcher[0] = %+v", matchers[0])
	}
	if matchers[1].Operator != "=~" || matchers[1].Value != "prod|stage" {
		t.Fatalf("matcher[1] = %+v", matchers[1])
	}
	if matchers[2].Operator != "!=" || matchers[2].Value != "us-east-1" {
		t.Fatalf("matcher[2] = %+v", matchers[2])
	}
	if matchers[3].Value != "dev" {
		t.Fatalf("matcher[3] = %+v", matchers[3])
	}

	for _, bad := range [][]string{
		{"foo"},
		{"foo=~["},
	} {
		if _, err := parseAlertmanagerMatchers(bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
}

func TestParseReceiverFilter(t *testing.T) {
	t.Parallel()

	if re, err := parseReceiverFilter(""); err != nil || re != nil {
		t.Fatalf("empty = %v, %v", re, err)
	}
	re, err := parseReceiverFilter("pager.*")
	if err != nil || !re.MatchString("pagerduty") || re.MatchString("xpagerduty") {
		t.Fatalf("filter = %v, %v", re, err)
	}
	if _, err := parseReceiverFilter("["); err == nil {
		t.Fatal("invalid filter accepted")
	}
}

func TestMatcherAndBoolHelpers(t *testing.T) {
	t.Parallel()

	matchers := []Matcher{{Name: "service", Operator: "=", Value: "api"}}
	if !matchAlertmanagerMatchers(matchers, map[string]string{"service": "api"}) {
		t.Fatal("matcher did not match labels")
	}
	if matchAlertmanagerMatchers(matchers, map[string]string{"service": "web"}) {
		t.Fatal("matcher matched wrong labels")
	}

	if !queryBoolDefault(" ", true) || !queryBoolDefault("true", false) || queryBoolDefault("false", true) {
		t.Fatal("queryBoolDefault is wrong")
	}
	if !queryBoolDefault("not-a-bool", true) {
		t.Fatal("queryBoolDefault fallback is wrong")
	}

	labels := map[string]string{}
	setIfMissing(labels, "a", "1")
	setIfMissing(labels, "a", "2")
	setIfMissing(labels, "b", " ")
	if labels["a"] != "1" || len(labels) != 1 {
		t.Fatalf("labels = %v", labels)
	}

	converted := alertmanagerMatchers([]Matcher{
		{Name: "a", Value: "1"},
		{Name: "b", Operator: "=~", Value: "x"},
		{Name: "c", Operator: "!=", Value: "y"},
		{Name: "d", Operator: "!~", Value: "z"},
	})
	if len(converted) != 4 {
		t.Fatalf("converted = %+v", converted)
	}
	if !converted[0].IsEqual || converted[0].IsRegex {
		t.Fatalf("default matcher = %+v", converted[0])
	}
	if !converted[1].IsRegex || !converted[1].IsEqual {
		t.Fatalf("regex matcher = %+v", converted[1])
	}
	if converted[2].IsEqual || converted[2].IsRegex {
		t.Fatalf("not-equal matcher = %+v", converted[2])
	}
	if !converted[3].IsRegex || converted[3].IsEqual {
		t.Fatalf("not-regex matcher = %+v", converted[3])
	}
}

func TestAlertmanagerSilenceState(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		silence Silence
		want    string
	}{
		{"pending", Silence{StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)}, "pending"},
		{"active", Silence{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, "active"},
		{"expired", Silence{StartsAt: now.Add(-time.Hour), EndsAt: now.Add(-time.Minute)}, "expired"},
	}
	for _, tt := range tests {
		got := alertmanagerSilence(tt.silence, now)
		if got.Status.State != tt.want {
			t.Fatalf("%s: state = %q", tt.name, got.Status.State)
		}
	}
}
