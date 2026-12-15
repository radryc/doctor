package query

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/http/pprof"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/radryc/doctor/internal/access"
	"github.com/radryc/doctor/internal/alerting"
	"github.com/radryc/doctor/internal/auth"
	doctorDisplay "github.com/radryc/doctor/internal/display"
	"github.com/radryc/doctor/internal/federation"
	"github.com/radryc/doctor/internal/proxy"
	"github.com/radryc/doctor/internal/quota"
	"github.com/radryc/doctor/internal/rum"
	"github.com/radryc/doctor/internal/segment"
	monofsstore "github.com/radryc/doctor/internal/store/monofs"
	"github.com/radryc/doctor/internal/tlsconfig"
	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

// LogEngineBackend is the interface used for logs, metrics, and trace queries.
type LogEngineBackend interface {
	QueryLogs(ctx context.Context, tenant, query, service string, from, to time.Time, limit int) ([]segment.LogRecord, error)
	QueryMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time) ([]segment.MetricPointRecord, error)
	// StreamMetrics yields metric points incrementally so metadata-only callers
	// (label and series discovery) never buffer the full result set in memory.
	StreamMetrics(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricPointRecord) error) error
	// StreamMetricSeries yields per-series metadata from the storage chunk
	// series index without reading sample data.
	StreamMetricSeries(ctx context.Context, tenant string, query segment.MetricQuery, from, to time.Time, yield func(segment.MetricSeriesMeta) error) error
	QueryTraces(ctx context.Context, tenant, traceID, service string, from, to time.Time, limit int) ([]segment.TraceRecord, error)
	QueryDuckDBSQL(ctx context.Context, tenant, dataset, query string, from, to time.Time, limit int, visiblePartitions []string, restricted bool) (monofsstore.DuckDBSQLResponse, error)
}

// serviceDiscoverySource is implemented by the MonoFS logengine client when
// the manifest-backed service catalog RPC is available.
type serviceDiscoverySource interface {
	QueryServiceDiscovery(ctx context.Context, tenant string, from, to time.Time) (segment.ServiceDiscoverySnapshot, error)
}

type Service struct {
	defaultTenant          string
	tenantHeader           string
	guardianURL            string
	guardianAPIURL         string
	defaultPartition       string
	logEngine              LogEngineBackend
	aws                    proxy.AWSClient
	awsViaRouter           bool
	gcp                    proxy.GCPClient
	gcpViaRouter           bool
	proxyRouter            *proxy.Router
	guardianClient         *http.Client
	rulesProxy             *httputil.ReverseProxy
	sentinelProxy          *httputil.ReverseProxy
	onCallProxy            *httputil.ReverseProxy
	onCallToken            string
	rulesToken             string
	rulesIdentitySecret    string
	sentinelToken          string
	sentinelIdentitySecret string
	policyGate             *access.PolicyGate
	metricsDenyAll         bool
	dashboardStore         DashboardStore
	errorStore             ErrorStore
	costStore              CostStore
	profileStore           ProfileStore
	rumStore               *rum.Store
	rumPolicy              rum.Policy
	rumLimiter             *rum.Limiter
	quotaEngine            *quota.Engine
	quotaProvider          *quota.Provider
	auditLogPath           string
	auditReader            AuditReader
	atlasEventsMu          sync.RWMutex
	atlasEvents            []map[string]any
	atlasEventSeq          int64
	displayProfiles        *doctorDisplay.Service
	ingestURL              string
	ingestToken            string
	ingestClient           *http.Client

	traceDiscoveryMu       sync.Mutex
	traceDiscoveryCacheTTL time.Duration
	traceDiscoveryWindow   time.Duration
	traceTagValuesCache    map[string]traceTagValuesCacheEntry
	traceTagsCache         map[string]traceTagsCacheEntry
	traceScopesCache       map[string]traceScopesCacheEntry

	discoveryCacheOnce sync.Once
	discoveryCache     *discoveryCache

	metricsCacheOnce sync.Once
	metricsCache     *resultCache

	evalMetricCacheOnce sync.Once
	evalMetricCache     *l1MetricCache

	evalMetricL2Once sync.Once
	evalMetricL2     *valkeyL2Cache

	prefetchStoreOnce sync.Once
	prefetchStore     PrefetchStore

	driftWatcherOnce sync.Once
	driftWatcher     *DriftWatcher

	prefetchExecOnce sync.Once
	prefetchExec     *PrefetchExecutor

	// queryFlight coalesces identical in-flight PromQL queries so a burst of
	// clients asking the same question does not multiply backend fan-out.
	queryFlight queryFlightGroup

	// federationHealth is supplied by the query process when federated
	// providers are configured. It reports aggregate target circuits for the
	// endpoint UI and keeps the synthetic aws/gcp backend status honest.
	federationHealth func() map[string]any
}

// getDiscoveryCache lazily initializes the catalog cache so tests that build a
// Service literal keep working without extra setup.
func (s *Service) getDiscoveryCache() *discoveryCache {
	s.discoveryCacheOnce.Do(func() {
		s.discoveryCache = newDiscoveryCache(time.Minute)
	})
	return s.discoveryCache
}

// getMetricsCache returns the short-TTL PromQL result cache. Metrics are not
// partition-filtered by the access policy, so caching the local engine's raw
// result is safe; callers receive a shallow copy before request-level identity
// filters are applied.
func (s *Service) getMetricsCache() *resultCache {
	s.metricsCacheOnce.Do(func() {
		ttl := queryCacheTTLFromEnv()
		if ttl > 0 {
			// Bound memory: PromQL results can be wide, so keep a smaller
			// number of distinct result sets than the log catalog cache.
			s.metricsCache = newResultCacheWithLimit(ttl, 64)
		}
	})
	return s.metricsCache
}

// discoveryScopeKey identifies the caller's effective log/trace visibility. It
// lets the catalog cache serve users with the same partition access without
// ever sharing a filtered response across different scopes.
func (s *Service) discoveryScopeKey(ctx context.Context, signals ...policy.Signal) string {
	if s.policyGate == nil || !s.policyGate.Enforced() {
		return "all"
	}
	id := identityFromContext(ctx)
	parts := make([]string, 0)
	for _, signal := range signals {
		visible, restricted := s.policyGate.VisiblePartitions(id, signal)
		if !restricted {
			return "all"
		}
		parts = append(parts, visible...)
	}
	sort.Strings(parts)
	if len(parts) == 0 {
		return "none"
	}
	out := parts[:0]
	for _, partition := range parts {
		if len(out) == 0 || out[len(out)-1] != partition {
			out = append(out, partition)
		}
	}
	return strings.Join(out, ",")
}

func discoveryBucket(now time.Time) string {
	return now.UTC().Truncate(time.Minute).Format(time.RFC3339)
}

// PolicyScoped reports whether local reads are filtered by the partition
// access policy. The proxy router must only skip the endpoint OWNERS gate for
// local storage when this is true; otherwise local storage stays fail-closed.
func (s *Service) PolicyScoped() bool {
	return s != nil && s.policyGate != nil
}

// SetPolicyGate installs the repo-managed access policy. Logs and traces are
// filtered per partition by the caller's identity; metrics are never filtered.
// SetMetricsDenyAll closes the legacy always-visible metrics path when the
// metrics ACL is set to enforce but no policy source is configured. With no
// policy there is no grant to evaluate, so the only safe answer is deny.
func (s *Service) SetMetricsDenyAll(deny bool) { s.metricsDenyAll = deny }

func (s *Service) SetPolicyGate(gate *access.PolicyGate) {
	if gate == nil {
		return
	}
	s.policyGate = gate
	s.logEngine = &policyBackend{inner: s.logEngine, gate: gate}
}

// SetAWSBackend configures the optional AWS (CloudWatch/X-Ray) federation
// backend served by guardian-pusher-aws. The client may be a legacy single
// pusher or a multi-account federation manager.
func (s *Service) SetAWSBackend(client proxy.AWSClient) {
	if client == nil {
		s.aws = nil
		return
	}
	s.aws = client
}

// SetAWSViaRouter records that proxyRouter already owns the AWS backend. It
// prevents native handlers from querying AWS twice (once through the router
// and once through the direct Service.aws fallback).
func (s *Service) SetAWSViaRouter(viaRouter bool) {
	s.awsViaRouter = viaRouter
}

// SetGCPBackend configures the optional GCP (Cloud Monitoring/Logging/Trace)
// federation backend served by guardian-pusher-gcp.
func (s *Service) SetGCPBackend(client proxy.GCPClient) {
	if client == nil {
		s.gcp = nil
		return
	}
	s.gcp = client
}

// SetGCPViaRouter records that proxyRouter already owns the GCP backend.
func (s *Service) SetGCPViaRouter(viaRouter bool) {
	s.gcpViaRouter = viaRouter
}

type federationStatusProvider interface {
	Status() map[string]any
}

type federationScopedStatusProvider interface {
	StatusFor(func(string) bool) map[string]any
}

type federationTargetProvider interface {
	TargetsPage(context.Context, string, string, string, string, string, int) federation.TargetPage
}

type federationScopedTargetProvider interface {
	TargetsPageFor(context.Context, federation.TargetPageOptions) federation.TargetPage
}

type federationPlanProvider interface {
	DebugPlan(context.Context, string, federation.Signal, string, string, string) map[string]any
}

// federationPartitionFilter returns nil when the caller can see the whole
// catalog, or a predicate scoped to the caller's partitions when access policy
// enforcement is active.
func (s *Service) federationPartitionFilter(ctx context.Context) func(string) bool {
	if s.policyGate == nil || !s.policyGate.Enforced() {
		return nil
	}
	id := identityFromContext(ctx)
	return func(partition string) bool {
		return s.policyGate.CanSeePartition(id, partition)
	}
}

func (s *Service) handleFederationStatus(w http.ResponseWriter, r *http.Request) {
	visible := s.federationPartitionFilter(r.Context())
	if provider, ok := s.aws.(federationScopedStatusProvider); ok {
		writeJSON(w, http.StatusOK, provider.StatusFor(visible))
		return
	}
	if visible != nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	if provider, ok := s.aws.(federationStatusProvider); ok {
		writeJSON(w, http.StatusOK, provider.Status())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
}

// handleFederationTargets returns the paginated target detail view. Tokens are
// never included; only routing metadata and circuit health are exposed.
// handleFederationPlan exposes the planner decision for admin debugging.
func (s *Service) handleFederationPlan(w http.ResponseWriter, r *http.Request) {
	provider, ok := s.aws.(federationPlanProvider)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	if s.policyGate != nil && !s.policyGate.IsAdmin(identityFromContext(r.Context())) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "federation plan is admin only"})
		return
	}
	q := r.URL.Query()
	signal := federation.Signal(strings.ToLower(strings.TrimSpace(q.Get("signal"))))
	writeJSON(w, http.StatusOK, provider.DebugPlan(
		r.Context(),
		q.Get("query"),
		signal,
		q.Get("account"),
		q.Get("region"),
		q.Get("partition"),
	))
}

func (s *Service) handleFederationTargets(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	includeMetadata := false
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("include_metadata"))) {
	case "1", "true", "yes":
		includeMetadata = true
	}
	visible := s.federationPartitionFilter(r.Context())
	opts := federation.TargetPageOptions{
		Account:          r.URL.Query().Get("account"),
		Region:           r.URL.Query().Get("region"),
		Partition:        r.URL.Query().Get("partition"),
		Query:            r.URL.Query().Get("q"),
		Cursor:           r.URL.Query().Get("cursor"),
		Limit:            limit,
		VisiblePartition: visible,
		IncludeMetadata:  includeMetadata,
	}
	if provider, ok := s.aws.(federationScopedTargetProvider); ok {
		writeJSON(w, http.StatusOK, provider.TargetsPageFor(r.Context(), opts))
		return
	}
	if visible != nil {
		writeJSON(w, http.StatusOK, federation.TargetPage{Targets: []map[string]any{}})
		return
	}
	if provider, ok := s.aws.(federationTargetProvider); ok {
		writeJSON(w, http.StatusOK, provider.TargetsPage(
			r.Context(),
			opts.Account,
			opts.Region,
			opts.Partition,
			opts.Query,
			opts.Cursor,
			opts.Limit,
		))
		return
	}
	writeJSON(w, http.StatusOK, federation.TargetPage{Targets: []map[string]any{}})
}

// SetTenantHeader sets the HTTP header used to route queries to a tenant when
// no explicit tenant query parameter is supplied.
func (s *Service) SetTenantHeader(header string) {
	if strings.TrimSpace(header) == "" {
		header = "X-Doctor-Tenant"
	}
	s.tenantHeader = header
}

// SetGuardianURL sets the URL of the Guardian web UI shown as a header link.
func (s *Service) SetGuardianURL(u string) { s.guardianURL = tlsconfig.URL(u) }

// SetGuardianAPIURL sets the Guardian API base URL used for server-side fetches.
func (s *Service) SetGuardianAPIURL(u string) { s.guardianAPIURL = tlsconfig.URL(u) }

