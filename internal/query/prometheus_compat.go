package query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/model/histogram"
	promlabels "github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	promparser "github.com/prometheus/prometheus/promql/parser"
	promstorage "github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/util/annotations"
	"github.com/radryc/doctor/internal/buildinfo"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/telemetrylabels"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	doctorPrometheusLookback = 5 * time.Minute
	doctorPrometheusTimeout  = 30 * time.Second
	// maxPrometheusQueryTimeout caps the opt-in ?timeout= value. Normal queries
	// keep the router's short backend timeout; callers that know a query is
	// expensive can request up to this limit for one request.
	maxPrometheusQueryTimeout = 5 * time.Minute
	// defaultPrometheusQueryTimeout bounds requests that do not send ?timeout=.
	// Grafana's Prometheus datasource does not always send one, and without a
	// deadline a slow federation backend can hold the request open for the
	// proxy's full backend timeout.
	defaultPrometheusQueryTimeout = 20 * time.Second
	// maxPrometheusRangePoints mirrors Prometheus' practical limit. Long
	// ranges with tiny steps are rejected before they allocate a huge matrix.
	maxPrometheusRangePoints = 11000
	// maxPrometheusSeries bounds the metric-picker /api/v1/series response.
	maxPrometheusSeries   = 10000
	doctorDiscoveryWindow = 24 * time.Hour
	// doctorDiscoveryScanWindow caps how far back label/series discovery scans.
	// The label vocabulary is stable, so a short recent window yields the same
	// names while keeping the scan (and its memory) small even when Grafana asks
	// for hours or days.
	doctorDiscoveryScanWindow        = 15 * time.Minute
	doctorMetricDiscoveryMatcherName = "__doctor_discovery__"
	doctorMetricDiscoveryModeNames   = "metric_names"
	doctorMetricDiscoveryModeLabels  = "label_names"
	doctorMetricDiscoveryModeValues  = "label_values:"

	// maxDiscoveryScannedRecords bounds how many samples a series-discovery scan
	// reads before stopping. It is a safety valve; the projected label sets are
	// what callers consume.
	maxDiscoveryScannedRecords = 10000

	// maxQueryMetricNames bounds how many stored metric names a single
	// `__name__` matcher (e.g. a regex) may expand to before the query is
	// rejected.
	maxQueryMetricNames = 5_000

	// maxMetricRangePoints bounds the legacy /v1/metrics/range endpoint.
	maxMetricRangePoints = 200_000
)

// maxQueryLoadedSamples and maxQueryLoadedSeries bound how much a PromQL query
// may pull into memory. Samples stream straight into the series index (never
// buffered as records) and the query fails with a 422 once either budget is
// exhausted, so a broad selector cannot OOM the query service.
//
// The defaults accommodate whole-fleet metadata aggregations such as the
// Metrics Drilldown landing query
// (count by (__name__) ({__name__=~".+"})) which scans every stored series in
// the window. Operators can tune them with DOCTOR_PROM_MAX_SAMPLES and
// DOCTOR_PROM_MAX_SERIES.
var (
	maxQueryLoadedSamples = envInt64("DOCTOR_PROM_MAX_SAMPLES", 4_000_000)
	maxQueryLoadedSeries  = int(envInt64("DOCTOR_PROM_MAX_SERIES", 100_000))
)

// maxGlobalLoadedSamples bounds the samples held across ALL concurrent PromQL
// queries. Each querier accounts for the samples it streams and releases them
// on Close, so a burst of broad queries cannot multiply the per-query budget
// into an OOM. 8M samples is roughly 130MB of transient point data.
var (
	maxGlobalLoadedSamples = envInt64("DOCTOR_PROM_GLOBAL_MAX_SAMPLES", 8_000_000)
	globalLoadedSamples    atomic.Int64
)

