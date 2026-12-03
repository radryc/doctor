package proxy

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/tempo"
)

type windowTraceUpstream struct {
	fakeTracesUpstream
	windowRecords []segment.TraceRecord
	windowFound   bool
	windowErr     error
	windowCalls   int
}

func (w *windowTraceUpstream) GetTraceWindow(context.Context, string, string, time.Time, time.Time) ([]segment.TraceRecord, bool, error) {
	w.windowCalls++
	return w.windowRecords, w.windowFound, w.windowErr
}

type spanSetUpstream struct {
	fakeTracesUpstream
	sets map[string]tempo.SpanSet
	err  error
}

func (s *spanSetUpstream) SearchSpanSets(context.Context, string, TraceSearch, int) (map[string]tempo.SpanSet, error) {
	return s.sets, s.err
}

type scopeUpstream struct {
	fakeTracesUpstream
	scopes []tempo.TagScope
	err    error
}

func (s *scopeUpstream) TraceTagScopes(context.Context, string) ([]tempo.TagScope, error) {
	return s.scopes, s.err
}

// bareTraceUpstream implements only the base TracesUpstream.
type bareTraceUpstream struct{}

func (bareTraceUpstream) Name() string { return "bare" }
func (bareTraceUpstream) ListServices(context.Context, string) ([]string, error) {
	return nil, nil
}
func (bareTraceUpstream) SearchTraces(context.Context, string, TraceSearch) ([]TraceSummary, error) {
	return nil, nil
}
func (bareTraceUpstream) GetTrace(context.Context, string, string) ([]segment.TraceRecord, bool, error) {
	return nil, false, nil
}

func newManualTraceRouter(t *testing.T, cfg RouterConfig, backends map[string]Backend, upstreams map[string]TracesUpstream) *Router {
	t.Helper()
	router := NewRouter(cfg, nil)
	for name, upstream := range upstreams {
		if err := router.Register(backends[name], Upstreams{Traces: upstream}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	return router
}

func TestListServicesUnion(t *testing.T) {
	a := &fakeTracesUpstream{name: "a", services: []string{"api", "worker"}}
	b := &fakeTracesUpstream{name: "b", services: []string{"api", ""}}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"a": {Name: "a", Kind: KindTempo, BaseURL: "http://a", Signals: []Signal{SignalTraces}},
			"b": {Name: "b", Kind: KindTempo, BaseURL: "http://b", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"a": a, "b": b},
	)
	services, warnings, err := router.ListServices(context.Background(), "t")
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ListServices: %v %#v", err, warnings)
	}
	if len(services) != 2 || services[0] != "api" || services[1] != "worker" {
		t.Fatalf("services = %#v", services)
	}

	// Remote failures become warnings.
	failing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"a": {Name: "a", Kind: KindTempo, BaseURL: "http://a", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"a": &fakeTracesUpstream{name: "a", err: errors.New("boom")}},
	)
	if _, warnings, err := failing.ListServices(context.Background(), "t"); err != nil || len(warnings) == 0 {
		t.Fatalf("remote ListServices = %#v %v", warnings, err)
	}

	// Local failures are fatal.
	localFailing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"monofs": {Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"monofs": &fakeTracesUpstream{name: "monofs", err: errors.New("boom")}},
	)
	if _, _, err := localFailing.ListServices(context.Background(), "t"); err == nil {
		t.Fatal("local ListServices failure should be fatal")
	}

	if services, _, err := (&Router{}).ListServices(context.Background(), "t"); err != nil || len(services) != 0 {
		t.Fatalf("empty router ListServices = %#v %v", services, err)
	}
}

func TestSearchTracesNoTargets(t *testing.T) {
	router := NewRouter(RouterConfig{}, nil)
	if summaries, warnings, err := router.SearchTraces(context.Background(), "t", TraceSearch{}); err != nil || summaries != nil || warnings != nil {
		t.Fatalf("no targets = %#v %#v %v", summaries, warnings, err)
	}
	// TraceQL without targets returns an empty result.
	if summaries, _, err := router.SearchTraces(context.Background(), "t", TraceSearch{TraceQL: `{name="x"}`}); err != nil || summaries != nil {
		t.Fatalf("traceql no targets = %#v %v", summaries, err)
	}
}