// SetDefaultPartition sets the partition pre-filled in the topology form.
func (s *Service) SetDefaultPartition(p string) { s.defaultPartition = p }

// SetDashboardStore installs the shared dashboard persistence store.
func (s *Service) SetDashboardStore(store DashboardStore) {
	s.dashboardStore = store
}

// SetQuota installs the partition quota provider and enforcement engine.
func (s *Service) SetQuota(provider *quota.Provider, engine *quota.Engine) {
	s.quotaProvider = provider
	s.quotaEngine = engine
}

// SetIngestUsage configures the optional doctor-ingest usage proxy used by the
// quota dashboard.
func (s *Service) SetIngestUsage(url, token string) {
	s.ingestURL = tlsconfig.URL(strings.TrimRight(strings.TrimSpace(url), "/"))
	s.ingestToken = strings.TrimSpace(token)
	if s.ingestURL == "" {
		return
	}
	if s.ingestClient == nil {
		s.ingestClient = tlsconfig.HTTPClient(5 * time.Second)
	}
}

// SetRulesURL configures the doctor-rules API base URL used by the UI proxy.
func (s *Service) SetRulesURL(raw string) {
	raw = tlsconfig.URL(raw)
	if raw == "" {
		s.rulesProxy = nil
		return
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" {
		s.rulesProxy = nil
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = tlsconfig.Transport()
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		if token := strings.TrimSpace(s.rulesToken); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "rules service unavailable: " + err.Error()})
	}
	s.rulesProxy = proxy
}

// SetSentinelURL configures the doctor-sentinel API base URL used by the UI
// proxy. Sentinel is a separate process; doctor-query only forwards reads and
// operator actions.
func (s *Service) SetSentinelURL(raw string) {
	raw = tlsconfig.URL(raw)
	if raw == "" {
		s.sentinelProxy = nil
		return
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" {
		s.sentinelProxy = nil
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = tlsconfig.Transport()
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		director(req)
		// Sentinel trusts the forwarded identity only when it is signed over
		// exactly the headers we send, including partition scope.
		if secret := strings.TrimSpace(s.sentinelIdentitySecret); secret != "" {
			req.Header.Set("X-Doctor-Identity-Sig", alerting.SignIdentityWithPartitions(
				secret,
				req.Header.Get("X-Doctor-User"),
				req.Header.Get("X-Doctor-Admin"),
				req.Header.Get("X-Doctor-Groups"),
				req.Header.Get("X-Doctor-Partition-Access"),
			))
			if token := strings.TrimSpace(s.sentinelToken); token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
		} else {
			// Without a signing secret the proxy cannot safely assert a caller
			// identity. Fail closed: strip identity headers and do not present
			// the service token, which sentinel would treat as a service admin.
			req.Header.Del("Authorization")
			req.Header.Del("X-Doctor-User")
			req.Header.Del("X-Doctor-Admin")
			req.Header.Del("X-Doctor-Groups")
			req.Header.Del("X-Doctor-Partition-Access")
			req.Header.Del("X-Doctor-Identity-Sig")
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "sentinel service unavailable: " + err.Error()})
	}
	s.sentinelProxy = proxy
}

// SetOnCallURL configures the doctor-oncall API base URL used by the UI
// proxy. On-call is a separate process; doctor-query forwards reads and
// schedule/override mutations after checking partition access.
func (s *Service) SetOnCallURL(raw string) {
	raw = tlsconfig.URL(raw)
	if raw == "" {
		s.onCallProxy = nil
		return
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" {
		s.onCallProxy = nil
		return
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = tlsconfig.Transport()
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "on-call service unavailable: " + err.Error()})
	}
	s.onCallProxy = proxy
}

// SetOnCallToken configures the service credential the query proxy presents
// to doctor-oncall.
func (s *Service) SetOnCallToken(token string) {
	s.onCallToken = strings.TrimSpace(token)
}

func (s *Service) handleOnCallProxy(w http.ResponseWriter, r *http.Request) {
	if s.onCallProxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "on-call service is not configured"})
		return
	}
	partition := strings.TrimSpace(r.URL.Query().Get("partition"))
	if identity, ok := authz.IdentityFromContext(r.Context()); ok && s.policyGate != nil {
		if partition != "" && !s.policyGate.CanSeePartition(identity, partition) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			allowed := s.policyGate.IsAdmin(identity)
			if !allowed && partition != "" {
				switch s.policyGate.Role(identity, partition) {
				case authz.RoleAdmin, authz.RoleMaintainer:
					allowed = true
				}
			}
			if !allowed {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
		}
	}
	cloned := r.Clone(r.Context())
	if s.onCallToken != "" {
		cloned.Header.Set("Authorization", "Bearer "+s.onCallToken)
	}
	s.onCallProxy.ServeHTTP(w, cloned)
}

// SetSentinelToken configures the service credential the query proxy presents
// to doctor-sentinel. Sentinel requires it once DOCTOR_SENTINEL_SERVICE_TOKEN
// is set on the sentinel side.
func (s *Service) SetSentinelToken(token string) {
	s.sentinelToken = strings.TrimSpace(token)
}

// SetSentinelIdentitySecret configures the HMAC secret used to sign the
// caller identity (including partition scope) forwarded to doctor-sentinel.
func (s *Service) SetSentinelIdentitySecret(secret string) {
	s.sentinelIdentitySecret = strings.TrimSpace(secret)
}

// SetRulesIdentitySecret configures the HMAC secret used to forward the
// caller's verified identity to doctor-rules.
func (s *Service) SetRulesIdentitySecret(secret string) {
	s.rulesIdentitySecret = strings.TrimSpace(secret)
}

// SetRulesToken configures the service credential the query proxy presents to
// the rules API. The rules binary requires this token for every route except
// /healthz.
func (s *Service) SetRulesToken(token string) {
	s.rulesToken = strings.TrimSpace(token)
}

// guardianTimelineEntry mirrors Guardian's TimelineEntry JSON structure.
type guardianTimelineEntry struct {
	Kind               string            `json:"kind"`
	Timestamp          time.Time         `json:"timestamp"`
	Intent             string            `json:"intent,omitempty"`
	Asset              string            `json:"asset,omitempty"`
	Status             string            `json:"status"`
	DisplayStatus      string            `json:"displayStatus"`
	Title              string            `json:"title"`
	Message            string            `json:"message"`
	DeploymentRevision string            `json:"deploymentRevision,omitempty"`
	TaskID             string            `json:"taskID,omitempty"`
	Details            map[string]string `json:"details,omitempty"`
}

type guardianHistoryResponse struct {
	GeneratedAt time.Time               `json:"generatedAt"`
	Events      []guardianTimelineEntry `json:"events"`
}

// guardianTopologyNode mirrors Guardian's TopologyNode JSON structure.
type guardianTopologyNode struct {
	ID            string            `json:"id"`
	Label         string            `json:"label"`
	Kind          string            `json:"kind"`
	ParentID      string            `json:"parentID,omitempty"`
	Intent        string            `json:"intent,omitempty"`
	Asset         string            `json:"asset,omitempty"`
	AssetType     string            `json:"assetType,omitempty"`
	Status        string            `json:"status"`
	DisplayStatus string            `json:"displayStatus"`
	Health        string            `json:"health"`
	FlowState     string            `json:"flowState,omitempty"`
	FlowSource    string            `json:"flowSource,omitempty"`
	FlowUpdatedAt time.Time         `json:"flowUpdatedAt,omitempty"`
	Meta          map[string]string `json:"meta,omitempty"`
}

type guardianTopologyEdge struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
}

type guardianTopologyData struct {
	Partition string                 `json:"partition"`
	Nodes     []guardianTopologyNode `json:"nodes"`
	Edges     []guardianTopologyEdge `json:"edges"`
}

// guardianPartitionSummary is a minimal view returned by GET /api/partitions.
type guardianPartitionSummary struct {
	Name              string   `json:"name"`
	Status            string   `json:"status"`
	DisplayStatus     string   `json:"displayStatus"`
	Health            string   `json:"health"`
	LastHealth        string   `json:"lastHealth"`
	LastDisplayStatus string   `json:"lastDisplayStatus"`
	Errors            []string `json:"errors,omitempty"`
}

// fetchGuardianHistory calls GET {guardianURL}/api/partitions/{partition}/history.
// Returns nil, nil when guardianURL is unset.
func (s *Service) fetchGuardianHistory(ctx context.Context, partition string) (*guardianHistoryResponse, error) {
	guardianURL := s.guardianAPIBaseURL()
	if guardianURL == "" {
		return nil, nil
	}
	resp, err := s.guardianGET(ctx,
		fmt.Sprintf("/api/m2m/partitions/%s/history", partition),
		fmt.Sprintf("/api/partitions/%s/history", partition),
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return &guardianHistoryResponse{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("guardian history HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out guardianHistoryResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode guardian history: %w", err)
	}
	return &out, nil
}

// fetchGuardianPartitions returns all known partition names.
func (s *Service) fetchGuardianPartitions(ctx context.Context) ([]string, error) {
	rows, err := s.fetchGuardianPartitionSummaries(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.Name != "" {
			names = append(names, r.Name)
		}
	}
	return names, nil
}

func (s *Service) fetchGuardianPartitionSummaries(ctx context.Context) ([]guardianPartitionSummary, error) {
	guardianURL := s.guardianAPIBaseURL()
	if guardianURL == "" {
		return nil, nil
	}
	resp, err := s.guardianGET(ctx, "/api/m2m/partitions", "/api/partitions")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	var rows []guardianPartitionSummary
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, nil
	}
	return rows, nil
}

// fetchGuardianTopology calls GET {guardianURL}/api/partitions/{partition}/topology.
func (s *Service) fetchGuardianTopology(ctx context.Context, partition string) (*guardianTopologyData, error) {
	guardianURL := s.guardianAPIBaseURL()
	if guardianURL == "" {
		return nil, nil
	}
	resp, err := s.guardianGET(ctx,
		fmt.Sprintf("/api/m2m/partitions/%s/topology", partition),
		fmt.Sprintf("/api/partitions/%s/topology", partition),
	)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return &guardianTopologyData{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return &guardianTopologyData{}, nil
	}
	var out guardianTopologyData
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode guardian topology: %w", err)
	}
	return &out, nil
}

// parseWindow converts strings like "1h", "24h", "7d" to a duration.
func parseWindow(s string) time.Duration {
	s = strings.TrimSpace(strings.ToLower(s))
	switch {
	case strings.HasSuffix(s, "d"):
		n, _ := strconv.Atoi(strings.TrimSuffix(s, "d"))
		if n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	case strings.HasSuffix(s, "h"):
		n, _ := strconv.Atoi(strings.TrimSuffix(s, "h"))
		if n > 0 {
			return time.Duration(n) * time.Hour
		}
	case strings.HasSuffix(s, "m"):
		n, _ := strconv.Atoi(strings.TrimSuffix(s, "m"))
		if n > 0 {
			return time.Duration(n) * time.Minute
		}
	}
	return time.Hour // default 1h
}

func (s *Service) guardianAPIBaseURL() string {
	if strings.TrimSpace(s.guardianAPIURL) != "" {
		return s.guardianAPIURL
	}
	return s.guardianURL
}

func (s *Service) guardianGET(ctx context.Context, m2mPath, legacyPath string) (*http.Response, error) {
	base := strings.TrimRight(s.guardianAPIBaseURL(), "/")
	// Prefer the user-facing API: it enforces the caller's repo ACL and
	// returns the same data the Guardian UI shows. The M2M aliases are a
	// fallback for service-to-service callers.
	paths := []string{legacyPath, m2mPath}
	for i, p := range paths {
		url := base + p
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		if token := guardianTokenFromContext(ctx); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := s.guardianClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound && i == 0 {
			resp.Body.Close()
			continue
		}
		return resp, nil
	}
	return nil, fmt.Errorf("guardian request failed for %s", m2mPath)
}