// envInt64 reads a positive integer environment variable with a fallback.
func envInt64(name string, fallback int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// errMetricQueryTooBroad is returned internally while streaming once a query
// exceeds its sample or series budget. It is translated to
// promql.ErrTooManySamples (HTTP 422) at the query boundary.
var errMetricQueryTooBroad = errors.New("metric query exceeds the configured sample/series budget")

// errDiscoveryScanLimit is returned internally when a discovery scan hits its
// record budget and is treated as a successful partial result.
var errDiscoveryScanLimit = errors.New("metric discovery scan limit reached")

// doctorDiscoveryQuery builds a manifest-backed discovery query so that label
// and metric-name lookups read chunk metadata instead of scanning samples.
func doctorDiscoveryQuery(mode string, matchers []*promlabels.Matcher) segment.MetricQuery {
	query := metricQueryFromMatchers(matchers)
	if name := exactPromMetricNameMatcher(matchers); name != "" {
		query.MetricName = name
	}
	query.LabelMatchers = append(query.LabelMatchers, segment.MetricLabelMatcher{
		Name:  doctorMetricDiscoveryMatcherName,
		Value: mode,
		Type:  segment.MetricMatchEqual,
	})
	return query
}

type doctorPromQueryable struct {
	backend              LogEngineBackend
	tenant               string
	partition            string
	synthesizeHistograms bool
}

func (q doctorPromQueryable) Querier(mint, maxt int64) (promstorage.Querier, error) {
	return &doctorPromQuerier{
		backend:              q.backend,
		tenant:               q.tenant,
		partition:            strings.TrimSpace(q.partition),
		synthesizeHistograms: q.synthesizeHistograms,
		mint:                 mint,
		maxt:                 maxt,
	}, nil
}

type doctorPromQuerier struct {
	backend              LogEngineBackend
	tenant               string
	partition            string
	synthesizeHistograms bool
	mint                 int64
	maxt                 int64

	// loadedSamples counts the samples this querier holds against the global
	// budget; released on Close.
	loadedSamples atomic.Int64

	mu      sync.Mutex
	indexes map[string]*doctorPromIndex
	errs    map[string]error
}

type doctorPromIndex struct {
	series []doctorPromSeries
}

type doctorPromSeries struct {
	labels promlabels.Labels
	series promstorage.Series
}

type doctorPromSeriesSet struct {
	series []promstorage.Series
	index  int
}

func (s *doctorPromSeriesSet) Next() bool {
	if s.index >= len(s.series) {
		return false
	}
	s.index++
	return true
}

func (s *doctorPromSeriesSet) At() promstorage.Series {
	if s.index == 0 || s.index > len(s.series) {
		return nil
	}
	return s.series[s.index-1]
}

func (s *doctorPromSeriesSet) Err() error {
	return nil
}

func (s *doctorPromSeriesSet) Warnings() annotations.Annotations {
	return nil
}

func (q *doctorPromQuerier) Select(ctx context.Context, sortSeries bool, _ *promstorage.SelectHints, matchers ...*promlabels.Matcher) promstorage.SeriesSet {
	index, err := q.load(ctx, matchers)
	if err != nil {
		return promstorage.ErrSeriesSet(err)
	}

	selected := make([]promstorage.Series, 0, len(index.series))
	for _, series := range index.series {
		if q.seriesMatchesPartition(series.labels) && metricLabelsMatch(series.labels, matchers) {
			selected = append(selected, series.series)
		}
	}

	if len(selected) == 0 {
		return promstorage.EmptySeriesSet()
	}

	if sortSeries {
		sort.Slice(selected, func(i, j int) bool {
			return promlabels.Compare(selected[i].Labels(), selected[j].Labels()) < 0
		})
	}

	return &doctorPromSeriesSet{series: selected}
}

func (q *doctorPromQuerier) LabelValues(ctx context.Context, name string, _ *promstorage.LabelHints, matchers ...*promlabels.Matcher) ([]string, annotations.Annotations, error) {
	if name == promlabels.MetricName {
		// A partition-scoped metric catalog arrives as a single
		// guardian_partition matcher. Use the chunk-index discovery path instead
		// of scanning samples, which is the difference between a fast picker
		// and a backend-timeout on a wide time window.
		if partition, ok := partitionOnlyMetricMatcher(matchers); ok {
			return q.discoverMetricNamesForPartition(ctx, partition)
		}
		if !hasPromMatchers(matchers) {
			return q.discoverMetricNames(ctx)
		}
	}

	discovered, err := q.discoverLabelValues(ctx, name, matchers)
	if err == nil {
		// Manifest-backed discovery sees the stored label spelling. Resource
		// attributes keep their dotted OTel names (guardian.pusher) while the
		// PromQL/API label name is normalized (guardian_pusher); query both so
		// local and federated values are both returned.
		if dotted := dottedLabelName(name); dotted != name {
			if more, dottedErr := q.discoverLabelValues(ctx, dotted, matchers); dottedErr == nil {
				discovered = append(discovered, more...)
			}
		}
		if len(discovered) > 0 {
			set := make(map[string]struct{}, len(discovered))
			for _, value := range discovered {
				if value != "" {
					set[value] = struct{}{}
				}
			}
			return capLabelValues(sortedStrings(set)), nil, nil
		}
	}

	// Manifest-backed discovery only sees metric attributes. Resource-derived
	// labels such as service and guardian_partition can legitimately return an
	// empty set there, so fall back to scanning series labels.
	values := make(map[string]struct{})
	err = q.forEachSeriesLabels(ctx, matchers, func(labelSet promlabels.Labels) {
		if value := labelSet.Get(name); value != "" {
			values[value] = struct{}{}
		}
	})
	if err != nil {
		return nil, nil, err
	}

	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return capLabelValues(out), nil, nil
}

// maxLabelValues bounds /api/v1/label/<name>/values. A high-cardinality label
// (pod name, trace id) must not turn a picker request into an unbounded
// response; the cap is enforced after sorting so the result is deterministic.
const maxLabelValues = 1000

func capLabelValues(values []string) []string {
	if len(values) <= maxLabelValues {
		return values
	}
	return values[:maxLabelValues]
}

// discoverLabelValues uses the backend's manifest-backed label discovery, which
// reads chunk metadata rather than samples, so it stays fast and bounded even
// for high-cardinality labels.
func (q *doctorPromQuerier) discoverLabelValues(ctx context.Context, name string, matchers []*promlabels.Matcher) ([]string, error) {
	if name == "" {
		return nil, fmt.Errorf("label name is required")
	}
	values := make(map[string]struct{})
	scanned := 0
	err := q.backend.StreamMetrics(ctx, q.tenant, doctorDiscoveryQuery(doctorMetricDiscoveryModeValues+name, matchers), timeFromPromMillis(q.mint), timeFromPromMillis(q.maxt), func(record segment.MetricPointRecord) error {
		if scanned >= maxDiscoveryScannedRecords {
			return errDiscoveryScanLimit
		}
		scanned++
		labelSet := metricPointLabels(record)
		if !q.seriesMatchesPartition(labelSet) {
			return nil
		}
		if value := labelSet.Get(name); value != "" {
			values[value] = struct{}{}
		}
		return nil
	})
	if err != nil && !errors.Is(err, errDiscoveryScanLimit) {
		return nil, err
	}
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil
}

// forEachSeriesLabels prefers the per-chunk series index, which carries the
// same projected label set as a sample but avoids decoding every point. It falls
// back to the legacy sample scan when the store has no series index (for
// example, chunks written before the index existed).
func (q *doctorPromQuerier) forEachSeriesLabels(ctx context.Context, matchers []*promlabels.Matcher, yield func(promlabels.Labels)) error {
	indexed, err := q.forEachSeriesLabelsFromIndex(ctx, matchers, yield)
	if err != nil {
		return err
	}
	if indexed > 0 {
		return nil
	}
	return q.forEachSeriesLabelsFromSamples(ctx, matchers, yield)
}

// forEachSeriesLabelsFromSamples is the legacy fallback: it streams metric
// samples and deduplicates their projected label sets. It is bounded by
// maxDiscoveryScannedRecords, so it is only appropriate for stores without a
// series index.
func (q *doctorPromQuerier) forEachSeriesLabelsFromSamples(ctx context.Context, matchers []*promlabels.Matcher, yield func(promlabels.Labels)) error {
	metricQuery := metricQueryFromMatchers(matchers)
	requestedMetricName := exactPromMetricNameMatcher(matchers)
	from := timeFromPromMillis(q.mint)
	to := timeFromPromMillis(q.maxt)

	seen := make(map[string]struct{})
	scanned := 0
	emit := func(point segment.MetricPointRecord) error {
		// Bound the scan: a pathological high-cardinality metric must not be
		// able to exhaust memory before the caller's limit is reached.
		if scanned >= maxDiscoveryScannedRecords {
			return errDiscoveryScanLimit
		}
		scanned++
		labelSet := metricPointLabels(point)
		if !q.seriesMatchesPartition(labelSet) || !metricLabelsMatch(labelSet, matchers) {
			return nil
		}
		key := string(labelSet.Bytes(nil))
		if _, ok := seen[key]; ok {
			return nil
		}
		seen[key] = struct{}{}
		yield(labelSet)
		return nil
	}

	stream := func(query segment.MetricQuery) error {
		err := q.backend.StreamMetrics(ctx, q.tenant, query, from, to, emit)
		if errors.Is(err, errDiscoveryScanLimit) {
			return nil
		}
		return err
	}

	if requestedMetricName == "" {
		return stream(metricQuery)
	}

	rawNames, err := q.resolveRawMetricNames(ctx, requestedMetricName)
	if err != nil {
		return err
	}
	if len(rawNames) == 0 {
		rawNames = []string{requestedMetricName}
	}
	for _, rawName := range rawNames {
		aliasQuery := metricQuery
		aliasQuery.MetricName = rawName
		if err := stream(aliasQuery); err != nil {
			return err
		}
	}
	return nil
}

// seriesLabelMaps returns the distinct label sets of all matching series
// without materializing samples.
func (q *doctorPromQuerier) seriesLabelMaps(ctx context.Context, matchers []*promlabels.Matcher) ([]map[string]string, error) {
	out := make([]map[string]string, 0)
	err := q.forEachSeriesLabels(ctx, matchers, func(labelSet promlabels.Labels) {
		out = append(out, promLabelsToMap(labelSet))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (q *doctorPromQuerier) discoverMetricNames(ctx context.Context) ([]string, annotations.Annotations, error) {
	return q.discoverMetricNamesForPartition(ctx, q.partition)
}

func (q *doctorPromQuerier) discoverMetricNamesForPartition(ctx context.Context, partition string) ([]string, annotations.Annotations, error) {
	values := make(map[string]struct{})
	query := doctorDiscoveryQuery(doctorMetricDiscoveryModeNames, nil)
	if partition != "" {
		// Manifest discovery prunes chunks by the stored (dotted) partition
		// label. MonoFS then produces the exact partition-scoped name set from
		// the per-chunk series index without retaining full label maps.
		query.LabelMatchers = append(query.LabelMatchers, segment.MetricLabelMatcher{
			Name:  attrGuardianPartition,
			Value: partition,
			Type:  segment.MetricMatchEqual,
		})
	}

	scanned := 0
	err := q.backend.StreamMetrics(ctx, q.tenant, query, timeFromPromMillis(q.mint), timeFromPromMillis(q.maxt), func(record segment.MetricPointRecord) error {
		if scanned >= maxDiscoveryScannedRecords {
			return errDiscoveryScanLimit
		}
		scanned++
		name := normalizePrometheusMetricName(record.MetricName)
		if name == "" {
			return nil
		}
		values[name] = struct{}{}
		return nil
	})
	if err != nil && !errors.Is(err, errDiscoveryScanLimit) {
		if status.Code(err) == codes.ResourceExhausted {
			return nil, nil, errMetricQueryTooBroad
		}
		return nil, nil, err
	}

	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil, nil
}

func (q *doctorPromQuerier) LabelNames(ctx context.Context, _ *promstorage.LabelHints, matchers ...*promlabels.Matcher) ([]string, annotations.Annotations, error) {
	if names, err := q.discoverLabelNames(ctx, matchers); err == nil {
		return names, nil, nil
	}

	names := make(map[string]struct{})
	err := q.forEachSeriesLabels(ctx, matchers, func(labelSet promlabels.Labels) {
		labelSet.Range(func(label promlabels.Label) {
			names[label.Name] = struct{}{}
		})
	})
	if err != nil {
		return nil, nil, err
	}

	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil, nil
}

// discoverLabelNames uses manifest-backed label discovery so /api/v1/labels
// reads chunk metadata instead of scanning every metric sample.
func (q *doctorPromQuerier) discoverLabelNames(ctx context.Context, matchers []*promlabels.Matcher) ([]string, error) {
	names := make(map[string]struct{})
	scanned := 0
	err := q.backend.StreamMetrics(ctx, q.tenant, doctorDiscoveryQuery(doctorMetricDiscoveryModeLabels, matchers), timeFromPromMillis(q.mint), timeFromPromMillis(q.maxt), func(record segment.MetricPointRecord) error {
		if scanned >= maxDiscoveryScannedRecords {
			return errDiscoveryScanLimit
		}
		scanned++
		labelSet := metricPointLabels(record)
		if !q.seriesMatchesPartition(labelSet) {
			return nil
		}
		labelSet.Range(func(label promlabels.Label) {
			if label.Name != "" {
				names[label.Name] = struct{}{}
			}
		})
		return nil
	})
	if err != nil && !errors.Is(err, errDiscoveryScanLimit) {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

func (q *doctorPromQuerier) Close() error {
	// Release the global sample budget this querier accounted for. The counter
	// is swapped so repeated Close calls are harmless.
	if released := q.loadedSamples.Swap(0); released > 0 {
		globalLoadedSamples.Add(-released)
	}
	return nil
}

func (q *doctorPromQuerier) load(ctx context.Context, matchers []*promlabels.Matcher) (*doctorPromIndex, error) {
	cacheKey := matcherCacheKey(matchers)

	q.mu.Lock()
	if index, ok := q.indexes[cacheKey]; ok {
		q.mu.Unlock()
		return index, nil
	}
	if err, ok := q.errs[cacheKey]; ok {
		q.mu.Unlock()
		return nil, err
	}
	q.mu.Unlock()

	index, err := q.buildIndex(ctx, matchers)
	if err != nil {
		q.mu.Lock()
		if q.errs == nil {
			q.errs = make(map[string]error)
		}
		q.errs[cacheKey] = err
		q.mu.Unlock()
		return nil, err
	}

	q.mu.Lock()
	if q.indexes == nil {
		q.indexes = make(map[string]*doctorPromIndex)
	}
	delete(q.errs, cacheKey)
	q.indexes[cacheKey] = index
	q.mu.Unlock()
	return index, nil
}

// nativeHistogramFunctions are the PromQL functions that can consume native
// histograms. Doctor stores classic _bucket/_count/_sum series, so buildIndex
// can synthesize a native histogram family on demand for these functions
// without changing the storage schema. histogram_quantile and
// histogram_fraction also accept classic bucket vectors; their base-name form
// needs the synthesized family, while explicit `_bucket` selectors keep using
// the classic path untouched.
var nativeHistogramFunctions = map[string]struct{}{
	"histogram_avg":      {},
	"histogram_count":    {},
	"histogram_fraction": {},
	"histogram_quantile": {},
	"histogram_stddev":   {},
	"histogram_stdvar":   {},
	"histogram_sum":      {},
}

// queryNeedsNativeHistograms reports whether expr contains a function that
// cannot be evaluated from float samples alone.
func queryNeedsNativeHistograms(expr promparser.Expr) bool {
	needed := false
	promparser.Inspect(expr, func(node promparser.Node, _ []promparser.Node) error {
		call, ok := node.(*promparser.Call)
		if !ok || call.Func == nil {
			return nil
		}
		if _, ok := nativeHistogramFunctions[call.Func.Name]; ok {
			needed = true
		}
		return nil
	})
	return needed
}

func (q *doctorPromQuerier) accountSample(samples *int) error {
	*samples++
	if int64(*samples) > maxQueryLoadedSamples {
		return errMetricQueryTooBroad
	}
	if globalLoadedSamples.Add(1) > maxGlobalLoadedSamples {
		globalLoadedSamples.Add(-1)
		return errMetricQueryTooBroad
	}
	q.loadedSamples.Add(1)
	return nil
}

// buildIndex streams matching metric points straight into the PromQL series
// index. It never buffers raw records (unlike a QueryMetrics call), and it stops
// with errMetricQueryTooBroad once the sample or series budget is exhausted so a
// broad selector cannot exhaust memory.
//
// `__name__` matchers are expanded to exact stored names first. When the
// expansion is small the store is scanned once per name so narrow selectors
// only read matching chunks; when it is large (for example the Metrics
// Drilldown landing query `{__name__=~".+"}`) the store is scanned once and the
// name set is applied client-side, because per-name scans re-read every
// candidate chunk's parquet data once per metric name.
func (q *doctorPromQuerier) buildIndex(ctx context.Context, matchers []*promlabels.Matcher) (*doctorPromIndex, error) {
	from := timeFromPromMillis(q.mint)
	to := timeFromPromMillis(q.maxt)

	names, err := q.resolveStorageMetricNames(ctx, matchers, from, to)
	if err != nil {
		return nil, err
	}
	if names != nil && len(names) == 0 {
		if q.synthesizeHistograms {
			if index, ok, synthErr := q.buildHistogramFamilyIndex(ctx, matchers, from, to); synthErr != nil {
				return nil, synthErr
			} else if ok {
				return index, nil
			}
		}
		// The selector named metrics that the store does not have; do not scan.
		return emptyDoctorPromIndex(), nil
	}

	base := segment.MetricQuery{Service: exactServiceMatcher(matchers)}

	builders := make(map[string]*promql.Series)
	labelsByKey := make(map[string]promlabels.Labels)
	samples := 0
	emit := func(point segment.MetricPointRecord) error {
		if !point.HasValue || point.MetricName == "" || point.Timestamp.IsZero() {
			return nil
		}
		if err := q.accountSample(&samples); err != nil {
			return err
		}
		labelSet := metricPointLabels(point)
		key := string(labelSet.Bytes(nil))
		series := builders[key]
		if series == nil {
			if len(builders) >= maxQueryLoadedSeries {
				return errMetricQueryTooBroad
			}
			series = &promql.Series{Metric: labelSet.Copy()}
			builders[key] = series
			labelsByKey[key] = labelSet.Copy()
		}
		series.Floats = append(series.Floats, promql.FPoint{
			T: point.Timestamp.UTC().UnixMilli(),
			F: point.Value,
		})
		return nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	if names == nil {
		if err := q.backend.StreamMetrics(streamCtx, q.tenant, base, from, to, emit); err != nil {
			return nil, translateMetricLoadError(err)
		}
		return finalizeDoctorPromIndex(builders, labelsByKey), nil
	}

	if len(names) > singleScanMetricNameThreshold {
		// One scan, filtered client-side: avoids re-reading every candidate
		// chunk once per metric name.
		nameSet := make(map[string]struct{}, len(names))
		for _, name := range names {
			nameSet[name] = struct{}{}
		}
		filtered := func(point segment.MetricPointRecord) error {
			if _, ok := nameSet[point.MetricName]; !ok {
				return nil
			}
			return emit(point)
		}
		if err := q.backend.StreamMetrics(streamCtx, q.tenant, base, from, to, filtered); err != nil {
			return nil, translateMetricLoadError(err)
		}
		return finalizeDoctorPromIndex(builders, labelsByKey), nil
	}

	for _, name := range names {
		query := base
		query.MetricName = name
		if err := q.backend.StreamMetrics(streamCtx, q.tenant, query, from, to, emit); err != nil {
			return nil, translateMetricLoadError(err)
		}
	}
	return finalizeDoctorPromIndex(builders, labelsByKey), nil
}

// histogramSeries accumulates classic histogram bucket/count/sum points for one
// label set before they are converted into native histogram samples.
type histogramSeries struct {
	labels  promlabels.Labels
	buckets map[int64]map[float64]float64
	counts  map[int64]float64
	sums    map[int64]float64
}

func newHistogramSeries(labels promlabels.Labels) *histogramSeries {
	return &histogramSeries{
		labels:  labels,
		buckets: make(map[int64]map[float64]float64),
		counts:  make(map[int64]float64),
		sums:    make(map[int64]float64),
	}
}

// buildHistogramFamilyIndex synthesizes a native histogram series from the
// classic _bucket/_count/_sum siblings of an exact base metric name. It is used
// only for PromQL functions that ignore float samples.
func (q *doctorPromQuerier) buildHistogramFamilyIndex(ctx context.Context, matchers []*promlabels.Matcher, from, to time.Time) (*doctorPromIndex, bool, error) {
	baseName := exactPromMetricNameMatcher(matchers)
	if baseName == "" {
		return nil, false, nil
	}

	rawNames, err := q.discoverRawMetricNames(ctx, from, to)
	if err != nil {
		return nil, false, translateMetricLoadError(err)
	}
	byNormalized := make(map[string]string, len(rawNames))
	for _, rawName := range rawNames {
		byNormalized[normalizePrometheusMetricName(rawName)] = rawName
	}
	bucketName := byNormalized[normalizePrometheusMetricName(baseName+"_bucket")]
	if bucketName == "" {
		return nil, false, nil
	}

	base := segment.MetricQuery{Service: exactServiceMatcher(matchers)}
	seriesByKey := make(map[string]*histogramSeries)
	order := make([]string, 0)
	samples := 0

	seriesFor := func(point segment.MetricPointRecord) *histogramSeries {
		labelSet := metricPointLabels(histogramBasePoint(point, baseName))
		key := string(labelSet.Bytes(nil))
		series := seriesByKey[key]
		if series != nil {
			return series
		}
		if len(seriesByKey) >= maxQueryLoadedSeries {
			return nil
		}
		series = newHistogramSeries(labelSet)
		seriesByKey[key] = series
		order = append(order, key)
		return series
	}

	emitBucket := func(point segment.MetricPointRecord) error {
		if !point.HasValue || point.Timestamp.IsZero() {
			return nil
		}
		bound, ok := histogramBucketBound(point)
		if !ok {
			return nil
		}
		if err := q.accountSample(&samples); err != nil {
			return err
		}
		series := seriesFor(point)
		if series == nil {
			return errMetricQueryTooBroad
		}
		timestamp := point.Timestamp.UTC().UnixMilli()
		if series.buckets[timestamp] == nil {
			series.buckets[timestamp] = make(map[float64]float64)
		}
		series.buckets[timestamp][bound] = point.Value
		return nil
	}

	emitValue := func(point segment.MetricPointRecord, pick func(*histogramSeries) map[int64]float64) error {
		if !point.HasValue || point.Timestamp.IsZero() {
			return nil
		}
		if err := q.accountSample(&samples); err != nil {
			return err
		}
		series := seriesFor(point)
		if series == nil {
			return errMetricQueryTooBroad
		}
		pick(series)[point.Timestamp.UTC().UnixMilli()] = point.Value
		return nil
	}

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type metricStream struct {
		name string
		emit func(segment.MetricPointRecord) error
	}
	streams := []metricStream{{name: bucketName, emit: emitBucket}}
	if countName := byNormalized[normalizePrometheusMetricName(baseName+"_count")]; countName != "" {
		streams = append(streams, metricStream{
			name: countName,
			emit: func(point segment.MetricPointRecord) error {
				return emitValue(point, func(series *histogramSeries) map[int64]float64 { return series.counts })
			},
		})
	}
	if sumName := byNormalized[normalizePrometheusMetricName(baseName+"_sum")]; sumName != "" {
		streams = append(streams, metricStream{
			name: sumName,
			emit: func(point segment.MetricPointRecord) error {
				return emitValue(point, func(series *histogramSeries) map[int64]float64 { return series.sums })
			},
		})
	}

	for _, stream := range streams {
		query := base
		query.MetricName = stream.name
		if err := q.backend.StreamMetrics(streamCtx, q.tenant, query, from, to, stream.emit); err != nil {
			return nil, false, translateMetricLoadError(err)
		}
	}

	builders := make(map[string]*promql.Series)
	labelsByKey := make(map[string]promlabels.Labels)
	for _, key := range order {
		series := seriesByKey[key]
		built := &promql.Series{Metric: series.labels.Copy()}
		countTimes, countValues := sortedSampleMap(series.counts)
		sumTimes, sumValues := sortedSampleMap(series.sums)
		for timestamp, bucketValues := range series.buckets {
			h, ok := nativeHistogramFromBuckets(bucketValues, timestamp, countTimes, countValues, sumTimes, sumValues)
			if !ok {
				continue
			}
			built.Histograms = append(built.Histograms, promql.HPoint{T: timestamp, H: h})
		}
		if len(built.Histograms) == 0 {
			continue
		}
		builders[key] = built
		labelsByKey[key] = series.labels.Copy()
	}
	if len(builders) == 0 {
		return emptyDoctorPromIndex(), true, nil
	}
	return finalizeDoctorPromIndex(builders, labelsByKey), true, nil
}

func histogramBasePoint(point segment.MetricPointRecord, baseName string) segment.MetricPointRecord {
	point.MetricName = baseName
	point.Attributes = stripHistogramLabel(point.Attributes, "le")
	point.ResourceAttributes = stripHistogramLabel(point.ResourceAttributes, "le")
	return point
}

func stripHistogramLabel(attributes map[string]string, name string) map[string]string {
	if attributes == nil {
		return nil
	}
	out := make(map[string]string, len(attributes))
	for key, value := range attributes {
		if key == name {
			continue
		}
		out[key] = value
	}
	return out
}

func histogramBucketBound(point segment.MetricPointRecord) (float64, bool) {
	raw, ok := point.Attributes["le"]
	if !ok {
		raw, ok = point.ResourceAttributes["le"]
	}
	if !ok {
		return 0, false
	}
	bound, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(bound) {
		return 0, false
	}
	return bound, true
}

func nativeHistogramFromBuckets(buckets map[float64]float64, timestamp int64, countTimes []int64, countValues []float64, sumTimes []int64, sumValues []float64) (*histogram.FloatHistogram, bool) {
	if len(buckets) == 0 {
		return nil, false
	}
	bounds := make([]float64, 0, len(buckets))
	for bound := range buckets {
		bounds = append(bounds, bound)
	}
	sort.Float64s(bounds)
	if !math.IsInf(bounds[len(bounds)-1], 1) {
		return nil, false
	}

	perBucket := make([]float64, 0, len(bounds))
	previous := 0.0
	for _, bound := range bounds {
		cumulative := buckets[bound]
		if cumulative < previous {
			return nil, false
		}
		perBucket = append(perBucket, cumulative-previous)
		previous = cumulative
	}

	count := previous
	if value, ok := latestHistogramSample(countTimes, countValues, timestamp); ok {
		count = value
	}
	sum, _ := latestHistogramSample(sumTimes, sumValues, timestamp)

	// Prometheus custom-bucket histograms put the lowest finite boundary in
	// CustomValues; the first implicit bucket starts at -Inf. The upstream
	// histogram_stddev/stdvar implementation uses the arithmetic midpoint of
	// each bucket, so an implicit -Inf lower bound would make the result +Inf.
	// Most classic histograms (latency, size, duration) only hold non-negative
	// observations, so insert an empty (-Inf, 0] bucket and start the real
	// buckets at 0. This keeps the standard functions finite and does not
	// affect count/sum/avg/quantile.
	if bounds[0] > 0 {
		bounds = append([]float64{0}, bounds...)
		perBucket = append([]float64{0}, perBucket...)
	}

	return &histogram.FloatHistogram{
		Schema:           histogram.CustomBucketsSchema,
		CustomValues:     append([]float64(nil), bounds[:len(bounds)-1]...),
		PositiveSpans:    []histogram.Span{{Offset: 0, Length: uint32(len(bounds))}},
		PositiveBuckets:  perBucket,
		Count:            count,
		Sum:              sum,
		CounterResetHint: histogram.UnknownCounterReset,
	}, true
}

func sortedSampleMap(values map[int64]float64) ([]int64, []float64) {
	if len(values) == 0 {
		return nil, nil
	}
	times := make([]int64, 0, len(values))
	for timestamp := range values {
		times = append(times, timestamp)
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	sorted := make([]float64, len(times))
	for index, timestamp := range times {
		sorted[index] = values[timestamp]
	}
	return times, sorted
}

func latestHistogramSample(times []int64, values []float64, timestamp int64) (float64, bool) {
	if len(times) == 0 {
		return 0, false
	}
	index := sort.Search(len(times), func(i int) bool { return times[i] > timestamp })
	if index == 0 {
		return 0, false
	}
	sampleTime := times[index-1]
	if timestamp-sampleTime > doctorPrometheusLookback.Milliseconds() {
		return 0, false
	}
	return values[index-1], true
}

// singleScanMetricNameThreshold is the expansion size above which a selector is
// evaluated with one unfiltered store scan plus a client-side name filter.
const singleScanMetricNameThreshold = 16

// resolveStorageMetricNames expands the query's `__name__` matchers (exact or
// regex) into the exact raw names the store uses. A nil result means the query
// carries no name constraint and the store should be scanned unfiltered.
func (q *doctorPromQuerier) resolveStorageMetricNames(ctx context.Context, matchers []*promlabels.Matcher, from, to time.Time) ([]string, error) {
	nameMatchers := make([]*promlabels.Matcher, 0, 1)
	for _, matcher := range matchers {
		if matcher != nil && matcher.Name == promlabels.MetricName {
			nameMatchers = append(nameMatchers, matcher)
		}
	}
	if len(nameMatchers) == 0 {
		return nil, nil
	}

	rawNames, err := q.discoverRawMetricNames(ctx, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rawNames))
	for _, rawName := range rawNames {
		normalized := normalizePrometheusMetricName(rawName)
		matches := true
		for _, matcher := range nameMatchers {
			if !matcher.Matches(normalized) {
				matches = false
				break
			}
		}
		if matches {
			out = append(out, rawName)
		}
		if len(out) > maxQueryMetricNames {
			return nil, promql.ErrTooManySamples("metric name matcher selects too many metrics; narrow the selector")
		}
	}
	sort.Strings(out)
	return out, nil
}

// discoverRawMetricNames reads the distinct stored metric names without scanning
// samples.
func (q *doctorPromQuerier) discoverRawMetricNames(ctx context.Context, from, to time.Time) ([]string, error) {
	names := make([]string, 0)
	seen := make(map[string]struct{})
	scanned := 0
	err := q.backend.StreamMetrics(ctx, q.tenant, segment.MetricQuery{
		LabelMatchers: []segment.MetricLabelMatcher{{
			Name:  doctorMetricDiscoveryMatcherName,
			Value: doctorMetricDiscoveryModeNames,
			Type:  segment.MetricMatchEqual,
		}},
	}, from, to, func(record segment.MetricPointRecord) error {
		scanned++
		if scanned > maxDiscoveryScannedRecords {
			return errDiscoveryScanLimit
		}
		name := strings.TrimSpace(record.MetricName)
		if name == "" {
			return nil
		}
		if _, ok := seen[name]; ok {
			return nil
		}
		seen[name] = struct{}{}
		names = append(names, name)
		return nil
	})
	if err != nil && !errors.Is(err, errDiscoveryScanLimit) {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// translateMetricLoadError converts the internal budget error into the Prometheus
// sample-limit error so callers return HTTP 422 instead of a 500.
func translateMetricLoadError(err error) error {
	if errors.Is(err, errMetricQueryTooBroad) {
		return promql.ErrTooManySamples("metric query matches too many samples; narrow the time range or add a metric name")
	}
	return err
}

// matcherCacheKey identifies a query by its label matchers. Unlike the previous
// metric-query key it includes `__name__` matchers, which now select different
// exact metric names.
func matcherCacheKey(matchers []*promlabels.Matcher) string {
	parts := make([]string, 0, len(matchers))
	for _, matcher := range matchers {
		if matcher == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s\x01%d\x01%s", matcher.Name, matcher.Type, matcher.Value))
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x00")
}

func exactServiceMatcher(matchers []*promlabels.Matcher) string {
	for _, matcher := range matchers {
		if matcher != nil && matcher.Name == "service" && matcher.Type == promlabels.MatchEqual {
			return matcher.Value
		}
	}
	return ""
}

func (q *doctorPromQuerier) resolveRawMetricNames(ctx context.Context, requestedMetricName string) ([]string, error) {
	points, err := q.backend.QueryMetrics(ctx, q.tenant, segment.MetricQuery{
		LabelMatchers: []segment.MetricLabelMatcher{{
			Name:  doctorMetricDiscoveryMatcherName,
			Value: doctorMetricDiscoveryModeNames,
			Type:  segment.MetricMatchEqual,
		}},
	}, timeFromPromMillis(q.mint), timeFromPromMillis(q.maxt))
	if err != nil {
		return nil, err
	}

	wanted := normalizePrometheusMetricName(requestedMetricName)
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, point := range points {
		rawName := strings.TrimSpace(point.MetricName)
		if rawName == "" {
			continue
		}
		if rawName != requestedMetricName && normalizePrometheusMetricName(rawName) != wanted {
			continue
		}
		if _, ok := seen[rawName]; ok {
			continue
		}
		seen[rawName] = struct{}{}
		out = append(out, rawName)
	}
	sort.Strings(out)
	return out, nil
}

// finalizeDoctorPromIndex turns the streamed series builders into the sorted
// index the querier serves.
func finalizeDoctorPromIndex(builders map[string]*promql.Series, labelsByKey map[string]promlabels.Labels) *doctorPromIndex {
	seriesList := make([]doctorPromSeries, 0, len(builders))
	for key, built := range builders {
		if len(built.Floats) == 0 && len(built.Histograms) == 0 {
			continue
		}
		sort.Slice(built.Floats, func(i, j int) bool {
			return built.Floats[i].T < built.Floats[j].T
		})
		built.Floats = dedupePromFloatPoints(built.Floats)
		sort.Slice(built.Histograms, func(i, j int) bool {
			return built.Histograms[i].T < built.Histograms[j].T
		})
		built.Histograms = dedupePromHistogramPoints(built.Histograms)
		seriesList = append(seriesList, doctorPromSeries{
			labels: labelsByKey[key],
			series: promql.NewStorageSeries(*built),
		})
	}

	sort.Slice(seriesList, func(i, j int) bool {
		return promlabels.Compare(seriesList[i].labels, seriesList[j].labels) < 0
	})

	return &doctorPromIndex{series: seriesList}
}

func emptyDoctorPromIndex() *doctorPromIndex {
	return &doctorPromIndex{series: []doctorPromSeries{}}
}

// metricQueryFromMatchers builds the storage-level query for streaming.
//
// Only `service` is pushed down: the store keys its metric labels by their raw
// (dotted) names, while the Prometheus vocabulary this API exposes is
// normalized, so pushing a normalized label matcher (`guardian_partition`) would
// match nothing in the store. Labels are instead applied in Select against the
// normalized series labels. `__name__` matchers are handled separately by
// resolveStorageMetricNames so they can expand to exact stored names.
func metricQueryFromMatchers(matchers []*promlabels.Matcher) segment.MetricQuery {
	query := segment.MetricQuery{}
	for _, matcher := range matchers {
		if matcher == nil {
			continue
		}
		if matcher.Name == "service" && matcher.Type == promlabels.MatchEqual && query.Service == "" {
			query.Service = matcher.Value
		}
	}
	return query
}

func exactPromMetricNameMatcher(matchers []*promlabels.Matcher) string {
	for _, matcher := range matchers {
		if matcher == nil {
			continue
		}
		if matcher.Name == promlabels.MetricName && matcher.Type == promlabels.MatchEqual {
			return strings.TrimSpace(matcher.Value)
		}
	}
	return ""
}

func dedupePromFloatPoints(points []promql.FPoint) []promql.FPoint {
	if len(points) < 2 {
		return points
	}

	out := points[:0]
	for _, point := range points {
		if len(out) > 0 && out[len(out)-1].T == point.T {
			out[len(out)-1] = point
			continue
		}
		out = append(out, point)
	}
	return out
}

func dedupePromHistogramPoints(points []promql.HPoint) []promql.HPoint {
	if len(points) < 2 {
		return points
	}

	out := points[:0]
	for _, point := range points {
		if len(out) > 0 && out[len(out)-1].T == point.T {
			out[len(out)-1] = point
			continue
		}
		out = append(out, point)
	}
	return out
}

func metricPointLabels(point segment.MetricPointRecord) promlabels.Labels {
	attrs := mergeStringMaps(point.ResourceAttributes, point.Attributes)
	for key := range attrs {
		if segment.IsUnboundedMetricLabel(key) {
			delete(attrs, key)
		}
	}
	values := canonicalLabels(point.Service, point.Tenant, point.Partition, point.Intent, point.Asset, attrs)
	values[promlabels.MetricName] = normalizePrometheusMetricName(point.MetricName)
	return promlabels.FromMap(values)
}

func normalizePrometheusMetricName(name string) string {
	if name == "" {
		return ""
	}

	var builder strings.Builder
	lastUnderscore := false
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == ':'
		if valid {
			builder.WriteRune(r)
			lastUnderscore = false
			continue
		}
		if !lastUnderscore {
			builder.WriteByte('_')
			lastUnderscore = true
		}
	}

	out := strings.Trim(builder.String(), "_")
	if out == "" {
		return ""
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "_" + out
	}
	return out
}

func normalizeMetricLabelName(name string) string {
	if name == "" {
		return ""
	}
	if name == promlabels.MetricName {
		return name
	}

	var builder strings.Builder
	lastUnderscore := false
	for _, r := range name {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
		if valid {
			builder.WriteRune(r)
			lastUnderscore = false
			continue
		}
		if !lastUnderscore {
			builder.WriteByte('_')
			lastUnderscore = true
		}
	}

	out := strings.Trim(builder.String(), "_")
	if out == "" {
		return ""
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "_" + out
	}
	return out
}

func (q *doctorPromQuerier) seriesMatchesPartition(labelSet promlabels.Labels) bool {
	if q == nil || q.partition == "" {
		return true
	}
	return labelSet.Get(labelPartition) == q.partition
}

func metricLabelsMatch(labelSet promlabels.Labels, matchers []*promlabels.Matcher) bool {
	for _, matcher := range matchers {
		if matcher == nil {
			continue
		}
		if !matcher.Matches(labelSet.Get(matcher.Name)) {
			return false
		}
	}
	return true
}

func hasPromMatchers(matchers []*promlabels.Matcher) bool {
	for _, matcher := range matchers {
		if matcher != nil {
			return true
		}
	}
	return false
}

// partitionOnlyMetricMatcher recognizes the single-matcher selector used by a
// partition-scoped metric catalog. Keeping this narrow avoids bypassing the
// sample-scan path for arbitrary selectors.
func partitionOnlyMetricMatcher(matchers []*promlabels.Matcher) (string, bool) {
	if len(matchers) != 1 || matchers[0] == nil {
		return "", false
	}
	matcher := matchers[0]
	if matcher.Name != telemetrylabels.GuardianPartition || matcher.Type != promlabels.MatchEqual {
		return "", false
	}
	partition := strings.TrimSpace(matcher.Value)
	return partition, partition != ""
}

// requestPrometheusContext applies the optional Prometheus-compatible
// ?timeout= duration. The default remains the router's short backend timeout;
// callers opt into a longer context explicitly for expensive queries.
func prometheusDefaultTimeout() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("DOCTOR_QUERY_DEFAULT_TIMEOUT")); raw != "" {
		if timeout, err := time.ParseDuration(raw); err == nil && timeout > 0 {
			return timeout
		}
	}
	return defaultPrometheusQueryTimeout
}

func requestPrometheusContext(r *http.Request) (context.Context, context.CancelFunc, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("timeout"))
	if raw == "" {
		ctx, cancel := context.WithTimeout(r.Context(), prometheusDefaultTimeout())
		return ctx, cancel, nil
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return nil, nil, fmt.Errorf("invalid timeout %q: use a duration such as 30s or 2m", raw)
	}
	if timeout > maxPrometheusQueryTimeout {
		timeout = maxPrometheusQueryTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	return ctx, cancel, nil
}

// recordMetricsACLDenial records the redacted query template and hash on the
// request's audit telemetry so a denied metrics query is audited with a query
// hash rather than the raw text.
func recordMetricsACLDenial(r *http.Request, endpoint, query string) {
	recordQueryAuditTelemetry(r, func(tel *queryAuditTelemetry) {
		template := normalizePromQLTemplate(query)
		tel.QueryTemplate = template
		tel.Endpoint = endpoint
		tel.TemplateHash = computeTemplateHash(endpoint, template, 0, 0)
	})
}

func (s *Service) handlePrometheusQuery(w http.ResponseWriter, r *http.Request) {
	queryString := requestParam(r, "query")
	if queryString == "" {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", "query is required")
		return
	}
	originalQuery := queryString

	ctx, cancel, timeoutErr := requestPrometheusContext(r)
	if timeoutErr != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", timeoutErr.Error())
		return
	}
	defer cancel()
	r = r.WithContext(ctx)

	evaluationTime, err := parsePrometheusTime(requestParam(r, "time"), time.Now().UTC())
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}

	// Metrics ACL: scope every selector to the caller's partitions before the
	// query is executed or cached. The matcher is applied at the selector, so
	// aggregations cannot leak other partitions.
	if s.policyGate != nil {
		scoped, scopeErr := s.policyGate.ScopeMetricsQuery(identityFromContext(r.Context()), originalQuery)
		if scopeErr != nil {
			recordMetricsACLDenial(r, "/api/v1/query", originalQuery)
			writePrometheusError(w, http.StatusForbidden, "forbidden", scopeErr.Error())
			return
		}
		queryString = scoped
	}

	if s.proxyRouter != nil {
		s.handlePrometheusQueryViaRouter(w, r, queryString, evaluationTime)
		return
	}

	forwarded, mode := awsQueryMode(originalQuery)
	tenant := s.tenantFromRequest(r)
	partition := partitionFromRequest(r)

	lookup := s.prepareMetricCacheLookup(r, tenant, "/api/v1/query", queryString, evaluationTime, time.Time{}, 0)
	if lookup.tryServe(w, r, s) {
		return
	}

	var localData map[string]any
	if mode != awsQueryOnly {
		data, execErr, parseErr := s.execPrometheusInstant(r.Context(), tenant, partition, queryString, evaluationTime)
		if execErr != nil {
			if parseErr {
				writePrometheusError(w, http.StatusBadRequest, "bad_data", execErr.Error())
			} else {
				writePrometheusExecutionError(w, execErr)
			}
			return
		}
		localData = data
	}

	awsQuery := forwarded
	queryAWS := mode != awsQueryNone && s.awsReady()
	if !queryAWS && mode == awsQueryNone && s.awsReady() && prometheusResultEmpty(localData) {
		// Transparent fallback: a selector that resolved no local series may
		// name a CloudWatch metric surfaced by metric-name discovery. Forward it
		// verbatim so browsing AWS metrics in Grafana works without an explicit
		// `source="aws"` matcher.
		awsQuery = originalQuery
		queryAWS = true
	}

	var awsData map[string]any
	if queryAWS {
		if resp, awsErr := s.aws.PrometheusQuery(r.Context(), awsQuery, evaluationTime); awsErr == nil {
			awsData = extractPrometheusData(resp)
		}
	}

	data := s.filterPrometheusDataForRequest(r, mergePrometheusQueryData(localData, awsData, "vector"))
	if !s.enforceSeriesLimit(w, r, data) {
		return
	}
	lookup.storeAndWrite(w, r, http.StatusOK, countResultSeries(data), map[string]any{
		"status": "success",
		"data":   data,
	})
}

func (s *Service) handlePrometheusQueryRange(w http.ResponseWriter, r *http.Request) {
	queryString := requestParam(r, "query")
	if queryString == "" {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", "query is required")
		return
	}
	originalQuery := queryString

	ctx, cancel, timeoutErr := requestPrometheusContext(r)
	if timeoutErr != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", timeoutErr.Error())
		return
	}
	defer cancel()
	r = r.WithContext(ctx)

	end, err := parsePrometheusTime(requestParam(r, "end"), time.Now().UTC())
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}
	start, err := parsePrometheusTime(requestParam(r, "start"), end.Add(-1*time.Hour))
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}
	step, err := parsePrometheusStep(requestParam(r, "step"))
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}
	if !end.After(start) {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", "end must be after start")
		return
	}
	if step > 0 {
		points := int64(end.Sub(start)/step) + 1
		if points > maxPrometheusRangePoints {
			writePrometheusError(w, http.StatusBadRequest, "bad_data", fmt.Sprintf(
				"query range would return %d points; maximum is %d (increase step or narrow the range)",
				points, maxPrometheusRangePoints))
			return
		}
	}

	// Metrics ACL: scope every selector before execution or caching (see
	// handlePrometheusQuery).
	if s.policyGate != nil {
		scoped, scopeErr := s.policyGate.ScopeMetricsQuery(identityFromContext(r.Context()), originalQuery)
		if scopeErr != nil {
			recordMetricsACLDenial(r, "/api/v1/query_range", originalQuery)
			writePrometheusError(w, http.StatusForbidden, "forbidden", scopeErr.Error())
			return
		}
		queryString = scoped
	}

	if s.proxyRouter != nil {
		s.handlePrometheusQueryRangeViaRouter(w, r, queryString, start, end, step)
		return
	}

	forwarded, mode := awsQueryMode(originalQuery)
	tenant := s.tenantFromRequest(r)
	partition := partitionFromRequest(r)

	lookup := s.prepareMetricCacheLookup(r, tenant, "/api/v1/query_range", queryString, start, end, int64(step.Seconds()))
	if lookup.tryServe(w, r, s) {
		return
	}

	var localData map[string]any
	if mode != awsQueryOnly {
		data, execErr, parseErr := s.execPrometheusRange(r.Context(), tenant, partition, queryString, start, end, step)
		if execErr != nil {
			if parseErr {
				writePrometheusError(w, http.StatusBadRequest, "bad_data", execErr.Error())
			} else {
				writePrometheusExecutionError(w, execErr)
			}
			return
		}
		localData = data
	}

	awsQuery := forwarded
	queryAWS := mode != awsQueryNone && s.awsReady()
	if !queryAWS && mode == awsQueryNone && s.awsReady() && prometheusResultEmpty(localData) {
		// See handlePrometheusQuery: fall back to CloudWatch when a selector
		// resolves no local series so discovered AWS metrics remain queryable.
		awsQuery = originalQuery
		queryAWS = true
	}

	var awsData map[string]any
	if queryAWS {
		if resp, awsErr := s.aws.PrometheusQueryRange(r.Context(), awsQuery, start, end, step); awsErr == nil {
			awsData = extractPrometheusData(resp)
		}
	}

	data := s.filterPrometheusDataForRequest(r, mergePrometheusQueryData(localData, awsData, "matrix"))
	if !s.enforceSeriesLimit(w, r, data) {
		return
	}
	lookup.storeAndWrite(w, r, http.StatusOK, countResultSeries(data), map[string]any{
		"status": "success",
		"data":   data,
	})
}

func (s *Service) handlePrometheusLabels(w http.ResponseWriter, r *http.Request) {
	if s.proxyRouter != nil {
		s.handlePrometheusLabelsViaRouter(w, r)
		return
	}
	partition := partitionFromRequest(r)
	matchValues := requestParams(r, "match[]")
	hasAWS, forwardedMatches := awsMatches(matchValues)
	awsEnabled := s.awsDiscoveryReady(r.Context()) && (partition == "" || s.awsPartitionVisible(r.Context(), partition))

	selectorSets, selErr := parsePrometheusSelectorSets(matchValues)
	if selErr != nil && !hasAWS && !awsEnabled {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", selErr.Error())
		return
	}

	names := make(map[string]struct{})
	if selErr == nil {
		querier, err := s.discoveryPrometheusQuerier(r)
		if err != nil && !hasAWS && !awsEnabled {
			writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
			return
		}
		if err == nil {
			defer func() { _ = querier.Close() }()
			if len(selectorSets) == 0 {
				values, _, labelErr := querier.LabelNames(r.Context(), nil)
				if labelErr != nil {
					writePrometheusDiscoveryError(w, labelErr)
					return
				}
				for _, value := range values {
					names[value] = struct{}{}
				}
			} else {
				for _, selectorSet := range selectorSets {
					values, _, labelErr := querier.LabelNames(r.Context(), nil, selectorSet...)
					if labelErr != nil {
						writePrometheusDiscoveryError(w, labelErr)
						return
					}
					for _, value := range values {
						names[value] = struct{}{}
					}
				}
			}
		}
	}

	if awsEnabled {
		start, end := prometheusDiscoveryRange(r)
		if resp, awsErr := s.aws.PrometheusLabels(r.Context(), forwardedMatches, start, end); awsErr == nil {
			for _, value := range extractPrometheusStringList(resp) {
				names[value] = struct{}{}
			}
		}
		// `source` is a Doctor-injected label, so CloudWatch cannot report it:
		// always surface the federated partition value when AWS is enabled.
		names[labelSource] = struct{}{}
	}

	writePrometheusSuccess(w, sortedStrings(names))
}

func (s *Service) handlePrometheusLabelValues(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/values") {
		http.NotFound(w, r)
		return
	}
	if s.policyGate != nil {
		if scopeErr := s.scopeMetricsRequestMatchers(r); scopeErr != nil {
			writePrometheusError(w, http.StatusForbidden, "forbidden", scopeErr.Error())
			return
		}
	}
	if s.proxyRouter != nil {
		s.handlePrometheusLabelValuesViaRouter(w, r)
		return
	}

	rawLabelName := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/label/"), "/values")
	if rawLabelName == "" {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", "label name is required")
		return
	}
	labelName, err := url.PathUnescape(rawLabelName)
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}

	sources, err := parseMetricCatalogSource(r.URL.Query().Get("source"))
	if err != nil {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := parseMetricCatalogLimit(r.URL.Query().Get("limit"))

	partition := partitionFromRequest(r)
	matchValues := requestParams(r, "match[]")
	hasAWS, forwardedMatches := awsMatches(matchValues)
	awsEnabled := sources.aws && s.awsDiscoveryReady(r.Context()) && (partition == "" || s.awsPartitionVisible(r.Context(), partition))
	gcpEnabled := sources.gcp && s.gcpDiscoveryReady()

	selectorSets, selErr := parsePrometheusSelectorSets(matchValues)
	if selErr != nil && !hasAWS && !awsEnabled && !gcpEnabled {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", selErr.Error())
		return
	}

	// Track the originating provider so the catalog can present a balanced
	// Doctor/AWS/GCP mix instead of letting one provider's alphabetical head
	// crowd out the others.
	values := make(map[string]int)
	addValues := func(priority int, list ...string) {
		for _, value := range list {
			if value == "" {
				continue
			}
			if current, ok := values[value]; !ok || priority < current {
				values[value] = priority
			}
		}
	}
	if labelName == labelSource {
		if sources.doctor {
			addValues(metricCatalogDoctorPriority, sourceDoctor)
		}
		if awsEnabled {
			addValues(metricCatalogAWSPriority, awsSourceLabel)
		}
		if gcpEnabled {
			addValues(metricCatalogGCPPriority, proxy.SourceGCP)
		}
	}
	if selErr == nil && sources.doctor {
		querier, err := s.discoveryPrometheusQuerier(r)
		if err != nil && !hasAWS && !awsEnabled && !gcpEnabled {
			writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
			return
		}
		if err == nil {
			defer func() { _ = querier.Close() }()
			if len(selectorSets) == 0 {
				results, _, labelErr := querier.LabelValues(r.Context(), labelName, nil)
				if labelErr != nil {
					writePrometheusDiscoveryError(w, labelErr)
					return
				}
				addValues(metricCatalogDoctorPriority, results...)
			} else {
				for _, selectorSet := range selectorSets {
					results, _, labelErr := querier.LabelValues(r.Context(), labelName, nil, selectorSet...)
					if labelErr != nil {
						writePrometheusDiscoveryError(w, labelErr)
						return
					}
					addValues(metricCatalogDoctorPriority, results...)
				}
			}
		}
	}

	if awsEnabled {
		start, end := prometheusDiscoveryRange(r)
		awsCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if resp, awsErr := s.aws.PrometheusLabelValues(awsCtx, labelName, forwardedMatches, start, end); awsErr == nil {
			addValues(metricCatalogAWSPriority, extractPrometheusStringList(resp)...)
		}
		if labelName == promlabels.MetricName {
			// CloudWatch's PromQL API has no label-values route, so fall back to
			// ListMetrics to populate the Grafana metric-name browser.
			if partition := partitionFromRequest(r); partition == "" || s.awsPartitionVisible(r.Context(), partition) {
				addValues(metricCatalogAWSPriority, s.awsMetricNames(awsCtx)...)
			}
		} else if len(forwardedMatches) > 0 {
			// Derive label values from series when a metric selector is
			// available; CloudWatch's /series requires a __name__ matcher.
			if resp, seriesErr := s.aws.PrometheusSeries(awsCtx, forwardedMatches, start, end); seriesErr == nil {
				for _, labels := range extractPrometheusSeries(resp) {
					if value := labels[labelName]; value != "" {
						addValues(metricCatalogAWSPriority, value)
					}
				}
			}
		}
	}

	if gcpEnabled {
		if labelName == promlabels.MetricName {
			// Cloud Monitoring exposes tens of thousands of metric names. The
			// provider list is cached and then filtered/limited below so the
			// browser never receives the entire catalog.
			addValues(metricCatalogGCPPriority, s.gcpMetricNames(r.Context())...)
		} else {
			start, end := prometheusDiscoveryRange(r)
			gcpCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			defer cancel()
			if resp, gcpErr := s.gcp.PrometheusLabelValues(gcpCtx, labelName, forwardedMatches, start, end); gcpErr == nil {
				addValues(metricCatalogGCPPriority, extractPrometheusStringList(resp)...)
			}
		}
	}

	if labelName != promlabels.MetricName {
		returned := sortedPriorityValues(values)
		if limit > 0 && len(returned) > limit {
			returned = returned[:limit]
		}
		writePrometheusSuccess(w, returned)
		return
	}

	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	names = filterMetricCatalog(names, search)
	w.Header().Set("X-Doctor-Metric-Total", strconv.Itoa(len(names)))
	out := arrangeMetricCatalog(names, values, limit)
	if limit > 0 && len(names) > limit {
		w.Header().Set("X-Doctor-Metric-Truncated", "true")
	}
	writePrometheusSuccess(w, out)
}