func TestSearchTracesTraceQLFallbackAndWarnings(t *testing.T) {
	capable := &fakeTraceQLUpstream{fakeTracesUpstream: fakeTracesUpstream{name: "tempo"}, traceql: []TraceSummary{{TraceID: "t1"}}}
	plain := &fakeTracesUpstream{name: "plain", summaries: []TraceSummary{{TraceID: "t2"}}}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"tempo": {Name: "tempo", Kind: KindTempo, BaseURL: "http://tempo", Signals: []Signal{SignalTraces}},
			"plain": {Name: "plain", Kind: KindTempo, BaseURL: "http://plain", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"tempo": capable, "plain": plain},
	)
	if summaries, warnings, err := router.SearchTraces(context.Background(), "t", TraceSearch{TraceQL: `{name="x"}`}); err != nil || len(warnings) != 0 || len(summaries) != 2 {
		t.Fatalf("mixed traceql = %#v %#v %v", summaries, warnings, err)
	}

	// A TraceQL subset the fallback cannot express warns per non-capable backend.
	capable.queries = nil
	summaries, warnings, err := router.SearchTraces(context.Background(), "t", TraceSearch{TraceQL: `{a < 1}`})
	if err != nil || len(summaries) != 1 || len(warnings) != 1 || !strings.Contains(warnings[0].Message, "TraceQL is not supported") {
		t.Fatalf("unsupported fallback = %#v %#v %v", summaries, warnings, err)
	}

	// Without a capable backend the same query fails.
	plainOnly := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"plain": {Name: "plain", Kind: KindTempo, BaseURL: "http://plain", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"plain": plain},
	)
	if _, _, err := plainOnly.SearchTraces(context.Background(), "t", TraceSearch{TraceQL: `{a < 1}`}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported subset err = %v", err)
	}
	// A false clause matches nothing.
	if summaries, _, err := plainOnly.SearchTraces(context.Background(), "t", TraceSearch{TraceQL: `{false}`}); err != nil || summaries != nil {
		t.Fatalf("false clause = %#v %v", summaries, err)
	}
}

func TestSearchTracesProviderKindFilter(t *testing.T) {
	tempo := &fakeTracesUpstream{name: "tempo", summaries: []TraceSummary{{TraceID: "t1"}}}
	awsUp := &fakeTracesUpstream{name: "aws", summaries: []TraceSummary{{TraceID: "t2"}}}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"tempo": {Name: "tempo", Kind: KindTempo, BaseURL: "http://tempo", Signals: []Signal{SignalTraces}},
			"aws":   {Name: "aws", Kind: KindAWS, Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"tempo": tempo, "aws": awsUp},
	)
	summaries, _, err := router.SearchTraces(context.Background(), "t", TraceSearch{Tags: []TraceTag{{Key: "source", Value: "aws"}}})
	if err != nil {
		t.Fatalf("provider search: %v", err)
	}
	if len(summaries) != 1 || summaries[0].TraceID != "t2" {
		t.Fatalf("provider search = %#v", summaries)
	}
}

func TestGetTraceWindowBranches(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	window := &windowTraceUpstream{
		fakeTracesUpstream: fakeTracesUpstream{name: "window"},
		windowRecords:      []segment.TraceRecord{traceSpan("t1", "s1", "api", base)},
		windowFound:        true,
	}
	plain := &fakeTracesUpstream{name: "plain", records: []segment.TraceRecord{traceSpan("t1", "s2", "api", base)}}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"window": {Name: "window", Kind: KindTempo, BaseURL: "http://window", Signals: []Signal{SignalTraces}},
			"plain":  {Name: "plain", Kind: KindTempo, BaseURL: "http://plain", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"window": window, "plain": plain},
	)
	records, _, err := router.GetTraceWindow(context.Background(), "t", "t1", base.Add(-time.Minute), base.Add(time.Minute))
	if err != nil || len(records) != 2 {
		t.Fatalf("GetTraceWindow = %#v %v", records, err)
	}
	if window.windowCalls != 1 {
		t.Fatalf("window calls = %d", window.windowCalls)
	}

	// No targets.
	if records, _, err := (&Router{}).GetTraceWindow(context.Background(), "t", "t1", time.Time{}, time.Time{}); err != nil || records != nil {
		t.Fatalf("no-target window = %#v %v", records, err)
	}

	// Not found everywhere returns nil records.
	notFound := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"plain": {Name: "plain", Kind: KindTempo, BaseURL: "http://plain", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"plain": &fakeTracesUpstream{name: "plain"}},
	)
	if records, _, err := notFound.GetTraceWindow(context.Background(), "t", "missing", time.Time{}, time.Time{}); err != nil || records != nil {
		t.Fatalf("not found = %#v %v", records, err)
	}

	// A local error is returned when nothing was found.
	localErr := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"monofs": {Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"monofs": &fakeTracesUpstream{name: "monofs", err: errors.New("local")}},
	)
	if _, warnings, err := localErr.GetTraceWindow(context.Background(), "t", "t1", time.Time{}, time.Time{}); err == nil || len(warnings) != 1 {
		t.Fatalf("local window error = %#v %v", warnings, err)
	}
}