func guardianHealthFromPartitionSummaries(partition string, summaries []guardianPartitionSummary) map[string]any {
	if len(summaries) == 0 {
		return nil
	}

	if partition != "" {
		for _, summary := range summaries {
			if summary.Name != partition {
				continue
			}
			level, score, recommendation, reason := guardianPartitionHealthPresentation(summary)
			return map[string]any{
				"partition": partition,
				"overall_health": map[string]any{
					"score":    score,
					"level":    level,
					"reason":   reason,
					"check_at": time.Now().UTC(),
				},
				"recent_failures": 0,
				"recent_drifts":   0,
				"recommendation":  recommendation,
			}
		}
		return nil
	}

	var healthy, attention, pending, failing int
	for _, summary := range summaries {
		switch guardianSummaryLevel(summary) {
		case "healthy":
			healthy++
		case "attention":
			attention++
		case "pending":
			pending++
		case "failing":
			failing++
		}
	}

	total := healthy + attention + pending + failing
	if total == 0 {
		return nil
	}

	level := "healthy"
	score := 1.0
	recommendation := "proceed"
	reason := fmt.Sprintf("%d partition(s) stable", healthy)
	switch {
	case failing > 0:
		level = "failing"
		score = 0.2
		recommendation = "rollback"
		reason = fmt.Sprintf("%d partition(s) need action", failing)
	case attention > 0:
		level = "attention"
		score = 0.6
		recommendation = "hold"
		reason = fmt.Sprintf("%d partition(s) need attention", attention)
	case pending > 0:
		level = "pending"
		score = 0.75
		recommendation = "hold"
		reason = fmt.Sprintf("%d partition(s) progressing", pending)
	}

	return map[string]any{
		"partition": partition,
		"overall_health": map[string]any{
			"score":    score,
			"level":    level,
			"reason":   reason,
			"check_at": time.Now().UTC(),
		},
		"recent_failures": 0,
		"recent_drifts":   0,
		"recommendation":  recommendation,
	}
}

func guardianPartitionHealthPresentation(summary guardianPartitionSummary) (level string, score float64, recommendation, reason string) {
	level = guardianSummaryLevel(summary)
	display := strings.TrimSpace(summary.DisplayStatus)
	if display == "" {
		display = strings.TrimSpace(summary.LastDisplayStatus)
	}
	if display == "" {
		display = strings.TrimSpace(summary.Status)
	}
	if len(summary.Errors) > 0 && strings.TrimSpace(summary.Errors[0]) != "" {
		reason = strings.TrimSpace(summary.Errors[0])
	} else {
		reason = display
	}

	switch level {
	case "healthy":
		return level, 1.0, "proceed", valueOrDefault(reason, "Stable")
	case "attention":
		return level, 0.6, "hold", valueOrDefault(reason, "Attention")
	case "pending":
		return level, 0.75, "hold", valueOrDefault(reason, "Progressing")
	case "failing":
		return level, 0.2, "rollback", valueOrDefault(reason, "Needs action")
	default:
		return "unknown", 0.5, "", valueOrDefault(reason, "Guardian status unknown")
	}
}

func guardianSummaryLevel(summary guardianPartitionSummary) string {
	level := strings.TrimSpace(summary.Health)
	if level == "" {
		level = strings.TrimSpace(summary.LastHealth)
	}
	return level
}

func valueOrDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// NewServiceLogEngine creates a query service backed by the monofs logengine.
func NewServiceLogEngine(c *monofsstore.LogEngineClient, defaultTenant string) *Service {
	var backend LogEngineBackend = c
	if c != nil {
		if ttl := queryCacheTTLFromEnv(); ttl > 0 {
			backend = newCachingBackend(backend, ttl)
		}
	}
	svc := &Service{
		defaultTenant:  defaultTenant,
		logEngine:      backend,
		guardianClient: tlsconfig.HTTPClient(15 * time.Second),
	}
	if reader := NewClickHouseAuditReaderFromEnv(); reader != nil {
		svc.auditReader = reader
	}
	svc.displayProfiles = doctorDisplay.NewFromEnv()
	return svc
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/ready", s.handleLokiReady)
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.Handle("/debug/pprof/heap", pprof.Handler("heap"))
	mux.Handle("/debug/pprof/goroutine", pprof.Handler("goroutine"))
	mux.Handle("/debug/pprof/mutex", pprof.Handler("mutex"))
	mux.Handle("/debug/pprof/block", pprof.Handler("block"))
	mux.HandleFunc("/api/v1/query", s.requireMetricsACL(s.handlePrometheusQuery))
	mux.HandleFunc("/api/v1/query_range", s.requireMetricsACL(s.handlePrometheusQueryRange))
	mux.HandleFunc("/api/v1/labels", s.requireMetricsACL(s.handlePrometheusLabels))
	mux.HandleFunc("/api/v1/label/", s.requireMetricsACL(s.handlePrometheusLabelValues))
	mux.HandleFunc("/api/v1/series", s.requireMetricsACL(s.handlePrometheusSeries))
	mux.HandleFunc("/api/v1/metadata", s.handlePrometheusMetadata)
	mux.HandleFunc("/api/v1/query_exemplars", s.handlePrometheusQueryExemplars)
	mux.HandleFunc("/api/v1/rules", s.handlePrometheusRules)
	mux.HandleFunc("/api/v1/status/buildinfo", s.handlePrometheusBuildInfo)
	mux.HandleFunc("/loki/api/v1/query", s.handleLokiQuery)
	mux.HandleFunc("/loki/api/v1/query_range", s.handleLokiQueryRange)
	mux.HandleFunc("/loki/api/v1/labels", s.handleLokiLabels)
	mux.HandleFunc("/loki/api/v1/label/", s.handleLokiLabelValues)
	mux.HandleFunc("/loki/api/v1/series", s.handleLokiSeries)
	mux.HandleFunc("/loki/api/v1/index/stats", s.handleLokiIndexStats)
	mux.HandleFunc("/loki/api/v1/index/volume", s.handleLokiIndexVolume)
	mux.HandleFunc("/loki/api/v1/index/volume_range", s.handleLokiIndexVolumeRange)
	mux.HandleFunc("/loki/api/v1/patterns", s.handleLokiPatterns)
	mux.HandleFunc("/loki/api/v1/detected_fields", s.handleLokiDetectedFields)
	mux.HandleFunc("/loki/api/v1/detected_labels", s.handleLokiDetectedLabels)
	mux.HandleFunc("/loki/api/v1/status/buildinfo", s.handleLokiBuildInfo)
	mux.HandleFunc("/api/echo", s.handleTempoEcho)
	mux.HandleFunc("/api/status/buildinfo", s.handleTempoBuildInfo)
	mux.HandleFunc("/api/traces/", s.handleTempoTraceByID)
	mux.HandleFunc("/api/v2/traces/", s.handleTempoTraceByIDV2)
	mux.HandleFunc("/api/search", s.handleTempoSearch)
	mux.HandleFunc("/api/search/tags", s.handleTempoTags)
	mux.HandleFunc("/api/search/tag/", s.handleTempoTagValues)
	mux.HandleFunc("/api/v2/search/tags", s.handleTempoTagsV2)
	mux.HandleFunc("/api/v2/search/tag/", s.handleTempoTagValuesV2)
	mux.HandleFunc("/api/metrics/query_range", s.handleTempoMetricsQueryRange)
	mux.HandleFunc("/api/metrics/query", s.handleTempoMetricsQuery)
	mux.HandleFunc("/v1/spans/search", s.handleSpanSearch)
	mux.HandleFunc("/v1/traces/recent", s.handleRecentTraces)
	mux.HandleFunc("/v1/traces/count", s.handleTraceCount)
	mux.HandleFunc("/v1/traces/", s.handleTraceByID)
	mux.HandleFunc("/v1/logs/services", s.handleLogServices)
	mux.HandleFunc("/v1/logs/search", s.handleLogSearch)
	mux.HandleFunc("/v1/logs/count", s.handleLogCount)
	mux.HandleFunc("/v1/sql/query", s.handleDuckDBSQL)
	mux.HandleFunc("/v1/federation/status", s.handleFederationStatus)
	mux.HandleFunc("/v1/federation/targets", s.handleFederationTargets)
	mux.HandleFunc("/v1/federation/plan", s.handleFederationPlan)
	mux.HandleFunc("/v1/metrics/range", s.handleMetricRange)
	mux.HandleFunc("/v1/access/metrics/preview", s.handleMetricsAccessPreview)
	mux.HandleFunc("/v1/rules", s.handleRulesProxy)
	mux.HandleFunc("/v1/rules/", s.handleRulesProxy)
	mux.HandleFunc("/v1/alerts", s.handleSentinelProxy)
	mux.HandleFunc("/v1/alerts/", s.handleSentinelProxy)
	mux.HandleFunc("/v1/oncall/", s.handleOnCallProxy)
	mux.HandleFunc("/v1/slos", s.handleSentinelProxy)
	mux.HandleFunc("/v1/slos/", s.handleSentinelProxy)
	mux.HandleFunc("/v1/incidents", s.handleSentinelProxy)
	mux.HandleFunc("/v1/incidents/", s.handleSentinelProxy)
	mux.HandleFunc("/v1/alert-sets", s.handleSentinelProxy)
	mux.HandleFunc("/v1/alert-sets/", s.handleSentinelProxy)
	mux.HandleFunc("/v1/incident-policy", s.handleSentinelProxy)
	mux.HandleFunc("/v1/postmortem-engines", s.handleSentinelProxy)
	// Alertmanager v2 compatibility for Grafana's Alertmanager data source.
	mux.HandleFunc("/api/v2/status", s.handleSentinelProxy)
	mux.HandleFunc("/api/v2/alerts", s.handleSentinelProxy)
	mux.HandleFunc("/api/v2/alerts/groups", s.handleSentinelProxy)
	mux.HandleFunc("/api/v2/silences", s.handleSentinelProxy)
	mux.HandleFunc("/api/v2/silence/", s.handleSentinelProxy)
	mux.HandleFunc("/api/v2/", s.handleSentinelProxy)
	mux.HandleFunc("/v1/services/discover", s.handleServiceDiscovery)
	mux.HandleFunc("/v1/services/suggest", s.handleServiceSuggest)
	mux.HandleFunc("/v1/access/metrics/rejected", s.handleRejectedMetrics)
	mux.HandleFunc("/v1/rum/ingest", s.handleRUMIngest)
	mux.HandleFunc("/v1/rum/summary", s.handleRUMSummary)
	mux.HandleFunc("/rum.js", s.handleRUMSDK)
	mux.HandleFunc("/v1/profiles/", s.handleProfilesRouter)
	mux.HandleFunc("/v1/backup/catalog", s.handleBackupCatalog)
	mux.HandleFunc("/v1/cost/", s.handleCostRouter)
	mux.HandleFunc("/v1/cost", s.handleCostRouter)
	mux.HandleFunc("/v1/errors", s.handleErrorsRouter)
	mux.HandleFunc("/v1/errors/", s.handleErrorsRouter)
	mux.HandleFunc("/v1/dashboards", s.handleDashboardsRouter)
	mux.HandleFunc("/v1/dashboards/", s.handleDashboardsRouter)
	mux.HandleFunc("/v1/proxy/endpoints", s.handleProxyEndpoints)
	mux.HandleFunc("/v1/guardian/topology", s.handleGuardianTopology)
	mux.HandleFunc("/v1/guardian/events", s.handleGuardianEvents)
	mux.HandleFunc("/v1/atlas/events", s.handleAtlasEvents)
	mux.HandleFunc("/v1/guardian/health", s.handleGuardianHealth)
	mux.HandleFunc("/v1/guardian/overview", s.handleGuardianOverview)
	mux.HandleFunc("/v1/guardian/probes", s.handleGuardianProbes)
	mux.HandleFunc("/v1/ui/config", s.handleUIConfig)
	mux.HandleFunc("/v1/ui/user", s.handleUIUser)
	mux.HandleFunc("/v1/quota", s.handleQuota)
	mux.HandleFunc("/v1/audit/events", s.handleAuditEvents)
	mux.HandleFunc("/v1/audit/status", s.handleAuditStatus)
	mux.HandleFunc("/v1/cache/stats", s.handleCacheStats)
	mux.HandleFunc("/v1/prefetch/candidates", s.handlePrefetchCandidates)
	mux.HandleFunc("/v1/display-profiles", s.handleDisplayProfiles)
	mux.HandleFunc("/v1/display-profiles/effective", s.handleDisplayEffective)
	mux.HandleFunc("/", s.handleUI)
	return s.withDisplayMapping(withHTTPMetrics(withSecurityHeaders(withBodyLimit(withRequestID(withMutationOriginCheck(withAuditLoggingTo(withWarningHeaders(s.guardianTokenMiddleware(mux)), s.auditLogPath)))))))
}

// guardianTokenKey carries the caller's OIDC token to server-side Guardian
// requests. Guardian enforces its repo ACL on /api/partitions (and the M2M
// aliases), so the Doctor must forward the user's identity instead of calling
// anonymously and receiving an empty overview.
type guardianTokenKey struct{}

func withGuardianToken(ctx context.Context, token string) context.Context {
	if strings.TrimSpace(token) == "" {
		return ctx
	}
	return context.WithValue(ctx, guardianTokenKey{}, strings.TrimSpace(token))
}

func guardianTokenFromContext(ctx context.Context) string {
	token, _ := ctx.Value(guardianTokenKey{}).(string)
	return token
}

func guardianTokenFromRequest(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[len("Bearer "):])
	}
	if cookie, err := r.Cookie("doctor_session"); err == nil {
		return strings.TrimSpace(cookie.Value)
	}
	return ""
}

func (s *Service) guardianTokenMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := guardianTokenFromRequest(r); token != "" {
			r = r.WithContext(withGuardianToken(r.Context(), token))
		}
		next.ServeHTTP(w, r)
	})
}