const (
	metricCatalogDoctorPriority = 0
	metricCatalogAWSPriority    = 1
	metricCatalogGCPPriority    = 2
)

// sortedPriorityValues returns values ordered by provider priority and then
// alphabetically. Used for non-metric label values where provider mixing does
// not matter.
func sortedPriorityValues(values map[string]int) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Slice(out, func(i, j int) bool {
		if values[out[i]] != values[out[j]] {
			return values[out[i]] < values[out[j]]
		}
		return out[i] < out[j]
	})
	return out
}

// arrangeMetricCatalog round-robins providers (Doctor, AWS, GCP) so a limit
// yields a representative sample of every enabled source. With no limit the
// filtered, alphabetically ordered list is returned unchanged.
func arrangeMetricCatalog(names []string, priorities map[string]int, limit int) []string {
	if limit <= 0 || len(names) <= limit {
		return names
	}
	groups := make([][]string, 3)
	for _, name := range names {
		priority := priorities[name]
		if priority < 0 || priority > 2 {
			priority = metricCatalogGCPPriority
		}
		groups[priority] = append(groups[priority], name)
	}
	out := make([]string, 0, limit)
	for index := 0; len(out) < limit; index++ {
		progressed := false
		for _, group := range groups {
			if index >= len(group) {
				continue
			}
			out = append(out, group[index])
			progressed = true
			if len(out) == limit {
				break
			}
		}
		if !progressed {
			break
		}
	}
	return out
}