func TestTraceTagsAndValuesBranches(t *testing.T) {
	tagged := &fakeTracesUpstream{name: "tagged", tags: []string{"service.name", ""}, tagValues: []string{"api", ""}}
	bare := bareTraceUpstream{}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"tagged": {Name: "tagged", Kind: KindTempo, BaseURL: "http://tagged", Signals: []Signal{SignalTraces}},
			"bare":   {Name: "bare", Kind: KindTempo, BaseURL: "http://bare", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"tagged": tagged, "bare": bare},
	)
	tags, _, err := router.TraceTags(context.Background(), "t")
	if err != nil || len(tags) != 1 || tags[0] != "service.name" {
		t.Fatalf("tags = %#v %v", tags, err)
	}
	values, _, err := router.TraceTagValues(context.Background(), "t", "service.name")
	if err != nil || len(values) != 1 || values[0] != "api" {
		t.Fatalf("values = %#v %v", values, err)
	}

	// Remote tag errors warn; local tag errors are fatal.
	failing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"tagged": {Name: "tagged", Kind: KindTempo, BaseURL: "http://tagged", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"tagged": &fakeTracesUpstream{name: "tagged", err: errors.New("boom")}},
	)
	if _, warnings, err := failing.TraceTags(context.Background(), "t"); err != nil || len(warnings) == 0 {
		t.Fatalf("tag error = %#v %v", warnings, err)
	}
	if _, _, err := failing.TraceTagValues(context.Background(), "t", "x"); err != nil {
		t.Fatalf("tag values error should warn: %v", err)
	}
	localFailing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"monofs": {Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"monofs": &fakeTracesUpstream{name: "monofs", err: errors.New("boom")}},
	)
	if _, _, err := localFailing.TraceTags(context.Background(), "t"); err == nil {
		t.Fatal("local tag failure should be fatal")
	}
}

func TestSearchSpanSetsMerges(t *testing.T) {
	a := &spanSetUpstream{
		fakeTracesUpstream: fakeTracesUpstream{name: "a"},
		sets: map[string]tempo.SpanSet{"t1": {
			Spans:   []tempo.SearchSpan{{SpanID: "s1"}},
			Matched: 1,
		}},
	}
	b := &spanSetUpstream{
		fakeTracesUpstream: fakeTracesUpstream{name: "b"},
		sets: map[string]tempo.SpanSet{"t1": {
			Spans:   []tempo.SearchSpan{{SpanID: "s1"}, {SpanID: "s2"}},
			Matched: 3,
		}, "t2": {
			Spans: []tempo.SearchSpan{{SpanID: "s3"}},
		}},
	}
	bare := bareTraceUpstream{}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"a":    {Name: "a", Kind: KindTempo, BaseURL: "http://a", Signals: []Signal{SignalTraces}},
			"b":    {Name: "b", Kind: KindTempo, BaseURL: "http://b", Signals: []Signal{SignalTraces}},
			"bare": {Name: "bare", Kind: KindTempo, BaseURL: "http://bare", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"a": a, "b": b, "bare": bare},
	)
	sets, _, err := router.SearchSpanSets(context.Background(), "t", TraceSearch{}, 10)
	if err != nil {
		t.Fatalf("SearchSpanSets: %v", err)
	}
	if len(sets) != 2 {
		t.Fatalf("sets = %#v", sets)
	}
	if got := sets["t1"]; len(got.Spans) != 2 || got.Matched != 3 {
		t.Fatalf("t1 = %#v", got)
	}

	failing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"a": {Name: "a", Kind: KindTempo, BaseURL: "http://a", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"a": &spanSetUpstream{fakeTracesUpstream: fakeTracesUpstream{name: "a"}, err: errors.New("boom")}},
	)
	if _, warnings, err := failing.SearchSpanSets(context.Background(), "t", TraceSearch{}, 10); err != nil || len(warnings) == 0 {
		t.Fatalf("span set error = %#v %v", warnings, err)
	}
}