// handleRulesProxy exposes the doctor-rules list/detail, manual-evaluate, and
// partition-scoped mutation endpoints through the query UI origin. Mutations
// require maintainer/admin access to the target partition.
func (s *Service) handleRulesProxy(w http.ResponseWriter, r *http.Request) {
	if s.rulesProxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "recording rules service is not configured"})
		return
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		if r.URL.Path != "/v1/rules/evaluate" {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
	case http.MethodPut, http.MethodDelete:
		partition, ok := rulesProxyPartition(r.URL.Path)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path must be /v1/rules/{partition}/{group}"})
			return
		}
		if s.policyGate != nil {
			identity, _ := authz.IdentityFromContext(r.Context())
			if !s.policyGate.CanModifyPartition(identity, partition) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "not authorized to modify rules for this partition"})
				return
			}
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	// Forward the caller's identity to doctor-rules so per-partition ownership
	// is enforced there too. The service token remains as the transport
	// credential; the signed identity is what the authorizer uses.
	r.Header.Del(auth.InternalIdentityHeader)
	if s.rulesIdentitySecret != "" {
		if identity, ok := authz.IdentityFromContext(r.Context()); ok && !identity.IsAnonymous() {
			token, err := auth.SignInternalIdentity(s.rulesIdentitySecret, identity, time.Minute, time.Now().UTC())
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "sign internal identity: " + err.Error()})
				return
			}
			r.Header.Set(auth.InternalIdentityHeader, token)
		}
	}
	s.rulesProxy.ServeHTTP(w, r)
}

func rulesProxyPartition(path string) (string, bool) {
	rest := strings.TrimPrefix(path, "/v1/rules/")
	if rest == path {
		return "", false
	}
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return "", false
	}
	switch parts[0] {
	case "evaluate", "status":
		return "", false
	}
	return parts[0], true
}

// handleSentinelProxy forwards alert reads and operator actions to
// doctor-sentinel. Identity headers are derived from the caller's verified
// identity; Sentinel performs the authoritative capability checks.
func (s *Service) handleSentinelProxy(w http.ResponseWriter, r *http.Request) {
	if s.sentinelProxy == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sentinel service is not configured"})
		return
	}
	cloned := r.Clone(r.Context())
	partition := sentinelRequestPartition(r)
	if identity, ok := authz.IdentityFromContext(r.Context()); ok {
		display := identity.Email
		if display == "" {
			display = identity.Subject
		}
		if display == "" {
			display = identity.ClientID
		}
		if display != "" {
			cloned.Header.Set("X-Doctor-User", display)
		}
		if len(identity.Groups) > 0 {
			cloned.Header.Set("X-Doctor-Groups", strings.Join(identity.Groups, ","))
		}
		if s.policyGate != nil && s.policyGate.IsAdmin(identity) {
			cloned.Header.Set("X-Doctor-Admin", "true")
			cloned.Header.Set("X-Doctor-Partition-Access", "*")
		} else if s.policyGate != nil && partition != "" {
			if !s.policyGate.CanSeePartition(identity, partition) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
				return
			}
			// A partition-scoped admin or maintainer may mutate alerts, SLOs,
			// and rules for that partition even when they are not a global
			// admin (IsAdmin requires a "*" grant). The forwarded Admin flag
			// stays bounded by the partition access header below.
			switch s.policyGate.Role(identity, partition) {
			case authz.RoleAdmin, authz.RoleMaintainer:
				cloned.Header.Set("X-Doctor-Admin", "true")
			}
			cloned.Header.Set("X-Doctor-Partition-Access", partition)
		} else if s.policyGate != nil {
			// Tenant-wide alert summaries (used by Fleet and Subspace) should
			// include every partition the caller can see, not just the ones
			// named in the URL. Use the partition scope rather than a telemetry
			// signal: SignalMetrics is always unrestricted and would leave the
			// header unset.
			if visible, restricted := s.policyGate.AccessiblePartitions(identity); restricted && len(visible) > 0 {
				cloned.Header.Set("X-Doctor-Partition-Access", strings.Join(visible, ","))
			}
		}
	}
	s.sentinelProxy.ServeHTTP(w, cloned)
}

func sentinelRequestPartition(r *http.Request) string {
	if partition := strings.TrimSpace(r.URL.Query().Get("partition")); partition != "" {
		return partition
	}
	// Alert-set paths carry the set name, not a partition. The partition is
	// always supplied as a query parameter by the UI and is handled above.
	if strings.HasPrefix(r.URL.Path, "/v1/alert-sets/") {
		return ""
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/alerts/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case len(parts) >= 3 && (parts[0] == "rules" || parts[0] == "silences"):
		return strings.TrimSpace(parts[1])
	case len(parts) >= 3 && parts[0] == "subspace":
		return strings.TrimSpace(parts[1])
	default:
		return ""
	}
}

func (s *Service) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Service) handleUIConfig(w http.ResponseWriter, r *http.Request) {
	defaultTenant := strings.TrimSpace(s.defaultTenant)
	if defaultTenant == "" {
		defaultTenant = "default"
	}
	payload := map[string]any{
		"default_tenant":    defaultTenant,
		"guardian_url":      s.guardianURL,
		"default_partition": s.defaultPartition,
	}
	// A configured default partition (for example the platform "doctor"
	// partition) may not be visible to a restricted identity. Return the list
	// the caller may actually read and pre-select one of those instead, so
	// partition-scoped pages never start against a partition the API rejects.
	if s.policyGate != nil {
		if identity, ok := authz.IdentityFromContext(r.Context()); ok && !identity.IsAnonymous() {
			if partitions, restricted := s.policyGate.AccessiblePartitions(identity); restricted {
				payload["accessible_partitions"] = partitions
				switch {
				case len(partitions) == 0:
					payload["default_partition"] = ""
				case !slices.Contains(partitions, s.defaultPartition):
					payload["default_partition"] = partitions[0]
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

// handleUIUser reports the signed-in caller for the header.
func (s *Service) handleUIUser(w http.ResponseWriter, r *http.Request) {
	identity, _ := authz.IdentityFromContext(r.Context())
	display := identity.Email
	if display == "" {
		display = identity.Subject
	}
	if display == "" {
		display = identity.ClientID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": !identity.IsAnonymous(),
		"subject":       identity.Subject,
		"email":         identity.Email,
		"groups":        identity.Groups,
		"client_id":     identity.ClientID,
		"display":       display,
	})
}

func (s *Service) handleTraceByID(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimPrefix(r.URL.Path, "/v1/traces/")
	if traceID == "" {
		http.Error(w, "trace id is required", http.StatusBadRequest)
		return
	}
	tenant := s.tenantFromRequest(r)
	from := time.Now().UTC().Add(-24 * time.Hour)
	to := time.Now().UTC()
	traceID, err := s.resolveTraceID(r.Context(), tenant, traceID, from, to)
	if err != nil {
		if isAccessDenied(err) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		writeInternalError(w, r, err)
		return
	}
	if traceID == "" {
		http.Error(w, "trace not found", http.StatusNotFound)
		return
	}

	var spans []segment.TraceRecord
	truncatedAt := 0
	if s.proxyRouter != nil {
		records, warnings, err := s.proxyRouter.GetTrace(r.Context(), tenant, traceID)
		if err != nil {
			if isAccessDenied(err) {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			writeInternalError(w, r, err)
			return
		}
		if len(records) == 0 {
			http.Error(w, "trace not found", http.StatusNotFound)
			return
		}
		writeProxyWarnings(w, warnings)
		spans = records
		if len(spans) >= traceGetSpanLimit {
			truncatedAt = traceGetSpanLimit
		}
	} else {
		const legacyTraceSpanLimit = 1000
		var err error
		spans, err = s.logEngine.QueryTraces(r.Context(), tenant, traceID, "", from, to, legacyTraceSpanLimit)
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
		if len(spans) == 0 {
			http.Error(w, "trace not found", http.StatusNotFound)
			return
		}
		if len(spans) >= legacyTraceSpanLimit {
			truncatedAt = legacyTraceSpanLimit
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].StartTime.Before(spans[j].StartTime) })
	resp := map[string]any{
		"trace_id": traceID,
		"spans":    spans,
	}
	// The store caps trace detail at a fixed number of spans, so a large trace
	// arrives as a partial (and possibly rootless) slice. Tell clients the
	// result is incomplete instead of letting them render it as the whole trace.
	if truncatedAt > 0 {
		resp["truncated"] = true
		resp["span_limit"] = truncatedAt
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleSpanSearch(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	traceID := strings.TrimSpace(r.URL.Query().Get("trace_id"))
	from := parseTime(r.URL.Query().Get("from"))
	to := parseTime(r.URL.Query().Get("to"))
	limit := parseLimit(r.URL.Query().Get("limit"), 100, 1000)

	if from.IsZero() {
		from = time.Now().UTC().Add(-1 * time.Hour)
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}

	var spans []segment.TraceRecord
	if s.proxyRouter != nil {
		var err error
		spans, err = s.searchSpansViaRouter(r, tenant, service, traceID, from, to, limit)
		if err != nil {
			if isAccessDenied(err) {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			writeInternalError(w, r, err)
			return
		}
	} else {
		var err error
		spans, err = s.logEngine.QueryTraces(r.Context(), tenant, traceID, service, from, to, limit)
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].StartTime.Equal(spans[j].StartTime) {
			return spans[i].SpanID < spans[j].SpanID
		}
		return spans[i].StartTime.After(spans[j].StartTime)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"service":  service,
		"trace_id": traceID,
		"returned": len(spans),
		"spans":    spans,
	})
}

func (s *Service) handleLogSearch(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	identity := identityFromRequest(r)
	partition := identity.Partition
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	logGroup := strings.TrimSpace(r.URL.Query().Get("logGroup"))
	if logGroup == "" {
		logGroup = strings.TrimSpace(r.URL.Query().Get("log_group"))
	}
	from := parseTime(r.URL.Query().Get("from"))
	to := parseTime(r.URL.Query().Get("to"))
	limit := parseLimit(r.URL.Query().Get("limit"), 100, 1000)

	if from.IsZero() {
		from = time.Now().UTC().Add(-1 * time.Hour)
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}

	// Reject broad live-AWS searches before any fan-out. Native/local queries
	// and GCP log-name selectors are unaffected.
	gcpLogGroup := isGCPLogName(logGroup)
	if _, awsMode := proxy.AWSQueryMode(query); awsMode != proxy.AWSQueryNone || (logGroup != "" && !gcpLogGroup) {
		groups := []string(nil)
		if logGroup != "" && !gcpLogGroup {
			groups = []string{logGroup}
		}
		if err := s.checkAWSLogScope(r.Context(), query, groups); err != nil {
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
	}

	var results []segment.LogRecord
	if s.proxyRouter != nil {
		records, warnings, err := s.proxyRouter.Logs(r.Context(), tenant, logSearchPushdown(service, query, logGroup, identity), from, to, limit)
		if err != nil {
			if isAccessDenied(err) {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			writeInternalError(w, r, err)
			return
		}
		// The proxy router serves native storage and, for federated installs,
		// metrics/traces. It can return no AWS log records even when AWS
		// federation is healthy, so query the AWS log manager directly unless
		// the router already supplied AWS records.
		if s.aws != nil && (!s.awsViaRouter || !hasLogSource(records, proxy.SourceAWS)) {
			// When the search explicitly selects the AWS source, also query
			// CloudWatch and merge the records. The CloudWatch log-group picker
			// is an AWS selector too, so it must not depend on the free-text
			// query containing source="aws".
			if logGroup != "" && !gcpLogGroup {
				plan := lokiPlan{selector: fmt.Sprintf(`{source="aws", aws_log_group=%q}`, logGroup)}
				if awsLogs := s.queryAWSLogsForLoki(r.Context(), tenant, plan, from, to, limit); len(awsLogs) > 0 {
					records = proxy.MergeLogs(records, proxy.LogRemote{Source: proxy.SourceAWS, Records: awsLogs})
				}
			} else if plan, parseErr := parseLokiPlan(query); parseErr == nil {
				if awsLogs := s.queryAWSLogsForLoki(r.Context(), tenant, plan, from, to, limit); len(awsLogs) > 0 {
					records = proxy.MergeLogs(records, proxy.LogRemote{Source: proxy.SourceAWS, Records: awsLogs})
				}
			}
		}
		writeProxyWarnings(w, warnings)
		results = records
	} else if logGroup != "" {
		// A log group selector is AWS-specific; without the proxy router there
		// is no CloudWatch backend to query.
		results = nil
	} else {
		var err error
		if raw, ok := s.logEngine.(rawLogQueryBackend); ok {
			selector := identity.logSelector(service)
			if query != "" {
				selector += " |= " + strconv.Quote(query)
			}
			results, err = raw.QueryLogsRaw(r.Context(), tenant, selector, from, to, limit)
		} else {
			results, err = s.logEngine.QueryLogs(r.Context(), tenant, query, service, from, to, limit)
		}
		if err != nil {
			writeInternalError(w, r, err)
			return
		}
	}
	if service != "" || identity.active() {
		filtered := results[:0]
		for _, result := range results {
			if service != "" && result.Service != service {
				continue
			}
			resultPartition, resultIntent, resultAsset := logIdentity(result)
			if !identity.matches(resultPartition, resultIntent, resultAsset) {
				continue
			}
			filtered = append(filtered, result)
		}
		results = filtered
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Timestamp.After(results[j].Timestamp) })

	writeJSON(w, http.StatusOK, map[string]any{
		"service":   service,
		"query":     query,
		"partition": partition,
		"intent":    identity.Intent,
		"asset":     identity.Asset,
		"returned":  len(results),
		"results":   results,
	})
}

func (s *Service) handleMetricRange(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	metricName := strings.TrimSpace(r.URL.Query().Get("metric"))
	if metricName == "" {
		http.Error(w, "metric is required", http.StatusBadRequest)
		return
	}
	from := parseTime(r.URL.Query().Get("from"))
	to := parseTime(r.URL.Query().Get("to"))
	if from.IsZero() {
		from = time.Now().UTC().Add(-1 * time.Hour)
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}
	lookup := s.prepareMetricCacheLookup(r, tenant, "/v1/metrics/range", metricName, from, to, 0)
	if lookup.tryServe(w, r, s) {
		return
	}
	points := make([]segment.MetricPointRecord, 0, 1024)
	scanned := 0
	err := s.logEngine.StreamMetrics(r.Context(), tenant, segment.MetricQuery{MetricName: metricName}, from, to, func(point segment.MetricPointRecord) error {
		scanned++
		if scanned > maxMetricRangePoints {
			return errMetricQueryTooBroad
		}
		points = append(points, point)
		return nil
	})
	if err != nil {
		if errors.Is(err, errMetricQueryTooBroad) {
			http.Error(w, "metric has too many points; narrow the time range", http.StatusUnprocessableEntity)
			return
		}
		writeInternalError(w, r, err)
		return
	}
	sort.Slice(points, func(i, j int) bool { return points[i].Timestamp.Before(points[j].Timestamp) })
	lookup.storeAndWrite(w, r, http.StatusOK, len(points), map[string]any{
		"metric": metricName,
		"points": points,
	})
}

func (s *Service) handleGuardianTopology(w http.ResponseWriter, r *http.Request) {
	partition := strings.TrimSpace(r.URL.Query().Get("partition"))
	tenant := s.tenantFromRequest(r)

	type outNode struct {
		ID            string            `json:"id"`
		Type          string            `json:"type"`
		Name          string            `json:"name"`
		Partition     string            `json:"partition"`
		ParentID      string            `json:"parent_id,omitempty"`
		Intent        string            `json:"intent,omitempty"`
		Asset         string            `json:"asset,omitempty"`
		Status        string            `json:"status"`
		TargetPusher  string            `json:"target_pusher,omitempty"`
		LastEventAt   string            `json:"last_event_at"`
		FlowState     string            `json:"flow_state,omitempty"`
		FlowSource    string            `json:"flow_source,omitempty"`
		FlowUpdatedAt string            `json:"flow_updated_at,omitempty"`
		Health        map[string]any    `json:"health"`
		Meta          map[string]string `json:"meta,omitempty"`
	}
	type outEdge struct {
		From     string `json:"from"`
		To       string `json:"to"`
		Relation string `json:"relation"`
	}

	if s.guardianAPIBaseURL() == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":    tenant,
			"partition": partition,
			"nodes":     []any{},
			"edges":     []any{},
			"built_at":  time.Now().UTC(),
		})
		return
	}

	// Fleet-wide: fetch topology for all partitions and merge.
	if partition == "" {
		allNodes, allEdges := s.fetchAllGuardianTopologies(r.Context())
		out := make([]outNode, 0, len(allNodes))
		for _, n := range allNodes {
			healthScore, healthLevel := doctorNodeHealthFromGuardian(n.guardianTopologyNode)
			meta := buildMetaFromGuardianNode(n)
			out = append(out, outNode{
				ID:            n.ID,
				Type:          n.Kind,
				Name:          n.Label,
				Partition:     n.Partition,
				ParentID:      n.ParentID,
				Intent:        n.Intent,
				Asset:         n.Asset,
				Status:        n.Status,
				FlowState:     strings.TrimSpace(n.FlowState),
				FlowSource:    strings.TrimSpace(n.FlowSource),
				FlowUpdatedAt: formatRFC3339OrEmpty(n.FlowUpdatedAt),
				Health:        map[string]any{"score": healthScore, "level": healthLevel},
				Meta:          meta,
			})
		}
		edges := make([]outEdge, 0, len(allEdges))
		for _, e := range allEdges {
			edges = append(edges, outEdge{From: e.From, To: e.To, Relation: e.Kind})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":   tenant,
			"nodes":    out,
			"edges":    edges,
			"built_at": time.Now().UTC(),
		})
		return
	}

	// Single partition topology.
	topo, err := s.fetchGuardianTopology(r.Context(), partition)
	if err != nil || topo == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":    tenant,
			"partition": partition,
			"nodes":     []any{},
			"edges":     []any{},
			"built_at":  time.Now().UTC(),
		})
		return
	}

	nodes := make([]outNode, 0, len(topo.Nodes))
	for _, n := range topo.Nodes {
		healthScore, healthLevel := doctorNodeHealthFromGuardian(n)
		meta := buildMetaFromGuardianNode(n)
		nodes = append(nodes, outNode{
			ID:            n.ID,
			Type:          n.Kind,
			Name:          n.Label,
			Partition:     partition,
			ParentID:      n.ParentID,
			Intent:        n.Intent,
			Asset:         n.Asset,
			Status:        n.Status,
			FlowState:     strings.TrimSpace(n.FlowState),
			FlowSource:    strings.TrimSpace(n.FlowSource),
			FlowUpdatedAt: formatRFC3339OrEmpty(n.FlowUpdatedAt),
			Health:        map[string]any{"score": healthScore, "level": healthLevel},
			Meta:          meta,
		})
	}
	edges := make([]outEdge, 0, len(topo.Edges))
	for _, e := range topo.Edges {
		edges = append(edges, outEdge{From: e.From, To: e.To, Relation: e.Kind})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":    tenant,
		"partition": partition,
		"nodes":     nodes,
		"edges":     edges,
		"built_at":  time.Now().UTC(),
	})
}