// metricCatalogSource selects which discovery providers contribute label
// values. An empty source keeps the historical Prometheus behaviour (local
// plus the legacy AWS federation) for clients such as Grafana; the Doctor UI
// asks for source=all explicitly.
type metricCatalogSource struct {
	doctor bool
	aws    bool
	gcp    bool
}

func parseMetricCatalogSource(raw string) (metricCatalogSource, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return metricCatalogSource{doctor: true, aws: true}, nil
	}
	var out metricCatalogSource
	for _, part := range strings.Split(raw, ",") {
		switch strings.TrimSpace(part) {
		case "", "all":
			out.doctor, out.aws, out.gcp = true, true, true
		case sourceDoctor:
			out.doctor = true
		case proxy.SourceAWS:
			out.aws = true
		case proxy.SourceGCP:
			out.gcp = true
		default:
			return metricCatalogSource{}, fmt.Errorf("unknown metric source %q", strings.TrimSpace(part))
		}
	}
	return out, nil
}

// metricCatalogLimit caps how many discovery values one request can return.
const metricCatalogLimit = 2000

func parseMetricCatalogLimit(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil || parsed < 0 {
		return 0
	}
	if parsed > metricCatalogLimit {
		return metricCatalogLimit
	}
	return parsed
}

// filterMetricCatalog applies a case-insensitive substring search and ranks
// prefix matches first so typing "run." surfaces run.googleapis.com metrics
// before unrelated names that merely contain the same characters.
func filterMetricCatalog(names []string, search string) []string {
	search = strings.ToLower(strings.TrimSpace(search))
	if search == "" {
		sort.Strings(names)
		return names
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if strings.Contains(strings.ToLower(name), search) {
			out = append(out, name)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		left, right := strings.ToLower(out[i]), strings.ToLower(out[j])
		leftPrefix, rightPrefix := strings.HasPrefix(left, search), strings.HasPrefix(right, search)
		if leftPrefix != rightPrefix {
			return leftPrefix
		}
		return out[i] < out[j]
	})
	return out
}