func TestTraceTagScopesUnion(t *testing.T) {
	scoped := &scopeUpstream{
		fakeTracesUpstream: fakeTracesUpstream{name: "scoped"},
		scopes: []tempo.TagScope{
			{Name: "intrinsic", Tags: []string{"name"}},
			{Name: "", Tags: []string{"custom"}},
			{Name: "unknown", Tags: []string{"ignored"}},
		},
	}
	plain := &fakeTracesUpstream{name: "plain", tags: []string{"service.name", "k8s.pod.name", "http.method"}}
	bare := bareTraceUpstream{}
	router := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{
			"scoped": {Name: "scoped", Kind: KindTempo, BaseURL: "http://scoped", Signals: []Signal{SignalTraces}},
			"plain":  {Name: "plain", Kind: KindTempo, BaseURL: "http://plain", Signals: []Signal{SignalTraces}},
			"bare":   {Name: "bare", Kind: KindTempo, BaseURL: "http://bare", Signals: []Signal{SignalTraces}},
		},
		map[string]TracesUpstream{"scoped": scoped, "plain": plain, "bare": bare},
	)
	scopes, _, err := router.TraceTagScopes(context.Background(), "t")
	if err != nil {
		t.Fatalf("TraceTagScopes: %v", err)
	}
	byName := map[string][]string{}
	for _, scope := range scopes {
		byName[scope.Name] = scope.Tags
	}
	if len(byName["intrinsic"]) != 1 || byName["intrinsic"][0] != "name" {
		t.Fatalf("intrinsic = %#v", byName)
	}
	if len(byName["resource"]) != 2 {
		t.Fatalf("resource = %#v", byName)
	}
	if len(byName["span"]) != 2 {
		t.Fatalf("span = %#v", byName)
	}

	failing := newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"scoped": {Name: "scoped", Kind: KindTempo, BaseURL: "http://scoped", Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"scoped": &scopeUpstream{fakeTracesUpstream: fakeTracesUpstream{name: "scoped"}, err: errors.New("boom")}},
	)
	if _, warnings, err := failing.TraceTagScopes(context.Background(), "t"); err != nil || len(warnings) == 0 {
		t.Fatalf("scope error = %#v %v", warnings, err)
	}
}

func TestClassifyTagScopeAndCollect(t *testing.T) {
	cases := map[string]string{
		"name":         "intrinsic",
		"service.name": "resource",
		"service":      "resource",
		"k8s.pod.name": "resource",
		"aws_region":   "resource",
		"http.method":  "span",
		"custom.attr":  "span",
	}
	for name, want := range cases {
		if got := classifyTagScope(name); got != want {
			t.Fatalf("classifyTagScope(%q) = %q, want %q", name, got, want)
		}
	}
	scopeTags := map[string]map[string]struct{}{"intrinsic": {}}
	collectTagScope(scopeTags, "", []string{"a", ""})
	if _, ok := scopeTags["span"]["a"]; !ok {
		t.Fatalf("collectTagScope = %#v", scopeTags)
	}
	collectTagScope(scopeTags, "custom", []string{"b"})
	if _, ok := scopeTags["custom"]["b"]; !ok {
		t.Fatalf("custom scope = %#v", scopeTags)
	}
	if got := sortedKeys(scopeTags["span"]); len(got) != 1 || got[0] != "a" {
		t.Fatalf("sortedKeys = %#v", got)
	}
}

