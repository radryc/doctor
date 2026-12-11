package query

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/segment"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

// policyBackend decorates the logengine backend with access-policy filtering.
// Metrics pass through untouched; logs and traces are filtered per partition
// using the identity attached to the request context, and AWS-federated
// records are canonicalized to their bound partition first. It is installed
// by Service.SetPolicyGate and is a transparent passthrough elsewhere.
type policyBackend struct {
	inner LogEngineBackend
	gate  *access.PolicyGate
}

func identityFromContext(ctx context.Context) authz.Identity {
	id, _ := authz.IdentityFromContext(ctx)
	return id
}

// QueryLogs pushes the caller's visible partitions into storage, then filters
// the returned records as a second line of defence.
func (b *policyBackend) QueryLogs(ctx context.Context, tenant, query, service string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	visible, restricted := b.readScope(ctx, policy.SignalLogs)
	records, err := queryLogsBackend(ctx, b.inner, tenant, query, service, from, to, limit, visible, restricted)
	if err != nil {
		return records, err
	}
	return b.gate.FilterLogs(identityFromContext(ctx), records), nil
}

// QueryLogsRaw executes a full LogQL expression and filters the result. The
// proxy's local logs upstream prefers this method when available; without it,
// the LogQL selector is passed as a text filter to QueryLogs and matches
// nothing.
func (b *policyBackend) QueryLogsRaw(ctx context.Context, tenant, query string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	visible, restricted := b.readScope(ctx, policy.SignalLogs)
	records, err := queryRawLogsBackend(ctx, b.inner, tenant, query, from, to, limit, visible, restricted)
	if err != nil {
		return records, err
	}
	return b.gate.FilterLogs(identityFromContext(ctx), records), nil
}

// QueryMetrics is never filtered: metrics are visible to everyone.
func (b *policyBackend) QueryMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time) ([]segment.MetricPointRecord, error) {
	return b.inner.QueryMetrics(ctx, tenant, query, from, to)
}

// StreamMetrics is never filtered.
func (b *policyBackend) StreamMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error {
	return b.inner.StreamMetrics(ctx, tenant, query, from, to, yield)
}

// StreamMetricSeries is never filtered.
func (b *policyBackend) StreamMetricSeries(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricSeriesMeta) error) error {
	return b.inner.StreamMetricSeries(ctx, tenant, query, from, to, yield)
}

// QueryServiceDiscovery is a pass-through so the policy wrapper does not hide
// the manifest-backed service catalog RPC.
func (b *policyBackend) QueryServiceDiscovery(ctx context.Context, tenant string, from, to time.Time) (segment.ServiceDiscoverySnapshot, error) {
	source, ok := b.inner.(serviceDiscoverySource)
	if !ok {
		return segment.ServiceDiscoverySnapshot{}, fmt.Errorf("service discovery index is not supported by the configured backend")
	}
	return source.QueryServiceDiscovery(ctx, tenant, from, to)
}

// QueryLogsPartition reads one partition for discovery and still applies the
// caller's visibility filter. Results are bounded by the caller's per-partition
// discovery budget rather than a shared global cap.
func (b *policyBackend) QueryLogsPartition(ctx context.Context, tenant, query, service, partition string, from, to time.Time, limit int) ([]segment.LogRecord, error) {
	records, err := queryLogsBackend(ctx, b.inner, tenant, query, service, from, to, limit, []string{partition}, true)
	if err != nil {
		return records, err
	}
	return b.gate.FilterLogs(identityFromContext(ctx), records), nil
}

// QueryTracesPartition is the trace counterpart of QueryLogsPartition.
func (b *policyBackend) QueryTracesPartition(ctx context.Context, tenant, traceID, service, partition string, from, to time.Time, limit int) ([]segment.TraceRecord, error) {
	spans, err := queryTracesBackend(ctx, b.inner, tenant, traceID, service, from, to, limit, []string{partition}, true)
	if err != nil {
		return spans, err
	}
	return b.gate.FilterSpans(identityFromContext(ctx), spans), nil
}

// QueryTraces filters spans by the caller's trace partitions (span-level: a
// trace remains visible while at least one span survives).
func (b *policyBackend) QueryTraces(ctx context.Context, tenant, traceID, service string, from, to time.Time, limit int) ([]segment.TraceRecord, error) {
	visible, restricted := b.readScope(ctx, policy.SignalTraces)
	spans, err := queryTracesBackend(ctx, b.inner, tenant, traceID, service, from, to, limit, visible, restricted)
	if err != nil {
		return spans, err
	}
	return b.gate.FilterSpans(identityFromContext(ctx), spans), nil
}