type augmentedTopologyNode struct {
	guardianTopologyNode
	Partition string
}

// fetchAllGuardianTopologies fetches topology for every partition and merges them.
func (s *Service) fetchAllGuardianTopologies(ctx context.Context) ([]augmentedTopologyNode, []guardianTopologyEdge) {
	partitions, err := s.fetchGuardianPartitions(ctx)
	if err != nil || len(partitions) == 0 {
		return nil, nil
	}

	type result struct {
		nodes []augmentedTopologyNode
		edges []guardianTopologyEdge
	}
	ch := make(chan result, len(partitions))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup

loop:
	for _, p := range partitions {
		// Acquire the slot before spawning so a large fleet cannot create one
		// blocked goroutine per partition.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		wg.Add(1)
		go func(part string) {
			defer wg.Done()
			defer func() { <-sem }()
			topo, err := s.fetchGuardianTopology(ctx, part)
			if err != nil || topo == nil {
				ch <- result{}
				return
			}
			nodes := make([]augmentedTopologyNode, 0, len(topo.Nodes))
			for _, n := range topo.Nodes {
				nodes = append(nodes, augmentedTopologyNode{
					guardianTopologyNode: n,
					Partition:            part,
				})
			}
			ch <- result{nodes: nodes, edges: topo.Edges}
		}(p)
	}
	wg.Wait()
	close(ch)

	var allNodes []augmentedTopologyNode
	var allEdges []guardianTopologyEdge
	for r := range ch {
		allNodes = append(allNodes, r.nodes...)
		allEdges = append(allEdges, r.edges...)
	}
	return allNodes, allEdges
}

func buildMetaFromGuardianNode(n any) map[string]string {
	meta := map[string]string{}
	switch node := n.(type) {
	case augmentedTopologyNode:
		for k, v := range node.Meta {
			meta[k] = v
		}
		if strings.TrimSpace(node.FlowState) != "" {
			meta["flow_state"] = node.FlowState
		}
		if strings.TrimSpace(node.FlowSource) != "" {
			meta["flow_source"] = node.FlowSource
		}
		if !node.FlowUpdatedAt.IsZero() {
			meta["flow_updated_at"] = node.FlowUpdatedAt.UTC().Format(time.RFC3339)
		}
	case guardianTopologyNode:
		for k, v := range node.Meta {
			meta[k] = v
		}
		if strings.TrimSpace(node.FlowState) != "" {
			meta["flow_state"] = node.FlowState
		}
		if strings.TrimSpace(node.FlowSource) != "" {
			meta["flow_source"] = node.FlowSource
		}
		if !node.FlowUpdatedAt.IsZero() {
			meta["flow_updated_at"] = node.FlowUpdatedAt.UTC().Format(time.RFC3339)
		}
	}
	return meta
}

func doctorNodeHealthFromGuardian(node guardianTopologyNode) (float64, string) {
	flow := strings.ToLower(strings.TrimSpace(node.FlowState))
	switch flow {
	case "healthy":
		return 1.0, "healthy"
	case "busy":
		return 0.6, "degraded"
	case "failing":
		return 0.2, "unhealthy"
	case "unknown":
		return 0.5, "unknown"
	}
	healthLevel := strings.TrimSpace(node.Health)
	if healthLevel == "" {
		healthLevel = "unknown"
	}
	return 0.5, healthLevel
}

func formatRFC3339OrEmpty(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339)
}

func (s *Service) handleGuardianEvents(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	partition := strings.TrimSpace(r.URL.Query().Get("partition"))
	intent := strings.TrimSpace(r.URL.Query().Get("intent"))
	window := parseWindow(r.URL.Query().Get("window"))
	limitStr := r.URL.Query().Get("limit")
	limit := parseLimit(limitStr, 200, 1000)

	cutoff := time.Now().UTC().Add(-window)

	if s.guardianAPIBaseURL() == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":    tenant,
			"partition": partition,
			"intent":    intent,
			"returned":  0,
			"events":    []any{},
		})
		return
	}

	// Collect partitions to query.
	partitions := []string{partition}
	if partition == "" {
		var err error
		partitions, err = s.fetchGuardianPartitions(r.Context())
		if err != nil || len(partitions) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{
				"tenant": tenant, "partition": partition, "intent": intent,
				"returned": 0, "events": []any{},
			})
			return
		}
	}

	type outEvent struct {
		Tenant    string `json:"tenant"`
		Partition string `json:"partition"`
		Intent    string `json:"intent,omitempty"`
		Asset     string `json:"asset,omitempty"`
		Kind      string `json:"kind"`
		Timestamp string `json:"timestamp"`
		Status    string `json:"status"`
		Message   string `json:"message,omitempty"`
		TaskID    string `json:"task_id,omitempty"`
		Revision  string `json:"revision,omitempty"`
	}

	// Fetch partition histories concurrently, bounded so a large fleet does not
	// turn one UI request into hundreds of serial Guardian round trips.
	perPartition := make([][]outEvent, len(partitions))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
loop:
	for i, p := range partitions {
		select {
		case sem <- struct{}{}:
		case <-r.Context().Done():
			break loop
		}
		wg.Add(1)
		go func(index int, part string) {
			defer wg.Done()
			defer func() { <-sem }()
			hist, err := s.fetchGuardianHistory(r.Context(), part)
			if err != nil || hist == nil {
				return
			}
			events := make([]outEvent, 0, len(hist.Events))
			for _, e := range hist.Events {
				if e.Timestamp.Before(cutoff) {
					continue
				}
				if intent != "" && e.Intent != "" && e.Intent != intent {
					continue
				}
				events = append(events, outEvent{
					Tenant:    tenant,
					Partition: part,
					Intent:    e.Intent,
					Asset:     e.Asset,
					Kind:      e.Kind,
					Timestamp: e.Timestamp.UTC().Format(time.RFC3339),
					Status:    e.Status,
					Message:   e.Message,
					TaskID:    e.TaskID,
					Revision:  e.DeploymentRevision,
				})
			}
			perPartition[index] = events
		}(i, p)
	}
	wg.Wait()

	var all []outEvent
	for _, events := range perPartition {
		all = append(all, events...)
	}

	// Sort newest first.
	sort.Slice(all, func(i, j int) bool { return all[i].Timestamp > all[j].Timestamp })
	if len(all) > limit {
		all = all[:limit]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":    tenant,
		"partition": partition,
		"intent":    intent,
		"returned":  len(all),
		"events":    all,
	})
}