// scopeMetricsRequestMatchers rewrites every match[] selector on the request to
// the caller's allowed metrics partitions. When enforcement is on and no
// selector is present, it injects a default partition selector so discovery
// cannot enumerate other partitions.
func (s *Service) scopeMetricsRequestMatchers(r *http.Request) error {
	if s.policyGate == nil {
		return nil
	}
	q := r.URL.Query()
	matches := q["match[]"]
	if len(matches) == 0 {
		selector, restricted, err := s.policyGate.MetricsSelectorScope(identityFromContext(r.Context()))
		if err != nil {
			return err
		}
		if !restricted {
			return nil
		}
		q.Set("match[]", selector)
		r.URL.RawQuery = q.Encode()
		return nil
	}
	for i, raw := range matches {
		scoped, err := s.policyGate.ScopeMetricsSelector(identityFromContext(r.Context()), raw)
		if err != nil {
			return err
		}
		matches[i] = scoped
	}
	q["match[]"] = matches
	r.URL.RawQuery = q.Encode()
	return nil
}

func (s *Service) handlePrometheusSeries(w http.ResponseWriter, r *http.Request) {
	if s.policyGate != nil {
		if scopeErr := s.scopeMetricsRequestMatchers(r); scopeErr != nil {
			writePrometheusError(w, http.StatusForbidden, "forbidden", scopeErr.Error())
			return
		}
	}
	matchValues := requestParams(r, "match[]")
	if len(matchValues) == 0 {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", "at least one match[] selector is required")
		return
	}
	if s.proxyRouter != nil {
		s.handlePrometheusSeriesViaRouter(w, r)
		return
	}
	partition := partitionFromRequest(r)
	hasAWS, forwardedMatches := awsMatches(matchValues)
	awsEnabled := s.awsDiscoveryReady(r.Context()) && (partition == "" || s.awsPartitionVisible(r.Context(), partition))
	selectorSets, err := parsePrometheusSelectorSets(matchValues)
	if err != nil && !hasAWS && !awsEnabled {
		writePrometheusError(w, http.StatusBadRequest, "bad_data", err.Error())
		return
	}

	seen := make(map[string]map[string]string)
	if err == nil {
		querier, queryErr := s.discoveryPrometheusQuerier(r)
		if queryErr != nil && !hasAWS && !awsEnabled {
			writePrometheusError(w, http.StatusBadRequest, "bad_data", queryErr.Error())
			return
		}
		if queryErr == nil {
			defer func() { _ = querier.Close() }()
			doctorQuerier, ok := querier.(*doctorPromQuerier)
			if !ok {
				writePrometheusError(w, http.StatusInternalServerError, "internal", "unexpected querier type")
				return
			}
			for _, selectorSet := range selectorSets {
				labelMaps, seriesErr := doctorQuerier.seriesLabelMaps(r.Context(), selectorSet)
				if seriesErr != nil && !hasAWS && !awsEnabled {
					if errors.Is(seriesErr, errMetricQueryTooBroad) {
						writePrometheusExecutionError(w, translateMetricLoadError(seriesErr))
					} else {
						writePrometheusError(w, http.StatusInternalServerError, "internal", seriesErr.Error())
					}
					return
				}
				for _, labels := range labelMaps {
					seen[metricLabelMapString(labels)] = labels
				}
			}
		}
	}

	if awsEnabled {
		start, end := prometheusDiscoveryRange(r)
		awsCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if resp, awsErr := s.aws.PrometheusSeries(awsCtx, forwardedMatches, start, end); awsErr == nil {
			for _, labels := range extractPrometheusSeries(resp) {
				seen[metricLabelMapString(labels)] = labels
			}
		}
	}

	out := make([]map[string]string, 0, len(seen))
	for _, labels := range seen {
		out = append(out, labels)
	}
	if len(out) > maxPrometheusSeries {
		writePrometheusError(w, http.StatusUnprocessableEntity, "execution", fmt.Sprintf(
			"series result exceeds %d; narrow the selector or time range", maxPrometheusSeries))
		return
	}
	sort.Slice(out, func(i, j int) bool {
		return metricLabelMapString(out[i]) < metricLabelMapString(out[j])
	})
	writePrometheusSuccess(w, out)
}