// QueryTracesPage is the bounded trace-scan variant used by the recent-trace
// list. truncated reflects the storage batch before policy filtering, so a
// scoped scan keeps walking older batches even when most of a batch is
// invisible to the caller.
func (b *policyBackend) QueryTracesPage(ctx context.Context, tenant, traceID, service string, from, to time.Time, limit int) ([]segment.TraceRecord, bool, time.Time, error) {
	visible, restricted := b.readScope(ctx, policy.SignalTraces)
	spans, truncated, watermark, err := queryTracesPageBackend(ctx, b.inner, tenant, traceID, service, from, to, limit, visible, restricted)
	if err != nil {
		return nil, false, time.Time{}, err
	}
	return b.gate.FilterSpans(identityFromContext(ctx), spans), truncated, watermark, nil
}

// QueryDuckDBSQL runs a read-only SQL statement against the caller's visible
// partitions. The policy gate computes the partition list before the request
// reaches MonoFS; the MonoFS router intersects it with its own scope again.
func (b *policyBackend) QueryDuckDBSQL(ctx context.Context, tenant, dataset, query string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) (monofsstore.DuckDBSQLResponse, error) {
	signal := policy.SignalLogs
	switch strings.ToLower(strings.TrimSpace(dataset)) {
	case "logs":
		signal = policy.SignalLogs
	case "traces":
		signal = policy.SignalTraces
	case "metrics":
		signal = policy.SignalMetrics
	default:
		return monofsstore.DuckDBSQLResponse{}, fmt.Errorf("unsupported SQL dataset %q", dataset)
	}
	if b.gate != nil {
		if signal == policy.SignalMetrics {
			visiblePartitions, restricted = b.gate.VisibleMetricsPartitions(identityFromContext(ctx))
		} else {
			visiblePartitions, restricted = b.gate.VisiblePartitions(identityFromContext(ctx), signal)
		}
	}
	return b.inner.QueryDuckDBSQL(ctx, tenant, dataset, query, from, to, limit, visiblePartitions, restricted)
}

// AWSUpstream adapts the AWS client with the same access-policy filters as
// native telemetry, so federated CloudWatch/X-Ray records are canonicalized to
// their bound partition and filtered per caller.
func (s *Service) AWSUpstream() *proxy.AWSUpstream {
	up := &proxy.AWSUpstream{Client: s.aws}
	gate := s.policyGate
	if gate == nil || s.aws == nil {
		return up
	}
	up.FilterLogs = func(ctx context.Context, records []segment.LogRecord) []segment.LogRecord {
		return gate.FilterLogs(identityFromContext(ctx), records)
	}
	up.FilterSpans = func(ctx context.Context, spans []segment.TraceRecord) []segment.TraceRecord {
		return gate.FilterSpans(identityFromContext(ctx), spans)
	}
	up.FilterSummaries = func(ctx context.Context, summaries []proxy.TraceSummary) []proxy.TraceSummary {
		id := identityFromContext(ctx)
		kept := make([]proxy.TraceSummary, 0, len(summaries))
		for _, summary := range summaries {
			partition := gate.CanonicalPartition(summary.Account, summary.Region, summary.Region)
			if gate.PartitionVisible(id, partition, policy.SignalTraces) {
				kept = append(kept, summary)
			}
		}
		return kept
	}
	return up
}

// policyPartitionAllowed canonicalizes an AWS record partition and reports
// whether the caller may see it.
func (s *Service) policyPartitionAllowed(ctx context.Context, account, region, current string, signal policy.Signal) (string, bool) {
	if s.policyGate == nil {
		return current, true
	}
	canonical := s.policyGate.CanonicalPartition(account, region, current)
	return canonical, s.policyGate.PartitionVisible(identityFromContext(ctx), canonical, signal)
}

// GCPUpstream adapts the GCP client with the same access-policy filters as the
// AWS upstream.
func (s *Service) GCPUpstream() *proxy.GCPUpstream {
	up := &proxy.GCPUpstream{Client: s.gcp}
	gate := s.policyGate
	if gate == nil || s.gcp == nil {
		return up
	}
	up.FilterLogs = func(ctx context.Context, records []segment.LogRecord) []segment.LogRecord {
		return gate.FilterLogs(identityFromContext(ctx), records)
	}
	up.FilterSpans = func(ctx context.Context, spans []segment.TraceRecord) []segment.TraceRecord {
		return gate.FilterSpans(identityFromContext(ctx), spans)
	}
	up.FilterSummaries = func(ctx context.Context, summaries []proxy.TraceSummary) []proxy.TraceSummary {
		id := identityFromContext(ctx)
		kept := make([]proxy.TraceSummary, 0, len(summaries))
		for _, summary := range summaries {
			partition := gate.CanonicalPartition(summary.Account, summary.Region, summary.Partition)
			if gate.PartitionVisible(id, partition, policy.SignalTraces) {
				kept = append(kept, summary)
			}
		}
		return kept
	}
	return up
}