func (s *Service) handleGuardianHealth(w http.ResponseWriter, r *http.Request) {
	partition := strings.TrimSpace(r.URL.Query().Get("partition"))
	intent := strings.TrimSpace(r.URL.Query().Get("intent"))
	windowStr := strings.TrimSpace(r.URL.Query().Get("window"))
	if windowStr == "" {
		windowStr = "1h"
	}
	window := parseWindow(windowStr)
	cutoff := time.Now().UTC().Add(-window)

	unknown := map[string]any{
		"partition": partition,
		"intent":    intent,
		"overall_health": map[string]any{
			"score":  0.5,
			"level":  "unknown",
			"reason": "no guardian url configured",
		},
		"recent_failures": 0,
		"recent_drifts":   0,
		"recommendation":  "",
		"window":          windowStr,
		"computed_at":     time.Now().UTC(),
	}

	if s.guardianAPIBaseURL() == "" {
		writeJSON(w, http.StatusOK, unknown)
		return
	}

	// Collect partitions to evaluate.
	partitions := []string{partition}
	if partition == "" {
		var err error
		partitions, err = s.fetchGuardianPartitions(r.Context())
		if err != nil || len(partitions) == 0 {
			unknown["overall_health"] = map[string]any{
				"score": 0.5, "level": "unknown",
				"reason": "could not list guardian partitions",
			}
			writeJSON(w, http.StatusOK, unknown)
			return
		}
	}

	var failures, drifts, successes int
	var latestEvent time.Time

	for _, p := range partitions {
		hist, err := s.fetchGuardianHistory(r.Context(), p)
		if err != nil || hist == nil {
			continue
		}
		for _, e := range hist.Events {
			if e.Timestamp.Before(cutoff) {
				continue
			}
			if intent != "" && e.Intent != "" && e.Intent != intent {
				continue
			}
			if e.Timestamp.After(latestEvent) {
				latestEvent = e.Timestamp
			}
			switch {
			case e.Status == "failed" || e.Status == "error" ||
				e.Details["status"] == "Failed" || e.Details["status"] == "Error":
				failures++
			case e.Details["status"] == "Blocked":
				drifts++
			case e.Status == "healthy":
				successes++
			}
		}
	}

	total := successes + failures
	if total == 0 && drifts == 0 {
		if intent == "" {
			summaries, err := s.fetchGuardianPartitionSummaries(r.Context())
			if err == nil {
				if live := guardianHealthFromPartitionSummaries(partition, summaries); live != nil {
					live["intent"] = intent
					live["window"] = windowStr
					live["computed_at"] = time.Now().UTC()
					writeJSON(w, http.StatusOK, live)
					return
				}
			}
		}

		// No signal in window.
		unknown["overall_health"] = map[string]any{
			"score":  0.5,
			"level":  "unknown",
			"reason": "no events in window",
		}
		unknown["window"] = windowStr
		writeJSON(w, http.StatusOK, unknown)
		return
	}

	var score float64
	if total > 0 {
		score = float64(successes) / float64(total)
	} else {
		score = 1.0 // only drifts, no hard failures
	}
	if drifts > 0 {
		score -= float64(drifts) * 0.05 // each drift degrades score slightly
		if score < 0 {
			score = 0
		}
	}

	var level, rec, reason string
	switch {
	case score >= 0.9 && drifts == 0:
		level, rec, reason = "healthy", "proceed", "all operations succeeded"
	case score >= 0.7 || drifts > 0:
		level, rec = "degraded", "hold"
		if failures > 0 {
			reason = fmt.Sprintf("%d failure(s), %d drift(s) in window", failures, drifts)
		} else {
			reason = fmt.Sprintf("%d drift(s) detected in window", drifts)
		}
	default:
		level, rec, reason = "unhealthy", "rollback",
			fmt.Sprintf("%d failure(s) in window", failures)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"partition": partition,
		"intent":    intent,
		"overall_health": map[string]any{
			"score":    score,
			"level":    level,
			"reason":   reason,
			"check_at": latestEvent.UTC(),
		},
		"recent_failures": failures,
		"recent_drifts":   drifts,
		"recommendation":  rec,
		"window":          windowStr,
		"computed_at":     time.Now().UTC(),
	})
}

func (s *Service) handleGuardianOverview(w http.ResponseWriter, r *http.Request) {
	guardianURL := s.guardianAPIBaseURL()
	if guardianURL == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "guardian url not configured",
		})
		return
	}

	resp, err := s.guardianGET(r.Context(), "/api/m2m/overview", "/api/overview")
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "guardian unreachable",
		})
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": "failed to read guardian response",
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(body)
}

func (s *Service) tenantFromRequest(r *http.Request) string {
	tenant := requestParam(r, "tenant")
	if tenant == "" && r != nil && s.tenantHeader != "" {
		tenant = strings.TrimSpace(r.Header.Get(s.tenantHeader))
	}
	if tenant == "" {
		tenant = s.defaultTenant
	}
	if tenant == "" {
		return "default"
	}
	return tenant
}

// partitionFromRequest returns the optional canonical partition filter used by
// the UI and Grafana. Both "partition" and "guardian_partition" are accepted.
func partitionFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if value := requestParam(r, "partition"); value != "" {
		return value
	}
	return requestParam(r, "guardian_partition")
}

func parseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	if unixSeconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		return time.Unix(unixSeconds, 0).UTC()
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func parseLimit(value string, fallback, max int) int {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	if parsed > max {
		return max
	}
	return parsed
}

func requestParam(r *http.Request, name string) string {
	if err := r.ParseForm(); err != nil {
		return strings.TrimSpace(r.URL.Query().Get(name))
	}
	return strings.TrimSpace(r.Form.Get(name))
}

func requestParams(r *http.Request, name string) []string {
	if err := r.ParseForm(); err != nil {
		return r.URL.Query()[name]
	}
	return r.Form[name]
}

func writeJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Service) handleRecentTraces(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	identity := identityFromRequest(r)
	service := strings.TrimSpace(r.URL.Query().Get("service"))
	from := parseTime(r.URL.Query().Get("from"))
	to := parseTime(r.URL.Query().Get("to"))
	limit := parseLimit(r.URL.Query().Get("limit"), 100, 500)
	cursor, err := decodeTraceCursor(r.URL.Query().Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if from.IsZero() {
		from = time.Now().UTC().Add(-1 * time.Hour)
	}
	if to.IsZero() {
		to = time.Now().UTC()
	}

	summaries, next, hasMore, err := s.recentTracePage(r.Context(), tenant, service, identity, from, to, limit, cursor)
	if err != nil {
		writeInternalError(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"returned":    len(summaries),
		"traces":      summaries,
		"has_more":    hasMore,
		"next_cursor": encodeTraceCursor(next),
		"page_size":   limit,
	})
}

func (s *Service) handleLogServices(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	partition := partitionFromRequest(r)
	include := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("include")))
	signals := []policy.Signal{policy.SignalLogs}
	if strings.Contains(include, "traces") {
		signals = append(signals, policy.SignalTraces)
	}
	scope := s.discoveryScopeKey(r.Context(), signals...)
	if strings.Contains(include, "aws") && s.aws != nil {
		// AWS visibility can depend on account/region bindings that are not
		// captured by partition names alone; keep those responses per-principal.
		scope += "|id:" + identityFromContext(r.Context()).PrincipalID()
	}
	cacheKey := strings.Join([]string{
		"log-services",
		tenant,
		partition,
		include,
		scope,
		discoveryBucket(time.Now()),
	}, "\x00")

	body, cacheStatus, err := s.getDiscoveryCache().getOrLoad(r.Context(), cacheKey, 3*time.Second, func(ctx context.Context) ([]byte, error) {
		return s.buildLogServices(ctx, tenant, partition, include)
	})
	if err != nil {
		w.Header().Set("X-Doctor-Cache", "error")
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":     tenant,
			"services":   []string{},
			"partitions": []string{},
			"identities": []logIdentityInfo{},
			"log_groups": []string{},
		})
		return
	}
	w.Header().Set("X-Doctor-Cache", cacheStatus)
	w.Header().Set("Cache-Control", "private, max-age=30")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body)
}

func (s *Service) buildLogServices(ctx context.Context, tenant, partition, include string) ([]byte, error) {
	from := time.Now().UTC().Add(-1 * time.Hour)
	to := time.Now().UTC()

	results, err := s.logEngine.QueryLogs(ctx, tenant, "", "", from, to, 2000)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		results = nil
	}

	seen := map[string]bool{}
	seenParts := map[string]bool{}
	seenIdentities := map[string]bool{}
	var components []string
	var partitions []string
	var identities []logIdentityInfo
	addIdentity := func(part, intent, asset, service string) {
		if part == "" && intent == "" && asset == "" {
			return
		}
		key := part + "\x00" + intent + "\x00" + asset
		if seenIdentities[key] {
			return
		}
		seenIdentities[key] = true
		identities = append(identities, logIdentityInfo{
			Partition: part,
			Intent:    intent,
			Asset:     asset,
			Service:   service,
		})
	}
	for _, rec := range results {
		attrs := mergeStringMaps(rec.ResourceAttributes, rec.Attributes)
		part, intent, asset := logIdentity(rec)
		if part != "" && !seenParts[part] {
			seenParts[part] = true
			partitions = append(partitions, part)
		}
		if partition != "" && part != partition {
			continue
		}
		comp := firstNonEmpty(rec.Service, attrs["guardian.component"], attrs["guardian_component"])
		if comp != "" && !seen[comp] {
			seen[comp] = true
			components = append(components, comp)
		}
		addIdentity(part, intent, asset, comp)
	}

	// Trace services may have no log records in the scan window. Include them
	// when the caller asks for a trace-oriented catalog so the traces page can
	// offer the same partition-scoped service filter as the logs page.
	if strings.Contains(include, "traces") {
		spans, spanErr := s.logEngine.QueryTraces(ctx, tenant, "", "", from, to, traceDiscoverySpanLimit)
		if spanErr != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if spanErr == nil {
			for _, span := range spans {
				part, intent, asset := traceIdentityLabels(span)
				if part != "" && !seenParts[part] {
					seenParts[part] = true
					partitions = append(partitions, part)
				}
				if partition != "" && part != partition {
					continue
				}
				if span.Service != "" && !seen[span.Service] {
					seen[span.Service] = true
					components = append(components, span.Service)
				}
				addIdentity(part, intent, asset, span.Service)
			}
		}
	}

	// Federated X-Ray services have no local log records, but should still be
	// selectable alongside native services and carry their AWS partition.
	for _, svc := range s.awsServiceInfos(ctx) {
		part, allowed := s.policyPartitionAllowed(ctx, svc.Account, svc.Region,
			awsPartition(svc.Region, svc.Account), policy.SignalLogs)
		if !allowed {
			continue
		}
		if part != "" && !seenParts[part] {
			seenParts[part] = true
			partitions = append(partitions, part)
		}
		if partition != "" && part != partition {
			continue
		}
		if svc.Name != "" && !seen[svc.Name] {
			seen[svc.Name] = true
			components = append(components, svc.Name)
		}
		addIdentity(part, "", "", svc.Name)
	}
	logGroupSet := map[string]struct{}{}
	if strings.Contains(include, "aws") && s.awsDiscoveryReady(ctx) {
		awsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for _, group := range proxy.AWSLogGroups(awsCtx, s.aws) {
			groupPartition := proxy.LogGroupPartition(group)
			if groupPartition == "" {
				continue
			}
			if partition != "" && groupPartition != partition {
				continue
			}
			if _, allowed := s.policyPartitionAllowed(ctx, "", "", groupPartition, policy.SignalLogs); !allowed {
				continue
			}
			logGroupSet[group] = struct{}{}
		}
	}
	if s.gcpDiscoveryReady() {
		gcpCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if names, err := s.gcp.ListLogNames(gcpCtx); err == nil {
			for _, name := range names {
				if name != "" {
					logGroupSet[name] = struct{}{}
				}
			}
		}
	}
	logGroups := sortedStrings(logGroupSet)
	sort.Strings(components)
	sort.Strings(partitions)
	sort.Strings(logGroups)
	sort.Slice(identities, func(i, j int) bool {
		left, right := identities[i], identities[j]
		if left.Partition != right.Partition {
			return left.Partition < right.Partition
		}
		if left.Intent != right.Intent {
			return left.Intent < right.Intent
		}
		if left.Asset != right.Asset {
			return left.Asset < right.Asset
		}
		return left.Service < right.Service
	})

	return json.Marshal(map[string]any{
		"tenant":     tenant,
		"services":   components,
		"partitions": partitions,
		"identities": identities,
		"log_groups": logGroups,
	})
}

type logIdentityInfo struct {
	Partition string `json:"partition,omitempty"`
	Intent    string `json:"intent,omitempty"`
	Asset     string `json:"asset,omitempty"`
	Service   string `json:"service,omitempty"`
}