func (s *Service) handlePrometheusMetadata(w http.ResponseWriter, r *http.Request) {
	metricNames := make(map[string]struct{})
	if s.proxyRouter != nil {
		start, end := prometheusDiscoveryRange(r)
		values, warnings, err := s.proxyRouter.MetricsLabelValues(
			r.Context(), s.tenantFromRequest(r), promlabels.MetricName, nil,
			start, end, partitionFromRequest(r))
		if err != nil {
			writePrometheusDiscoveryError(w, err)
			return
		}
		writeProxyWarnings(w, warnings)
		for _, value := range values {
			if value.Value != "" {
				metricNames[value.Value] = struct{}{}
			}
		}
	}
	if querier, err := s.discoveryPrometheusQuerier(r); err == nil {
		names, _, labelErr := querier.LabelValues(r.Context(), promlabels.MetricName, nil)
		_ = querier.Close()
		if labelErr == nil {
			for _, name := range names {
				metricNames[name] = struct{}{}
			}
		}
	}

	metadata := make(map[string][]map[string]string, len(metricNames))
	if s.logEngine != nil {
		start, end := prometheusDiscoveryRange(r)
		tenant := s.tenantFromRequest(r)
		_ = s.logEngine.StreamMetricSeries(r.Context(), tenant, segment.MetricQuery{}, start, end, func(meta segment.MetricSeriesMeta) error {
			if meta.MetricName == "" {
				return nil
			}
			family, promType := prometheusMetricFamily(meta.MetricName, meta.MetricType)
			metricNames[family] = struct{}{}
			entry := metadata[family]
			if len(entry) == 0 {
				entry = []map[string]string{{"type": promType, "help": meta.Description, "unit": meta.Unit}}
			} else {
				if entry[0]["type"] == "" || entry[0]["type"] == "untyped" {
					entry[0]["type"] = promType
				}
				if entry[0]["help"] == "" {
					entry[0]["help"] = meta.Description
				}
				if entry[0]["unit"] == "" {
					entry[0]["unit"] = meta.Unit
				}
			}
			metadata[family] = entry
			return nil
		})
	}

	if s.awsDiscoveryReady(r.Context()) {
		if partition := partitionFromRequest(r); partition == "" || s.awsPartitionVisible(r.Context(), partition) {
			awsCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
			defer cancel()
			for _, name := range s.awsMetricNames(awsCtx) {
				metricNames[name] = struct{}{}
			}
		}
	}

	for metricName := range metricNames {
		if _, ok := metadata[metricName]; ok {
			continue
		}
		if coveredByMetricFamily(metricName, metadata) {
			continue
		}
		metadata[metricName] = []map[string]string{{
			"type": "untyped",
			"help": "",
			"unit": "",
		}}
	}

	writePrometheusSuccess(w, metadata)
}

