package translate

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLogQLToBigQueryBranches(t *testing.T) {
	if _, err := LogQLToBigQuery(LogQuery{Selector: `{}`}, BQConfig{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("missing table err = %v", err)
	}

	query, err := LogQLToBigQuery(LogQuery{
		Selector: `{service!="api", message!~"err.*", path=~"^/a$"}`,
		LineFilters: []LogLineFilter{
			{Op: "!=", Value: "debug"},
			{Op: "!~", Value: "ignore.*"},
		},
	}, BQConfig{
		Table:  "logs",
		Schema: map[string]string{"service": "svc", "body": " ", "message": "msg"},
	})
	if err != nil {
		t.Fatalf("LogQLToBigQuery: %v", err)
	}
	for _, want := range []string{
		"svc != 'api'",
		`NOT REGEXP_CONTAINS(msg, r"err.*")`,
		`REGEXP_CONTAINS(path, r"^/a$")`,
		"STRPOS(body, 'debug') = 0",
		`NOT REGEXP_CONTAINS(body, r"ignore.*")`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}

	if _, err := LogQLToBigQuery(LogQuery{
		Selector:    `{}`,
		LineFilters: []LogLineFilter{{Op: "|>", Value: "x"}},
	}, BQConfig{Table: "logs"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("line filter err = %v", err)
	}
}

func TestBQHelpers(t *testing.T) {
	if got := bqField(map[string]string{"body": "payload"}, "body"); got != "payload" {
		t.Fatalf("bqField = %q", got)
	}
	if got := bqField(map[string]string{"body": ""}, "body"); got != "body" {
		t.Fatalf("bqField fallback = %q", got)
	}
	if got := bqRegex(`a\b"c`); got != `r"a\\b\"c"` {
		t.Fatalf("bqRegex = %q", got)
	}
}

func TestLogQLToESQLBranches(t *testing.T) {
	query, err := LogQLToESQL(LogQuery{
		Selector: `{service!~"api.*", level!="debug"}`,
		LineFilters: []LogLineFilter{
			{Op: "!=", Value: "debug"},
			{Op: "|~", Value: "err.*"},
		},
	}, ESConfig{
		Index:  "logs-*",
		Schema: map[string]string{"level": "severity", "body": ""},
	})
	if err != nil {
		t.Fatalf("LogQLToESQL: %v", err)
	}
	for _, want := range []string{
		`NOT (resource.attributes.service.name RLIKE "^(?s:api.*)$")`,
		`severity != "debug"`,
		`NOT (body.text LIKE "*debug*")`,
		`body.text RLIKE "err.*"`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}

	if _, err := LogQLToESQL(LogQuery{
		Selector:    `{}`,
		LineFilters: []LogLineFilter{{Op: "|>", Value: "x"}},
	}, ESConfig{Index: "logs-*"}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("line filter err = %v", err)
	}
}

func TestESQLHelpers(t *testing.T) {
	if got := esField(DefaultESSchema(), "body"); got != "body.text" {
		t.Fatalf("esField body = %q", got)
	}
	if got := esField(map[string]string{}, "body"); got != "body.text" {
		t.Fatalf("esField default body = %q", got)
	}
	if got := esField(map[string]string{"body": "message"}, "body"); got != "message" {
		t.Fatalf("esField override = %q", got)
	}
	if got := esString(`a"b\c`); got != `"a\"b\\c"` {
		t.Fatalf("esString = %q", got)
	}
	if got := likeContains(`a*b?c\d`); got != `*a\*b\?c\\d*` {
		t.Fatalf("likeContains = %q", got)
	}
	if got := anchorRegex("^a.*$"); got != "^(?s:a.*)$" {
		t.Fatalf("anchorRegex = %q", got)
	}
	if got := anchorRegex("b.*"); got != "^(?s:b.*)$" {
		t.Fatalf("anchorRegex plain = %q", got)
	}
}

func TestParseSelectorEdges(t *testing.T) {
	if matchers, err := ParseSelector("  {   }  "); err != nil || len(matchers) != 0 {
		t.Fatalf("empty selector = %#v %v", matchers, err)
	}
	matchers, err := ParseSelector(`{a="1",,b="2"}`)
	if err != nil || len(matchers) != 2 {
		t.Fatalf("blank parts = %#v %v", matchers, err)
	}
	for _, selector := range []string{
		`{="x"}`,
		`{a="unterminated}`,
		`{a}`,
		`{1bad="x"}`,
	} {
		if _, err := ParseSelector(selector); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("%s err = %v", selector, err)
		}
	}
	// A trailing escape is swallowed by the unquoter.
	matchers, err = ParseSelector(`{a="x\"}`)
	if err != nil {
		t.Fatalf("escaped selector: %v", err)
	}
	if matchers[0].Value != "x" {
		t.Fatalf("escaped value = %q", matchers[0].Value)
	}
}

func TestTraceQueryEmpty(t *testing.T) {
	if !(TraceQuery{}).Empty() {
		t.Fatal("zero query should be empty")
	}
	for _, query := range []TraceQuery{
		{Service: "a"},
		{Tags: []TraceTag{{Key: "k"}}},
		{Exists: []string{"k"}},
		{Absent: []string{"k"}},
		{NotTags: []TraceTag{{Key: "k"}}},
		{RootOnly: true},
		{MatchAll: true},
		{MatchNone: true},
		{MinSpanDuration: time.Second},
		{MaxSpanDuration: time.Second},
	} {
		if query.Empty() {
			t.Fatalf("query should not be empty: %#v", query)
		}
	}
}

func TestParseTraceQLBranches(t *testing.T) {
	cases := []struct {
		raw   string
		check func(t *testing.T, q TraceQuery)
	}{
		{
			raw: `{false}`,
			check: func(t *testing.T, q TraceQuery) {
				if !q.MatchNone {
					t.Fatalf("want MatchNone: %#v", q)
				}
			},
		},
		{
			raw: `{nestedSetParent = -1}`,
			check: func(t *testing.T, q TraceQuery) {
				if !q.RootOnly {
					t.Fatalf("want RootOnly: %#v", q)
				}
			},
		},
		{
			raw: `{a != nil && b = nil}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.Exists) != 1 || q.Exists[0] != "a" || len(q.Absent) != 1 || q.Absent[0] != "b" {
					t.Fatalf("got %#v", q)
				}
			},
		},
		{
			raw: `{name !~ "GET .*"}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.NotTags) != 1 || q.NotTags[0].Regex == nil {
					t.Fatalf("got %#v", q)
				}
			},
		},
		{
			raw: `{span.name="op" && span.status="ok" && status.code="unset"}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.Tags) != 3 {
					t.Fatalf("got %#v", q)
				}
				if q.Tags[0].Key != "name" || q.Tags[1].Value != "STATUS_CODE_OK" || q.Tags[2].Value != "STATUS_CODE_UNSET" {
					t.Fatalf("got %#v", q.Tags)
				}
			},
		},
		{
			raw: `{span.kind="client" && kind="producer" && kind="consumer" && kind="internal" && kind="unspecified"}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.Tags) != 5 {
					t.Fatalf("got %#v", q.Tags)
				}
				for i, want := range []string{"SPAN_KIND_CLIENT", "SPAN_KIND_PRODUCER", "SPAN_KIND_CONSUMER", "SPAN_KIND_INTERNAL", "SPAN_KIND_UNSPECIFIED"} {
					if q.Tags[i].Value != want {
						t.Fatalf("tag %d = %q, want %q", i, q.Tags[i].Value, want)
					}
				}
			},
		},
		{
			raw: `{resource.service="guardian"}`,
			check: func(t *testing.T, q TraceQuery) {
				if q.Service != "guardian" {
					t.Fatalf("got %#v", q)
				}
			},
		},
		{
			raw: `{name="a \"quoted\" value"}`,
			check: func(t *testing.T, q TraceQuery) {
				if q.Tags[0].Value != `a "quoted" value` {
					t.Fatalf("value = %q", q.Tags[0].Value)
				}
			},
		},
		{
			raw: `{kind=server || kind=client}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.Tags) != 1 || q.Tags[0].Regex == nil {
					t.Fatalf("got %#v", q)
				}
				if !q.Tags[0].Regex.MatchString("server") || !q.Tags[0].Regex.MatchString("client") {
					t.Fatalf("regex = %v", q.Tags[0].Regex)
				}
			},
		},
		{
			raw: `{name =~ "a.*" || name="b"}`,
			check: func(t *testing.T, q TraceQuery) {
				if len(q.Tags) != 1 || !q.Tags[0].Regex.MatchString("abc") || !q.Tags[0].Regex.MatchString("b") {
					t.Fatalf("got %#v", q)
				}
			},
		},
		{
			raw: `{duration > 1s && duration < 2s}`,
			check: func(t *testing.T, q TraceQuery) {
				if q.MinSpanDuration != time.Second || q.MaxSpanDuration != 2*time.Second {
					t.Fatalf("got %#v", q)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			query, err := ParseTraceQL(tc.raw)
			if err != nil {
				t.Fatalf("ParseTraceQL(%q): %v", tc.raw, err)
			}
			tc.check(t, query)
		})
	}
}

func TestParseTraceQLRejections(t *testing.T) {
	for _, raw := range []string{
		`{a={b}}`,
		`{foo bar}`,
		`{ ="x"}`,
		`{a < 1}`,
		`{a =~ nil}`,
		`{duration != 1s}`,
		`{duration >= }`,
		`{a="x" || a!="y"}`,
		`{a="x" || a=nil}`,
		`{a="x" || b="y"}`,
		`{ || }`,
		`{true}`,
		`{a="unterminated}`,
		`{a=}`,
		`{a=foo bar}`,
		`{a='quoted'}`,
	} {
		if _, err := ParseTraceQL(raw); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("ParseTraceQL(%q) err = %v, want ErrUnsupported", raw, err)
		}
	}
}