type svcInfo struct {
	hasTraces           bool
	hasMetrics          bool
	hasLogs             bool
	hasRuntimeMetrics   bool
	hasAssetObservation bool
	fullName            string
	alias               string
	assetType           string
	identityKind        string
	partition           string
	partitions          map[string]struct{}
	intent              string
	asset               string
	cluster             string
	pusher              string
	truncated           bool
	lastSeen            time.Time
	traceIDs            map[string]struct{}
	traceErrorIDs       map[string]struct{}
	traceSpanCount      int
	traceErrorCount     int
	logErrorCount       int
	metricNames         map[string]struct{}
}

type discoveredService struct {
	// Name is the canonical service identity emitted by the query service.
	Name          string   `json:"name"`
	FullName      string   `json:"full_name,omitempty"`
	Alias         string   `json:"alias,omitempty"`
	Kind          string   `json:"kind"`
	AssetType     string   `json:"asset_type,omitempty"`
	IdentityKind  string   `json:"identity_kind,omitempty"`
	Runtime       bool     `json:"runtime"`
	Truncated     bool     `json:"truncated,omitempty"`
	HasMetrics    bool     `json:"has_metrics"`
	HasTraces     bool     `json:"has_traces"`
	HasLogs       bool     `json:"has_logs"`
	MetricNames   []string `json:"metric_names,omitempty"`
	Partition     string   `json:"partition,omitempty"`
	partitions    []string
	Intent        string   `json:"intent,omitempty"`
	Asset         string   `json:"asset,omitempty"`
	Cluster       string   `json:"cluster,omitempty"`
	Pusher        string   `json:"pusher,omitempty"`
	LastSeen      string   `json:"last_seen"`
	TraceCount    int      `json:"trace_count"`
	LogCount      int      `json:"log_count"`
	ErrorRate     float64  `json:"error_rate"`
	SuggestedDash []string `json:"suggested_dashboards"`
}

// filterVisibleServices scopes the APM service catalog to the caller's
// partitions. Metrics remain globally readable through the metrics APIs; this
// prevents the catalog from exposing service identities from other
// partitions.
func (s *Service) filterVisibleServices(ctx context.Context, services []discoveredService) []discoveredService {
	if s.policyGate == nil || !s.policyGate.Enforced() {
		return services
	}
	id := identityFromContext(ctx)
	kept := make([]discoveredService, 0, len(services))
	for _, svc := range services {
		visible := false
		if len(svc.partitions) > 0 {
			// A shared service can report from several partitions. Keep it when
			// any of them is visible instead of hiding it based on whichever
			// record happened to be merged last.
			for _, partition := range svc.partitions {
				if s.policyGate.CanSeePartition(id, partition) {
					visible = true
					break
				}
			}
		} else {
			visible = s.policyGate.CanSeePartition(id, svc.Partition)
		}
		if visible {
			kept = append(kept, svc)
		}
	}
	return kept
}

type serviceSuggestion struct {
	Label       string `json:"label"`
	Query       string `json:"query"`
	Description string `json:"description"`
	Type        string `json:"type"` // "rate", "latency", "errors", "saturation"
	Window      string `json:"window"`
}

func mergeServiceIdentity(info *svcInfo, primary, secondary map[string]string, partition, intent, asset string) {
	if info == nil {
		return
	}
	if partition == "" && intent == "" && asset == "" {
		// Series-index metadata for older stores may carry identity only in the
		// projected label map. Fill the typed fields from there before merging.
		partition, intent, asset = identityFromAttributes(primary)
		if partition == "" && intent == "" && asset == "" {
			partition, intent, asset = identityFromAttributes(secondary)
		}
	}
	if partition != "" {
		if info.partitions == nil {
			info.partitions = make(map[string]struct{})
		}
		info.partitions[partition] = struct{}{}
		// Keep the representative partition deterministic. Discovery scans run
		// concurrently, so last-write-wins made the exposed partition (and the
		// visibility decision) depend on scan order.
		if info.partition == "" || partition < info.partition {
			info.partition = partition
		}
	}
	if intent != "" {
		info.intent = intent
	}
	if asset != "" {
		info.asset = asset
	}
	attr := func(key string) string {
		if value := strings.TrimSpace(primary[key]); value != "" {
			return value
		}
		return strings.TrimSpace(secondary[key])
	}
	if fullName := firstNonEmpty(attr(attrGuardianFullName), attr(labelServiceFull)); fullName != "" {
		info.fullName = fullName
	} else if info.partition != "" && info.intent != "" && info.asset != "" {
		info.fullName = info.partition + "." + info.intent + "." + info.asset
	}
	if alias := firstNonEmpty(attr(attrServiceAlias), attr(labelServiceAlias)); alias != "" {
		info.alias = alias
	}
	if assetType := firstNonEmpty(attr("guardian.asset.type"), attr("guardian_asset_type")); assetType != "" {
		info.assetType = assetType
	}
	if identityKind := firstNonEmpty(attr("guardian.identity.kind"), attr("guardian_identity_kind")); identityKind != "" {
		info.identityKind = identityKind
	}
	if cluster := firstNonEmpty(attr("guardian.cluster"), attr("k8s.cluster.name")); cluster != "" {
		info.cluster = cluster
	}
	if pusher := attr("guardian.pusher"); pusher != "" {
		info.pusher = pusher
	}
	if truncated := attr("guardian.service.truncated"); truncated != "" {
		info.truncated = strings.EqualFold(truncated, "true")
	}
}

func (s *Service) handleServiceDiscovery(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	window := parseWindow(r.URL.Query().Get("window"))
	if window == 0 {
		window = time.Hour
	}
	window = capServiceDiscoveryWindow(window)
	includeAssets := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_assets")), "true")
	scope := s.discoveryScopeKey(r.Context(), policy.SignalLogs, policy.SignalTraces)
	if s.aws != nil {
		// Federated AWS service visibility can depend on account/region
		// bindings beyond the partition set, so keep it per-principal.
		scope += "|id:" + identityFromContext(r.Context()).PrincipalID()
	}
	cacheKey := strings.Join([]string{
		"service-discovery",
		tenant,
		window.String(),
		fmt.Sprintf("%t", includeAssets),
		scope,
		discoveryBucket(time.Now()),
	}, "\x00")

	body, cacheStatus, err := s.getDiscoveryCache().getOrLoad(r.Context(), cacheKey, 15*time.Second, func(ctx context.Context) ([]byte, error) {
		recorder := &bufferedResponse{}
		s.serveServiceDiscovery(recorder, r.Clone(ctx))
		if recorder.status != 0 && recorder.status != http.StatusOK {
			return nil, fmt.Errorf("service discovery returned status %d", recorder.status)
		}
		return recorder.body.Bytes(), nil
	})
	if err != nil {
		w.Header().Set("X-Doctor-Cache", "error")
		writeJSON(w, http.StatusOK, map[string]any{
			"tenant":         tenant,
			"window":         window.String(),
			"services":       []any{},
			"total_services": 0,
			"include_assets": includeAssets,
			"discovered_at":  time.Now().UTC(),
		})
		return
	}
	w.Header().Set("X-Doctor-Cache", cacheStatus)
	w.Header().Set("Cache-Control", "private, max-age=30")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(body)
}

// maxDiscoveryRecordsPerPartition bounds one partition's slice of a service
// discovery scan. Discovery fans out over the partition catalog so this budget
// is not consumed by a noisy neighbour.
const maxDiscoveryRecordsPerPartition = 1000

const (
	// maxServiceDiscoveryWindow bounds the APM catalog scan. A wider range turns
	// the per-signal storage query into a multi-second scan and makes the
	// catalog depend on which scans finish before the deadline.
	maxServiceDiscoveryWindow = 5 * time.Minute
	// discoveryScanConcurrency bounds how many partition/signal scans run at
	// once. Discovery used to scan every partition sequentially, which made the
	// page take longer than the cache deadline and return a different partial
	// list on each refresh.
	discoveryScanConcurrency = 12
	// discoveryScanTimeout caps one partition/signal scan. A slow or down
	// backend is skipped instead of consuming the whole discovery budget.
	discoveryScanTimeout = 3 * time.Second
	// discoveryGlobalScanTimeout gives an unpinned scan (the common admin path)
	// enough time to read the recent window in one storage call.
	discoveryGlobalScanTimeout = 10 * time.Second
)

func capServiceDiscoveryWindow(window time.Duration) time.Duration {
	if window <= 0 || window > maxServiceDiscoveryWindow {
		return maxServiceDiscoveryWindow
	}
	return window
}

type discoveryScanJob struct {
	partition string
	run       func(context.Context, string) bool
}