// coveredByMetricFamily reports whether metricName is a _bucket/_count/_sum
// series whose base family already has histogram or summary metadata.
func coveredByMetricFamily(metricName string, metadata map[string][]map[string]string) bool {
	for _, suffix := range []string{"_bucket", "_count", "_sum"} {
		if !strings.HasSuffix(metricName, suffix) {
			continue
		}
		base := strings.TrimSuffix(metricName, suffix)
		entries := metadata[base]
		if len(entries) == 0 {
			return false
		}
		switch entries[0]["type"] {
		case "histogram", "summary":
			return true
		}
	}
	return false
}

// prometheusMetricFamily maps a stored OTLP metric type to the Prometheus
// metadata type Grafana understands and collapses histogram/summary series
// suffixes onto the base family name.
func prometheusMetricFamily(metricName, metricType string) (string, string) {
	switch metricType {
	case "counter":
		return metricName, "counter"
	case "gauge", "up_down_counter":
		return metricName, "gauge"
	case "histogram", "exponential_histogram":
		return strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(metricName, "_bucket"), "_count"), "_sum"), "histogram"
	case "summary":
		return strings.TrimSuffix(strings.TrimSuffix(metricName, "_count"), "_sum"), "summary"
	default:
		return metricName, "untyped"
	}
}

func (s *Service) handlePrometheusBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writePrometheusSuccess(w, buildinfo.Current().StatusFields())
}