func TestLocalTraceAccessError(t *testing.T) {
	deny := access.NewGate(access.NewStatic("", "", ""), map[access.Signal]bool{access.SignalTraces: true}, nil, nil)
	router := newManualTraceRouter(t, RouterConfig{Access: deny},
		map[string]Backend{"monofs": {Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"monofs": &fakeTracesUpstream{name: "monofs"}},
	)
	if err := router.LocalTraceAccessError(context.Background()); !errors.Is(err, access.ErrAccessDenied) {
		t.Fatalf("denied local access = %v", err)
	}
	allow := access.NewGate(access.AllowAll{}, map[access.Signal]bool{access.SignalTraces: true}, nil, nil)
	router = newManualTraceRouter(t, RouterConfig{Access: allow},
		map[string]Backend{"monofs": {Name: "monofs", Kind: KindMonoFS, Signals: []Signal{SignalTraces}}},
		map[string]TracesUpstream{"monofs": &fakeTracesUpstream{name: "monofs"}},
	)
	if err := router.LocalTraceAccessError(context.Background()); err != nil {
		t.Fatalf("allowed local access = %v", err)
	}
	if err := (&Router{}).LocalTraceAccessError(context.Background()); err != nil {
		t.Fatalf("no local backend = %v", err)
	}
	// Backends without trace support are skipped.
	router = newManualTraceRouter(t, RouterConfig{},
		map[string]Backend{"prom": {Name: "prom", Kind: KindPrometheus, BaseURL: "http://prom", Signals: []Signal{SignalMetrics}}},
		map[string]TracesUpstream{},
	)
	if err := router.LocalTraceAccessError(context.Background()); err != nil {
		t.Fatalf("metrics-only router = %v", err)
	}
}

func TestTraceTargetsCapAndPolicyScope(t *testing.T) {
	backends := map[string]Backend{}
	upstreams := map[string]TracesUpstream{}
	for _, name := range []string{"tempo-a", "tempo-b"} {
		backends[name] = Backend{Name: name, Kind: KindTempo, BaseURL: "http://" + name, Signals: []Signal{SignalTraces}}
		upstreams[name] = &fakeTracesUpstream{name: name}
	}
	router := newManualTraceRouter(t, RouterConfig{MaxFanoutBackends: 1}, backends, upstreams)
	targets, warnings, err := router.traceTargets(context.Background())
	if err != nil || len(targets) != 1 || len(warnings) == 0 {
		t.Fatalf("capped targets = %#v %#v %v", targets, warnings, err)
	}

	// When trace reads are policy-scoped, the endpoint gate is skipped.
	deny := access.NewGate(access.NewStatic("", "", ""), map[access.Signal]bool{access.SignalTraces: true}, nil, nil)
	router = newManualTraceRouter(t, RouterConfig{Access: deny}, backends, upstreams)
	router.cfg.MaxFanoutBackends = 32
	router.SetTracePolicyScoped(true)
	if targets, _, err := router.traceTargets(context.Background()); err != nil || len(targets) != 2 {
		t.Fatalf("policy-scoped targets = %#v %v", targets, err)
	}
}

func TestParseTraceSearchCriteria(t *testing.T) {
	re := regexp.MustCompile("x")
	criteria := parseTraceSearchCriteria(TraceSearch{
		Tags: []TraceTag{
			{Key: "resource.region", Value: "us-east-1"},
			{Key: "span.k8s.cluster.name", Value: "c1"},
			{Key: "cloud.account.id", Value: "123"},
			{Key: "partition", Value: "p"},
			{Key: "backend", Value: "b"},
			{Key: "name", Value: "", Regex: nil},
			{Key: "regexed", Value: "x", Regex: re},
		},
	})
	if len(criteria.region) != 1 || len(criteria.cluster) != 1 || len(criteria.account) != 1 || len(criteria.partition) != 1 || len(criteria.backend) != 1 {
		t.Fatalf("criteria = %#v", criteria)
	}
	empty := parseTraceSearchCriteria(TraceSearch{Tags: []TraceTag{{Key: "name", Value: " "}}})
	if !empty.isEmpty() {
		t.Fatalf("empty criteria = %#v", empty)
	}
}

func TestForEachTraceTargetCancelAndBreaker(t *testing.T) {
	target := traceTarget{upstreamEntry: upstreamEntry{backend: Backend{Name: "tempo", Kind: KindTempo}, upstreams: Upstreams{Traces: &fakeTracesUpstream{name: "tempo"}}}}

	// A zero-capacity semaphore plus a cancelled context selects the ctx branch.
	router := &Router{cfg: RouterConfig{MaxInflight: 0}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	warnings, err := router.forEachTraceTarget(ctx, []traceTarget{target}, nil, func(context.Context, traceTarget) error { return nil })
	if err != nil || len(warnings) != 1 {
		t.Fatalf("cancelled forEach = %#v %v", warnings, err)
	}

	// An open breaker skips the upstream.
	router = NewRouter(RouterConfig{MaxInflight: 1}, nil)
	router.ReportBackendHealth("tempo", errors.New("dead"))
	warnings, err = router.forEachTraceTarget(context.Background(), []traceTarget{target}, nil, func(context.Context, traceTarget) error { return nil })
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0].Message, "circuit breaker") {
		t.Fatalf("breaker forEach = %#v %v", warnings, err)
	}
}