// runDiscoveryScans executes partition/signal scans with bounded concurrency.
// It returns false when the caller context expired or a scan failed/timed out,
// so callers can distinguish a complete catalog from a partial one.
func runDiscoveryScans(ctx context.Context, jobs []discoveryScanJob) bool {
	if len(jobs) == 0 {
		return true
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		complete = true
	)
	sem := make(chan struct{}, discoveryScanConcurrency)
	for _, job := range jobs {
		job := job
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				mu.Lock()
				complete = false
				mu.Unlock()
				return
			}
			defer func() { <-sem }()
			timeout := discoveryScanTimeout
			if job.partition == "" {
				timeout = discoveryGlobalScanTimeout
			}
			scanCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if !job.run(scanCtx, job.partition) {
				mu.Lock()
				complete = false
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return complete
}

// discoveryScanPartitions returns the partitions to scan individually for a
// signal. A nil result means the caller should fall back to a single unpinned
// scan (no policy catalog is available).
func (s *Service) discoveryScanPartitions(ctx context.Context, signal policy.Signal) []string {
	if s.policyGate == nil {
		return nil
	}
	p := s.policyGate.CurrentPolicy()
	if p == nil {
		return nil
	}
	known := p.KnownPartitions()
	if len(known) == 0 {
		return nil
	}
	// Callers with global read access do not need a per-partition fan-out: one
	// unpinned scan returns the same catalog with a small number of storage
	// calls. This is the common operator/admin path.
	if s.policyGate.IsAdmin(identityFromContext(ctx)) {
		return nil
	}
	// Logs and traces are filtered by the caller's visibility, so only scan
	// what the caller may read. Metrics stay globally readable, so scan the
	// whole catalog to keep discovery fair for restricted users.
	if signal != policy.SignalMetrics && s.policyGate.Enforced() {
		visible, restricted := s.policyGate.ReadPartitions(identityFromContext(ctx), signal)
		if restricted {
			return intersectPartitions(known, visible)
		}
		return nil
	}
	return known
}

func intersectPartitions(catalog, visible []string) []string {
	if len(visible) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(visible))
	for _, name := range visible {
		allowed[name] = struct{}{}
	}
	out := make([]string, 0, len(catalog))
	seen := make(map[string]struct{}, len(catalog))
	for _, name := range catalog {
		if _, ok := allowed[name]; !ok {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func (s *Service) serveServiceDiscovery(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	window := parseWindow(r.URL.Query().Get("window"))
	if window == 0 {
		window = time.Hour
	}
	window = capServiceDiscoveryWindow(window)
	cutoff := time.Now().UTC().Add(-window)

	svcMap := make(map[string]*svcInfo)
	getInfo := func(name string) *svcInfo {
		info, ok := svcMap[name]
		if !ok {
			info = newSvcInfo()
			svcMap[name] = info
		}
		return info
	}

	ctx := r.Context()
	now := time.Now().UTC()
	logCountBySvc := make(map[string]int)
	errorCountBySvc := make(map[string]int)
	totalLogs := 0

	if source, ok := s.logEngine.(serviceDiscoverySource); ok {
		if snapshot, err := source.QueryServiceDiscovery(ctx, tenant, cutoff, now); err == nil {
			for _, record := range snapshot.Services {
				info := getInfo(record.Service)
				for _, signal := range record.Signals {
					switch strings.ToLower(strings.TrimSpace(signal)) {
					case "logs":
						info.hasLogs = true
					case "metrics":
						info.hasMetrics = true
					case "traces":
						info.hasTraces = true
					}
				}
				for _, partition := range record.Partitions {
					if partition == "" {
						continue
					}
					if info.partitions == nil {
						info.partitions = make(map[string]struct{})
					}
					info.partitions[partition] = struct{}{}
					if info.partition == "" || partition < info.partition {
						info.partition = partition
					}
				}
				if record.AssetType != "" {
					info.assetType = record.AssetType
				}
				if record.IdentityKind != "" {
					info.identityKind = record.IdentityKind
				}
				if record.TraceCount > info.traceSpanCount {
					info.traceSpanCount = record.TraceCount
				}
				info.traceErrorCount = record.TraceErrorCount
				if record.LogCount > 0 {
					logCountBySvc[record.Service] = record.LogCount
					errorCountBySvc[record.Service] = record.ErrorCount
					totalLogs += record.LogCount
				}
				if record.LastSeen.After(info.lastSeen) {
					info.lastSeen = record.LastSeen
				}
			}
			s.addAWSServiceInfos(ctx, getInfo)
			s.writeServiceDiscoveryResponse(w, r, tenant, window, svcMap, logCountBySvc, errorCountBySvc, totalLogs, snapshot.Partial)
			return
		}
	}

	var mergeMu sync.Mutex

	scanTraces := func(scanCtx context.Context, _ string) bool {
		if discovery, ok := s.logEngine.(traceDiscoverySource); ok {
			names, err := discovery.QueryTraceDiscovery(scanCtx, tenant, "services", "", cutoff, now)
			if err == nil {
				mergeMu.Lock()
				for _, name := range names {
					if name == "" {
						continue
					}
					getInfo(name).hasTraces = true
				}
				mergeMu.Unlock()
				return true
			}
		}
		traces, err := s.logEngine.QueryTraces(scanCtx, tenant, "", "", cutoff, now, maxDiscoveryScannedRecords/2)
		if err != nil {
			return false
		}
		mergeMu.Lock()
		defer mergeMu.Unlock()
		for _, t := range traces {
			if t.Service == "" {
				continue
			}
			info := getInfo(t.Service)
			info.hasTraces = true
			info.traceSpanCount++
			if t.TraceID != "" {
				info.traceIDs[t.TraceID] = struct{}{}
				if traceStatusIsError(t.StatusCode) {
					info.traceErrorIDs[t.TraceID] = struct{}{}
				}
			} else if traceStatusIsError(t.StatusCode) {
				info.traceErrorCount++
			}
			partition, intent, asset := traceIdentityLabels(t)
			mergeServiceIdentity(info, t.ResourceAttributes, t.Attributes, partition, intent, asset)
			if t.EndTime.After(info.lastSeen) {
				info.lastSeen = t.EndTime
			}
		}
		return true
	}

	scanLogs := func(scanCtx context.Context, _ string) bool {
		logs, err := s.logEngine.QueryLogs(scanCtx, tenant, "", "", cutoff, now, 2000)
		if err != nil {
			return false
		}
		mergeMu.Lock()
		defer mergeMu.Unlock()
		for _, l := range logs {
			if l.Service == "" {
				continue
			}
			info := getInfo(l.Service)
			info.hasLogs = true
			partition, intent, asset := logIdentity(l)
			mergeServiceIdentity(info, l.ResourceAttributes, l.Attributes, partition, intent, asset)
			logCountBySvc[l.Service]++
			totalLogs++
			if l.SeverityText == "ERROR" || l.SeverityText == "FATAL" || l.SeverityNumber >= 17 {
				errorCountBySvc[l.Service]++
				info.logErrorCount++
			}
			if l.Timestamp.After(info.lastSeen) {
				info.lastSeen = l.Timestamp
			}
		}
		return true
	}

	end := time.Now().UTC()
	start := end.Add(-window)
	scanMetrics := func(scanCtx context.Context, _ string) bool {
		limit := maxDiscoveryScannedRecords
		scanned := 0
		err := s.logEngine.StreamMetricSeries(scanCtx, tenant, segment.MetricQuery{}, start, end, func(meta segment.MetricSeriesMeta) error {
			if scanned >= limit {
				return errDiscoveryScanLimit
			}
			scanned++
			if meta.Service == "" {
				return nil
			}
			mergeMu.Lock()
			info := getInfo(meta.Service)
			info.hasMetrics = true
			mergeServiceIdentity(info, meta.Labels, nil, meta.Partition, meta.Intent, meta.Asset)
			if meta.MetricName == assetObservationMetric {
				info.hasAssetObservation = true
				// Asset observation describes the target, so its point-level alias
				// and type win over the producer's resource metadata.
				info.alias = firstNonEmpty(meta.Labels["service.alias"], meta.Labels["service_alias"])
				info.identityKind = "managed"
				// Asset observation describes the target, so its point-level type
				// wins over the producer's resource type.
				if assetType := firstNonEmpty(
					meta.Labels["guardian_asset_type"],
					meta.Labels["guardian.asset.type"],
					info.assetType,
				); assetType != "" {
					info.assetType = assetType
				}
				if info.partition != "" && info.intent != "" && info.asset != "" {
					info.fullName = info.partition + "." + info.intent + "." + info.asset
				}
			} else {
				info.hasRuntimeMetrics = true
			}
			if meta.MetricName != "" {
				info.metricNames[meta.MetricName] = struct{}{}
			}
			if meta.MaxTime.After(info.lastSeen) {
				info.lastSeen = meta.MaxTime
			}
			mergeMu.Unlock()
			return nil
		})
		return err == nil || errors.Is(err, errDiscoveryScanLimit)
	}

	jobs := []discoveryScanJob{
		{run: scanTraces},
		{run: scanLogs},
		{run: scanMetrics},
	}
	partial := !runDiscoveryScans(ctx, jobs)

	s.addAWSServiceInfos(ctx, getInfo)
	s.writeServiceDiscoveryResponse(w, r, tenant, window, svcMap, logCountBySvc, errorCountBySvc, totalLogs, partial)
}

func (s *Service) addAWSServiceInfos(ctx context.Context, getInfo func(string) *svcInfo) {
	// Federated X-Ray services are trace-only signals; add them (with their AWS
	// partition) so AWS workloads show up next to native services.
	for _, svc := range s.awsServiceInfos(ctx) {
		if svc.Name == "" {
			continue
		}
		info := getInfo(svc.Name)
		info.hasTraces = true
		partition := awsPartition(svc.Region, svc.Account)
		if s.policyGate != nil {
			partition = s.policyGate.CanonicalPartition(svc.Account, svc.Region, partition)
		}
		if partition != "" {
			info.partition = partition
		}
	}
}

func (s *Service) writeServiceDiscoveryResponse(
	w http.ResponseWriter,
	r *http.Request,
	tenant string,
	window time.Duration,
	svcMap map[string]*svcInfo,
	logCountBySvc map[string]int,
	errorCountBySvc map[string]int,
	totalLogs int,
	partial bool,
) {
	includeAssets := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_assets")), "true")
	services := make([]discoveredService, 0, len(svcMap))
	for name, info := range svcMap {
		metricNames := make([]string, 0, len(info.metricNames))
		for mn := range info.metricNames {
			metricNames = append(metricNames, mn)
		}
		sort.Strings(metricNames)

		kind := classifyServiceKind(info)
		if kind == serviceKindAsset && !includeAssets {
			continue
		}
		suggested := []string{}
		if info.hasTraces || info.hasLogs || info.hasMetrics {
			suggested = append(suggested, "red")
		}
		if info.hasMetrics {
			suggested = append(suggested, "use")
		}

		traceCount := len(info.traceIDs)
		if traceCount == 0 {
			traceCount = info.traceSpanCount
		}
		errorRate := 0.0
		if totalLogs > 0 && logCountBySvc[name] > 0 {
			errorRate = float64(errorCountBySvc[name]) / float64(logCountBySvc[name])
		} else if traceCount > 0 {
			errorTraces := len(info.traceErrorIDs) + info.traceErrorCount
			errorRate = float64(errorTraces) / float64(traceCount)
			if errorRate > 1 {
				errorRate = 1
			}
		}

		fullName := info.fullName
		if fullName == "" {
			fullName = name
		}
		partition := info.partition
		if s.policyGate != nil && partition != "" {
			partition = s.policyGate.CanonicalPartition("", "", partition)
		}
		partitions := make([]string, 0, len(info.partitions))
		for seen := range info.partitions {
			partitions = append(partitions, seen)
		}
		sort.Strings(partitions)
		services = append(services, discoveredService{
			Name:          name,
			FullName:      fullName,
			Alias:         info.alias,
			Kind:          kind,
			AssetType:     info.assetType,
			IdentityKind:  info.identityKind,
			Runtime:       kind == serviceKindRuntime,
			Truncated:     info.truncated,
			HasMetrics:    info.hasMetrics,
			HasTraces:     info.hasTraces,
			HasLogs:       info.hasLogs,
			MetricNames:   metricNames,
			Partition:     partition,
			partitions:    partitions,
			Intent:        info.intent,
			Asset:         info.asset,
			Cluster:       info.cluster,
			Pusher:        info.pusher,
			LastSeen:      formatRFC3339OrEmpty(info.lastSeen),
			TraceCount:    traceCount,
			LogCount:      logCountBySvc[name],
			ErrorRate:     errorRate,
			SuggestedDash: suggested,
		})
	}
	services = s.filterVisibleServices(r.Context(), services)

	sort.Slice(services, func(i, j int) bool {
		return services[i].Name < services[j].Name
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":         tenant,
		"window":         window.String(),
		"services":       services,
		"total_services": len(services),
		"include_assets": includeAssets,
		"partial":        partial,
		"discovered_at":  time.Now().UTC(),
	})
}

const (
	serviceKindRuntime     = "runtime"
	serviceKindAsset       = "asset"
	assetObservationMetric = "guardian_asset_observation_current"
)

func newSvcInfo() *svcInfo {
	return &svcInfo{
		metricNames:   make(map[string]struct{}),
		traceIDs:      make(map[string]struct{}),
		traceErrorIDs: make(map[string]struct{}),
		partitions:    make(map[string]struct{}),
	}
}

func classifyServiceKind(info *svcInfo) string {
	if info == nil {
		return serviceKindAsset
	}
	switch info.assetType {
	case "Compute", "LoadBalancer":
		return serviceKindRuntime
	case "":
		// No asset type (older producers or external services). Presence of
		// runtime signals is a safe fallback; an observation-only series is an
		// asset by default.
		if info.hasTraces || info.hasLogs || info.hasRuntimeMetrics {
			return serviceKindRuntime
		}
		return serviceKindAsset
	default:
		if info.hasTraces || info.hasLogs || info.hasRuntimeMetrics {
			return serviceKindRuntime
		}
		return serviceKindAsset
	}
}

func traceStatusIsError(status string) bool {
	status = strings.ToUpper(strings.TrimSpace(status))
	return strings.Contains(status, "ERROR")
}

func (s *Service) handleServiceSuggest(w http.ResponseWriter, r *http.Request) {
	tenant := s.tenantFromRequest(r)
	serviceName := strings.TrimSpace(r.URL.Query().Get("service"))
	window := r.URL.Query().Get("window")
	if window == "" {
		window = "5m"
	}

	if serviceName == "" {
		http.Error(w, "service query param is required", http.StatusBadRequest)
		return
	}

	serviceRegex := regexp.QuoteMeta(serviceName)
	suggestions := []serviceSuggestion{
		{
			Label:       "Request Rate",
			Query:       fmt.Sprintf(`sum(rate(http_requests_total{service=~"%s"}[%s]))`, serviceRegex, window),
			Description: "Total requests per second",
			Type:        "rate",
			Window:      window,
		},
		{
			Label:       "Error Rate",
			Query:       fmt.Sprintf(`sum(rate(http_requests_total{service=~"%s",status_code=~"5.."}[%s]))`, serviceRegex, window),
			Description: "5xx errors per second",
			Type:        "errors",
			Window:      window,
		},
		{
			Label:       "Error Ratio",
			Query:       fmt.Sprintf(`sum(rate(http_requests_total{service=~"%s",status_code=~"5.."}[%s])) / sum(rate(http_requests_total{service=~"%s"}[%s]))`, serviceRegex, window, serviceRegex, window),
			Description: "Ratio of 5xx errors to total requests",
			Type:        "errors",
			Window:      window,
		},
		{
			Label:       "Latency p50",
			Query:       fmt.Sprintf(`histogram_quantile(0.50, sum by (le) (rate(http_request_duration_seconds_bucket{service=~"%s"}[%s])))`, serviceRegex, window),
			Description: "Median request duration",
			Type:        "latency",
			Window:      window,
		},
		{
			Label:       "Latency p95",
			Query:       fmt.Sprintf(`histogram_quantile(0.95, sum by (le) (rate(http_request_duration_seconds_bucket{service=~"%s"}[%s])))`, serviceRegex, window),
			Description: "95th percentile request duration",
			Type:        "latency",
			Window:      window,
		},
		{
			Label:       "Latency p99",
			Query:       fmt.Sprintf(`histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{service=~"%s"}[%s])))`, serviceRegex, window),
			Description: "99th percentile request duration",
			Type:        "latency",
			Window:      window,
		},
		{
			Label:       "Log Volume",
			Query:       fmt.Sprintf(`sum(rate(log_records_total{service=~"%s"}[%s]))`, serviceRegex, window),
			Description: "Log records per second",
			Type:        "saturation",
			Window:      window,
		},
		{
			Label:       "Error Logs",
			Query:       fmt.Sprintf(`sum(rate(log_records_total{service=~"%s",severity=~"ERROR|FATAL"}[%s]))`, serviceRegex, window),
			Description: "Error/fatal log rate",
			Type:        "errors",
			Window:      window,
		},
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":       tenant,
		"service":      serviceName,
		"window":       window,
		"suggestions":  suggestions,
		"generated_at": time.Now().UTC(),
	})
}