func (s *Service) discoveryPrometheusQuerier(r *http.Request) (promstorage.Querier, error) {
	now := time.Now().UTC()
	end, err := parsePrometheusTime(requestParam(r, "end"), now)
	if err != nil {
		return nil, err
	}
	start, err := parsePrometheusTime(requestParam(r, "start"), end.Add(-doctorDiscoveryWindow))
	if err != nil {
		return nil, err
	}
	start, end = clampDiscoveryWindow(start, end)
	return doctorPromQueryable{
		backend:   s.logEngine,
		tenant:    s.tenantFromRequest(r),
		partition: partitionFromRequest(r),
	}.Querier(start.UnixMilli(), end.UnixMilli())
}

// clampDiscoveryWindow bounds a discovery time range to doctorDiscoveryScanWindow
// so label/series lookups never scan an unbounded number of samples.
func clampDiscoveryWindow(start, end time.Time) (time.Time, time.Time) {
	if end.IsZero() {
		end = time.Now().UTC()
	}
	if start.IsZero() || end.Sub(start) > doctorDiscoveryScanWindow {
		start = end.Add(-doctorDiscoveryScanWindow)
	}
	return start, end
}

// prometheusDiscoveryRange parses start/end for discovery endpoints, defaulting
// to the standard discovery window.
func prometheusDiscoveryRange(r *http.Request) (time.Time, time.Time) {
	now := time.Now().UTC()
	end, err := parsePrometheusTime(requestParam(r, "end"), now)
	if err != nil {
		end = now
	}
	start, err := parsePrometheusTime(requestParam(r, "start"), end.Add(-doctorDiscoveryWindow))
	if err != nil {
		start = end.Add(-doctorDiscoveryWindow)
	}
	return clampDiscoveryWindow(start, end)
}

func prometheusEngineTimeout(ctx context.Context) time.Duration {
	timeout := doctorPrometheusTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > timeout {
			timeout = remaining
		}
	}
	return timeout
}

func newDoctorPrometheusEngine(timeout time.Duration) *promql.Engine {
	if timeout <= 0 {
		timeout = doctorPrometheusTimeout
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return promql.NewEngine(promql.EngineOpts{
		Logger:        logger,
		Reg:           promclient.NewRegistry(),
		MaxSamples:    1_000_000,
		Timeout:       timeout,
		LookbackDelta: doctorPrometheusLookback,
		NoStepSubqueryIntervalFn: func(rangeMillis int64) int64 {
			if rangeMillis <= 0 {
				return int64(time.Minute / time.Millisecond)
			}
			step := rangeMillis / 5
			if step < 1 {
				return 1
			}
			return step
		},
		EnableAtModifier:     true,
		EnableNegativeOffset: true,
	})
}

func marshalPrometheusValue(value promparser.Value) (map[string]any, error) {
	// Keep every result as a []any: the AWS federation merge and emptiness
	// checks type-assert data["result"].([]any), and JSON-decoded CloudWatch
	// responses are []any as well. Returning a concrete []map[string]any here
	// made local series look empty to those helpers.
	switch typed := value.(type) {
	case promql.Vector:
		result := make([]any, 0, len(typed))
		for _, sample := range typed {
			entry := map[string]any{"metric": promLabelsToMap(sample.Metric)}
			if sample.H != nil {
				entry["histogram"] = []any{prometheusJSONTime(sample.T), marshalPrometheusHistogram(sample.H)}
			} else {
				entry["value"] = []any{prometheusJSONTime(sample.T), formatPrometheusSampleValue(sample.F)}
			}
			if sample.H == nil {
				if exemplars := sampleExemplars(sample); len(exemplars) > 0 {
					entry["exemplars"] = exemplars
				}
			}
			result = append(result, entry)
		}
		return map[string]any{"resultType": "vector", "result": result}, nil
	case promql.Matrix:
		result := make([]any, 0, len(typed))
		for _, series := range typed {
			entry := map[string]any{"metric": promLabelsToMap(series.Metric)}
			if len(series.Floats) > 0 {
				values := make([][]any, 0, len(series.Floats))
				for _, point := range series.Floats {
					values = append(values, []any{prometheusJSONTime(point.T), formatPrometheusSampleValue(point.F)})
				}
				entry["values"] = values
			}
			if len(series.Histograms) > 0 {
				histograms := make([][]any, 0, len(series.Histograms))
				for _, point := range series.Histograms {
					histograms = append(histograms, []any{prometheusJSONTime(point.T), marshalPrometheusHistogram(point.H)})
				}
				entry["histograms"] = histograms
			}
			result = append(result, entry)
		}
		return map[string]any{"resultType": "matrix", "result": result}, nil
	case promql.Scalar:
		return map[string]any{
			"resultType": "scalar",
			"result":     []any{prometheusJSONTime(typed.T), formatPrometheusSampleValue(typed.V)},
		}, nil
	case promql.String:
		return map[string]any{
			"resultType": "string",
			"result":     []any{prometheusJSONTime(typed.T), typed.V},
		}, nil
	default:
		return nil, fmt.Errorf("unsupported Prometheus result type %T", value)
	}
}

// sampleExemplars surfaces the trace/span correlation labels carried by a
// metric sample as Prometheus exemplars so Grafana can link metrics to traces.
func sampleExemplars(sample promql.Sample) []map[string]any {
	traceID := sample.Metric.Get("trace_id")
	spanID := sample.Metric.Get("span_id")
	if traceID == "" && spanID == "" {
		return nil
	}
	labels := make(map[string]string, 2)
	if traceID != "" {
		labels["trace_id"] = traceID
	}
	if spanID != "" {
		labels["span_id"] = spanID
	}
	return []map[string]any{{
		"labels":    labels,
		"value":     formatPrometheusSampleValue(sample.F),
		"timestamp": prometheusJSONTime(sample.T),
	}}
}

func promLabelsToMap(labelSet promlabels.Labels) map[string]string {
	out := make(map[string]string, labelSet.Len())
	labelSet.Range(func(label promlabels.Label) {
		out[label.Name] = label.Value
	})
	return out
}

func metricLabelMapString(values map[string]string) string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+values[key])
	}
	return strings.Join(parts, ",")
}

func formatPrometheusSampleValue(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}

// marshalPrometheusHistogram matches the Prometheus HTTP API native histogram
// shape: count/sum plus [boundaryType, lower, upper, count] buckets.
func marshalPrometheusHistogram(h *histogram.FloatHistogram) map[string]any {
	if h == nil {
		return map[string]any{}
	}
	out := map[string]any{
		"count": formatPrometheusSampleValue(h.Count),
		"sum":   formatPrometheusSampleValue(h.Sum),
	}
	buckets := make([]any, 0)
	for iterator := h.AllBucketIterator(); iterator.Next(); {
		bucket := iterator.At()
		if bucket.Count == 0 {
			continue
		}
		boundaries := 2
		switch {
		case bucket.LowerInclusive && bucket.UpperInclusive:
			boundaries = 3
		case bucket.LowerInclusive:
			boundaries = 1
		case bucket.UpperInclusive:
			boundaries = 0
		}
		buckets = append(buckets, []any{
			boundaries,
			formatPrometheusSampleValue(bucket.Lower),
			formatPrometheusSampleValue(bucket.Upper),
			formatPrometheusSampleValue(bucket.Count),
		})
	}
	if len(buckets) > 0 {
		out["buckets"] = buckets
	}
	return out
}

func prometheusJSONTime(milliseconds int64) float64 {
	return float64(milliseconds) / 1000
}

func parsePrometheusTime(value string, fallback time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback.UTC(), nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC(), nil
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid Prometheus timestamp %q", value)
	}
	whole, fractional := math.Modf(seconds)
	return time.Unix(int64(whole), int64(fractional*float64(time.Second))).UTC(), nil
}

func parsePrometheusStep(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 15 * time.Second, nil
	}
	if duration, err := time.ParseDuration(value); err == nil {
		if duration <= 0 {
			return 0, fmt.Errorf("step must be positive")
		}
		return duration, nil
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid Prometheus step %q", value)
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("step must be positive")
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

func parsePrometheusSelectorSets(values []string) ([][]*promlabels.Matcher, error) {
	if len(values) == 0 {
		return nil, nil
	}

	parser := promparser.NewParser(promparser.Options{})
	out := make([][]*promlabels.Matcher, 0, len(values))
	for _, value := range values {
		matchers, err := parser.ParseMetricSelector(value)
		if err == nil {
			out = append(out, matchers)
			continue
		}

		expr, exprErr := parser.ParseExpr(value)
		if exprErr != nil {
			return nil, err
		}
		selectors := promparser.ExtractSelectors(expr)
		if len(selectors) != 1 {
			return nil, fmt.Errorf("selector %q did not resolve to a single metric selector", value)
		}
		out = append(out, selectors[0])
	}
	return out, nil
}

func writePrometheusSuccess(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"data":   data,
	})
}

func writePrometheusError(w http.ResponseWriter, statusCode int, errorType, message string) {
	cause := ""
	if statusCode >= http.StatusInternalServerError {
		log.Printf("prometheus error: %s", message)
		cause = internalCause(message)
		message = internalErrorMessage
	}
	payload := map[string]any{
		"status":    "error",
		"errorType": errorType,
		"error":     message,
	}
	if cause != "" {
		payload["cause"] = cause
	}
	writeJSON(w, statusCode, payload)
}

func writePrometheusDiscoveryError(w http.ResponseWriter, err error) {
	if errors.Is(err, errMetricQueryTooBroad) {
		writePrometheusExecutionError(w, translateMetricLoadError(err))
		return
	}
	writePrometheusError(w, http.StatusInternalServerError, "internal", err.Error())
}

func writePrometheusExecutionError(w http.ResponseWriter, err error) {
	var tooManySamples promql.ErrTooManySamples
	if errors.As(err, &tooManySamples) {
		writePrometheusError(w, http.StatusUnprocessableEntity, "execution", "query matches too many samples; narrow the time range or add a metric name")
		return
	}
	switch err.(type) {
	case promql.ErrQueryTimeout:
		writePrometheusError(w, http.StatusServiceUnavailable, "timeout", err.Error())
	case promql.ErrQueryCanceled:
		writePrometheusError(w, http.StatusServiceUnavailable, "canceled", err.Error())
	default:
		writePrometheusError(w, http.StatusUnprocessableEntity, "execution", err.Error())
	}
}

func timeFromPromMillis(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}