func TestNormalizeTraceKeyAndValue(t *testing.T) {
	aliases := map[string]string{
		".service":              "service.name",
		"service.name":          "service.name",
		"resource.service.name": "service.name",
		"span.name":             "name",
		"span.status":           "status",
		"status.code":           "status",
		"span.kind":             "kind",
		"resource.service":      "service.name",
		"custom.attr":           "custom.attr",
	}
	for input, want := range aliases {
		if got := NormalizeTraceKey(input); got != want {
			t.Fatalf("NormalizeTraceKey(%q) = %q, want %q", input, got, want)
		}
	}
	cases := map[string]string{
		"error":       "STATUS_CODE_ERROR",
		"ok":          "STATUS_CODE_OK",
		"unset":       "STATUS_CODE_UNSET",
		"server":      "SPAN_KIND_SERVER",
		"client":      "SPAN_KIND_CLIENT",
		"producer":    "SPAN_KIND_PRODUCER",
		"consumer":    "SPAN_KIND_CONSUMER",
		"internal":    "SPAN_KIND_INTERNAL",
		"unspecified": "SPAN_KIND_UNSPECIFIED",
	}
	for input, want := range cases {
		var key string
		if strings.HasPrefix(want, "STATUS") {
			key = "status"
		} else {
			key = "kind"
		}
		if got := normalizeTraceValue(key, input); got != want {
			t.Fatalf("normalizeTraceValue(%q, %q) = %q, want %q", key, input, got, want)
		}
	}
	if got := normalizeTraceValue("custom", "value"); got != "value" {
		t.Fatalf("custom value = %q", got)
	}
}

func TestContainsUnquotedBraceAndSplit(t *testing.T) {
	if !containsUnquotedBrace(`a={b}`) {
		t.Fatal("expected a brace")
	}
	if containsUnquotedBrace(`a="{b}"`) {
		t.Fatal("quoted brace should not count")
	}
	parts := splitTraceQLClauses(`a="x && y" && b="z"`, "&&")
	if len(parts) != 2 {
		t.Fatalf("parts = %#v", parts)
	}
	escaped := splitTraceQLClauses(`a="x \" && y" && b`, "&&")
	if len(escaped) != 2 {
		t.Fatalf("escaped parts = %#v", escaped)
	}
}
