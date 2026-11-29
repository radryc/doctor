package query

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/auditlog"
	"github.com/radryc/prefetcher"
)

const (
	prefetchStoreBackendLogEngine  = "logengine"
	prefetchStoreBackendClickHouse = "clickhouse"
	defaultPrefetchQueryLimit      = 1000
)

// PrefetchOutcomesDDL defines the optional sibling ClickHouse table used for
// high-churn prefetch outcome feedback without mutating audit.events.
const PrefetchOutcomesDDL = `CREATE TABLE IF NOT EXISTS %s.prefetch_outcomes
(
    timestamp        DateTime64(3, 'UTC'),
    day              Date DEFAULT toDate(timestamp),
    tenant           LowCardinality(String),
    scope_hash       String,
    brain            LowCardinality(String),
    template_hash    String,
    endpoint         LowCardinality(String),
    window_sec       UInt32,
    step_sec         UInt32,
    predicted_score  Float32,
    outcome          LowCardinality(String),
    exec_duration_ms UInt32,
    saved_ms         UInt32,
    trigger_reason   String
) ENGINE = MergeTree
PARTITION BY toYYYYMM(day)
ORDER BY (day, tenant, brain, template_hash, timestamp)
TTL day + INTERVAL 30 DAY`

type TemplateBucketStat = prefetcher.BucketStat
type TemplateTransition = prefetcher.Transition
type TemplateSummary = prefetcher.TemplateSummary
type PrefetchOutcome = prefetcher.Outcome
type PrefetchOutcomeStat = prefetcher.OutcomeStat
type PrefetchStore = prefetcher.Store

// NewPrefetchStoreFromEnv returns the configured PrefetchStore adapter based on
// PREFETCH_STORE (auto|logengine|clickhouse). When auto, ClickHouse is chosen if
// DOCTOR_AUDIT_CH_URL is configured; otherwise LogEngine is used.
func NewPrefetchStoreFromEnv(logEngine LogEngineBackend) PrefetchStore {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("PREFETCH_STORE")))
	chReader := NewClickHouseAuditReaderFromEnv()

	switch mode {
	case prefetchStoreBackendClickHouse:
		if chReader != nil {
			return NewClickHousePrefetchStore(chReader.endpoint, chReader.database, chReader.user, chReader.password)
		}
		return NewClickHousePrefetchStore(strings.TrimSpace(os.Getenv("DOCTOR_AUDIT_CH_URL")), os.Getenv("DOCTOR_AUDIT_CH_DATABASE"), os.Getenv("DOCTOR_AUDIT_CH_USER"), os.Getenv("DOCTOR_AUDIT_CH_PASSWORD"))
	case prefetchStoreBackendLogEngine:
		return NewLogEnginePrefetchStore(logEngine)
	default:
		if chReader != nil {
			return NewClickHousePrefetchStore(chReader.endpoint, chReader.database, chReader.user, chReader.password)
		}
		return NewLogEnginePrefetchStore(logEngine)
	}
}

// LogEnginePrefetchStore implements PrefetchStore over MonoFS LogEngine using
// QueryDuckDBSQL for reads and structured JSON log emission for outcomes.
type LogEnginePrefetchStore struct {
	backend LogEngineBackend
	emitLog func(map[string]any) error
}

var _ PrefetchStore = (*LogEnginePrefetchStore)(nil)

// NewLogEnginePrefetchStore builds a LogEngine-backed PrefetchStore.
func NewLogEnginePrefetchStore(backend LogEngineBackend) *LogEnginePrefetchStore {
	return &LogEnginePrefetchStore{
		backend: backend,
		emitLog: auditlog.Write,
	}
}

func (s *LogEnginePrefetchStore) BackendName() string {
	return prefetchStoreBackendLogEngine
}

func (s *LogEnginePrefetchStore) QueryHistoryAggregates(ctx context.Context, tenant, scopeHash string, from, to time.Time) ([]TemplateBucketStat, error) {
	if s == nil || s.backend == nil {
		return nil, fmt.Errorf("logengine prefetch store: backend is not configured")
	}
	scopeFilter := ""
	if scopeHash != "" {
		scopeFilter = " AND json_extract_string(detail_json, '$.scope_hash') = " + sqlString(scopeHash)
	}
	query := "SELECT " +
		"json_extract_string(detail_json, '$.template_hash') AS template_hash, " +
		"any_value(json_extract_string(detail_json, '$.query_template')) AS query_template, " +
		"json_extract_string(detail_json, '$.endpoint') AS endpoint, " +
		"CAST(json_extract_string(detail_json, '$.window_sec') AS BIGINT) AS window_sec, " +
		"CAST(json_extract_string(detail_json, '$.step_sec') AS BIGINT) AS step_sec, " +
		"dayofweek(timestamp) AS dow, " +
		"hour(timestamp) AS hod, " +
		"count() AS hits, " +
		"avg(CAST(json_extract_string(detail_json, '$.duration_ms') AS DOUBLE)) AS avg_duration_ms, " +
		"max(timestamp) AS last_seen " +
		"FROM logs WHERE service = 'doctor-query' AND tenant = " + sqlString(tenant) +
		" AND json_extract_string(detail_json, '$.template_hash') IS NOT NULL" +
		scopeFilter +
		" GROUP BY template_hash, endpoint, window_sec, step_sec, dow, hod"

	resp, err := s.backend.QueryDuckDBSQL(ctx, tenant, "logs", query, from, to, defaultPrefetchQueryLimit, nil, false)
	if err != nil {
		return nil, err
	}
	var out []TemplateBucketStat
	for _, node := range resp.Nodes {
		if node.Error != "" || node.Result == nil {
			continue
		}
		for _, row := range node.Result.Rows {
			m := rowToMap(node.Result.Columns, row)
			stat := TemplateBucketStat{
				TemplateHash:  asString(m["template_hash"]),
				QueryTemplate: asString(m["query_template"]),
				Endpoint:      asString(m["endpoint"]),
				WindowSec:     asInt64(m["window_sec"]),
				StepSec:       asInt64(m["step_sec"]),
				DayOfWeek:     int(asInt64(m["dow"])),
				HourOfDay:     int(asInt64(m["hod"])),
				Hits:          asInt64(m["hits"]),
				AvgDurationMs: asFloat64(m["avg_duration_ms"]),
				LastSeen:      asTime(m["last_seen"]),
			}
			if stat.TemplateHash != "" {
				out = append(out, stat)
			}
		}
	}
	return out, nil
}

func (s *LogEnginePrefetchStore) QuerySessionTransitions(ctx context.Context, tenant, scopeHash string, from, to time.Time, maxGap time.Duration) ([]TemplateTransition, error) {
	if s == nil || s.backend == nil {
		return nil, fmt.Errorf("logengine prefetch store: backend is not configured")
	}
	if maxGap <= 0 {
		maxGap = 60 * time.Second
	}
	scopeFilter := ""
	if scopeHash != "" {
		scopeFilter = " AND json_extract_string(detail_json, '$.scope_hash') = " + sqlString(scopeHash)
	}
	query := fmt.Sprintf(
		"WITH ordered AS ("+
			"SELECT actor_subject, timestamp, "+
			"json_extract_string(detail_json, '$.template_hash') AS th, "+
			"json_extract_string(detail_json, '$.query_template') AS qt, "+
			"json_extract_string(detail_json, '$.endpoint') AS ep, "+
			"CAST(json_extract_string(detail_json, '$.window_sec') AS BIGINT) AS ws, "+
			"CAST(json_extract_string(detail_json, '$.step_sec') AS BIGINT) AS ss, "+
			"lag(json_extract_string(detail_json, '$.template_hash')) OVER (PARTITION BY actor_subject ORDER BY timestamp) AS prev_th, "+
			"lag(timestamp) OVER (PARTITION BY actor_subject ORDER BY timestamp) AS prev_ts "+
			"FROM logs WHERE service = 'doctor-query' AND tenant = %s AND json_extract_string(detail_json, '$.template_hash') IS NOT NULL%s"+
			") SELECT prev_th AS from_template_hash, th AS to_template_hash, any_value(qt) AS to_query_template, ep AS to_endpoint, ws AS to_window_sec, ss AS to_step_sec, count() AS cnt "+
			"FROM ordered WHERE prev_th IS NOT NULL AND prev_th != th AND epoch(timestamp) - epoch(prev_ts) <= %d "+
			"GROUP BY from_template_hash, to_template_hash, to_endpoint, to_window_sec, to_step_sec ORDER BY cnt DESC",
		sqlString(tenant), scopeFilter, int64(maxGap.Seconds()),
	)

	resp, err := s.backend.QueryDuckDBSQL(ctx, tenant, "logs", query, from, to, defaultPrefetchQueryLimit, nil, false)
	if err != nil {
		return nil, err
	}
	var out []TemplateTransition
	for _, node := range resp.Nodes {
		if node.Error != "" || node.Result == nil {
			continue
		}
		for _, row := range node.Result.Rows {
			m := rowToMap(node.Result.Columns, row)
			tr := TemplateTransition{
				FromTemplateHash: asString(m["from_template_hash"]),
				ToTemplateHash:   asString(m["to_template_hash"]),
				ToQueryTemplate:  asString(m["to_query_template"]),
				ToEndpoint:       asString(m["to_endpoint"]),
				ToWindowSec:      asInt64(m["to_window_sec"]),
				ToStepSec:        asInt64(m["to_step_sec"]),
				Count:            asInt64(m["cnt"]),
			}
			if tr.FromTemplateHash != "" && tr.ToTemplateHash != "" {
				out = append(out, tr)
			}
		}
	}
	return out, nil
}

func (s *LogEnginePrefetchStore) ListTopTemplates(ctx context.Context, tenant, scopeHash string, since time.Time, limit int) ([]TemplateSummary, error) {
	if s == nil || s.backend == nil {
		return nil, fmt.Errorf("logengine prefetch store: backend is not configured")
	}
	if limit <= 0 {
		limit = 40
	}
	scopeFilter := ""
	if scopeHash != "" {
		scopeFilter = " AND json_extract_string(detail_json, '$.scope_hash') = " + sqlString(scopeHash)
	}
	query := fmt.Sprintf(
		"SELECT json_extract_string(detail_json, '$.template_hash') AS template_hash, "+
			"any_value(json_extract_string(detail_json, '$.query_template')) AS query_template, "+
			"json_extract_string(detail_json, '$.endpoint') AS endpoint, "+
			"CAST(json_extract_string(detail_json, '$.window_sec') AS BIGINT) AS window_sec, "+
			"CAST(json_extract_string(detail_json, '$.step_sec') AS BIGINT) AS step_sec, "+
			"count() AS hits, "+
			"avg(CAST(json_extract_string(detail_json, '$.duration_ms') AS DOUBLE)) AS avg_duration_ms "+
			"FROM logs WHERE service = 'doctor-query' AND tenant = %s AND json_extract_string(detail_json, '$.template_hash') IS NOT NULL%s "+
			"GROUP BY template_hash, endpoint, window_sec, step_sec ORDER BY hits DESC LIMIT %d",
		sqlString(tenant), scopeFilter, limit,
	)

	resp, err := s.backend.QueryDuckDBSQL(ctx, tenant, "logs", query, since, time.Now().UTC(), limit, nil, false)
	if err != nil {
		return nil, err
	}
	var out []TemplateSummary
	for _, node := range resp.Nodes {
		if node.Error != "" || node.Result == nil {
			continue
		}
		for _, row := range node.Result.Rows {
			m := rowToMap(node.Result.Columns, row)
			ts := TemplateSummary{
				TemplateHash:  asString(m["template_hash"]),
				QueryTemplate: asString(m["query_template"]),
				Endpoint:      asString(m["endpoint"]),
				WindowSec:     asInt64(m["window_sec"]),
				StepSec:       asInt64(m["step_sec"]),
				Hits:          asInt64(m["hits"]),
				AvgDurationMs: asFloat64(m["avg_duration_ms"]),
			}
			if ts.TemplateHash != "" {
				out = append(out, ts)
			}
		}
	}
	return out, nil
}

func (s *LogEnginePrefetchStore) WritePrefetchOutcome(_ context.Context, outcome PrefetchOutcome) error {
	if s == nil || s.emitLog == nil {
		return nil
	}
	ts := outcome.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	event := map[string]any{
		"time":            ts.UTC().Format(time.RFC3339Nano),
		"service":         "doctor-prefetch",
		"record_type":     "prefetch_outcome",
		"action":          "prefetch_" + outcome.Outcome,
		"tenant":          outcome.Tenant,
		"scopeHash":       outcome.ScopeHash,
		"brain":           outcome.Brain,
		"templateHash":    outcome.TemplateHash,
		"endpoint":        outcome.Endpoint,
		"windowSec":       outcome.WindowSec,
		"stepSec":         outcome.StepSec,
		"predictedScore":  outcome.PredictedScore,
		"outcome":         outcome.Outcome,
		"execDurationMs":  outcome.ExecDurationMs,
		"savedMs":         outcome.SavedMs,
		"triggerReason":   outcome.TriggerReason,
	}
	return s.emitLog(event)
}

func (s *LogEnginePrefetchStore) ReadPrefetchOutcomes(ctx context.Context, tenant string, from, to time.Time) ([]PrefetchOutcomeStat, error) {
	if s == nil || s.backend == nil {
		return nil, fmt.Errorf("logengine prefetch store: backend is not configured")
	}
	tenantFilter := ""
	if tenant != "" {
		tenantFilter = " AND tenant = " + sqlString(tenant)
	}
	query := "SELECT brain, outcome, count() AS cnt, " +
		"sum(CAST(execDurationMs AS BIGINT)) AS total_exec_ms, " +
		"sum(CAST(savedMs AS BIGINT)) AS total_saved_ms " +
		"FROM logs WHERE service = 'doctor-prefetch' AND record_type = 'prefetch_outcome'" +
		tenantFilter +
		" GROUP BY brain, outcome"

	resp, err := s.backend.QueryDuckDBSQL(ctx, tenant, "logs", query, from, to, defaultPrefetchQueryLimit, nil, false)
	if err != nil {
		return nil, err
	}
	var out []PrefetchOutcomeStat
	for _, node := range resp.Nodes {
		if node.Error != "" || node.Result == nil {
			continue
		}
		for _, row := range node.Result.Rows {
			m := rowToMap(node.Result.Columns, row)
			stat := PrefetchOutcomeStat{
				Brain:        asString(m["brain"]),
				Outcome:      asString(m["outcome"]),
				Count:        asInt64(m["cnt"]),
				TotalExecMs:  asInt64(m["total_exec_ms"]),
				TotalSavedMs: asInt64(m["total_saved_ms"]),
			}
			if stat.Outcome != "" {
				out = append(out, stat)
			}
		}
	}
	return out, nil
}

// ClickHousePrefetchStore implements PrefetchStore against ClickHouse using
// audit.events for query history and audit.prefetch_outcomes for ML feedback.
type ClickHousePrefetchStore struct {
	endpoint string
	database string
	user     string
	password string
	client   *http.Client
}

var _ PrefetchStore = (*ClickHousePrefetchStore)(nil)

// NewClickHousePrefetchStore builds a ClickHouse-backed PrefetchStore.
func NewClickHousePrefetchStore(endpoint, database, user, password string) *ClickHousePrefetchStore {
	db := strings.TrimSpace(database)
	if db == "" {
		db = "audit"
	}
	return &ClickHousePrefetchStore{
		endpoint: strings.TrimRight(strings.TrimSpace(endpoint), "/"),
		database: db,
		user:     strings.TrimSpace(user),
		password: password,
		client:   &http.Client{Timeout: 15 * time.Second},
	}
}

func (s *ClickHousePrefetchStore) BackendName() string {
	return prefetchStoreBackendClickHouse
}

// EnsureSchema creates the sibling prefetch_outcomes MergeTree table if absent.
func (s *ClickHousePrefetchStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.endpoint == "" {
		return fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	ddl := fmt.Sprintf(PrefetchOutcomesDDL, s.database)
	return s.execPost(ctx, ddl, nil)
}

func (s *ClickHousePrefetchStore) QueryHistoryAggregates(ctx context.Context, tenant, scopeHash string, from, to time.Time) ([]TemplateBucketStat, error) {
	if s == nil || s.endpoint == "" {
		return nil, fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	where := buildClickHouseHistoryWhere(tenant, scopeHash, from, to)
	query := "SELECT " +
		"JSONExtractString(detail, 'template_hash') AS template_hash, " +
		"any(JSONExtractString(detail, 'query_template')) AS query_template, " +
		"JSONExtractString(detail, 'endpoint') AS endpoint, " +
		"JSONExtractInt(detail, 'window_sec') AS window_sec, " +
		"JSONExtractInt(detail, 'step_sec') AS step_sec, " +
		"toDayOfWeek(timestamp) AS dow, " +
		"toHour(timestamp) AS hod, " +
		"count() AS hits, " +
		"avg(JSONExtractFloat(detail, 'duration_ms')) AS avg_duration_ms, " +
		"max(timestamp) AS last_seen " +
		"FROM " + s.database + ".events WHERE " + where +
		" GROUP BY template_hash, endpoint, window_sec, step_sec, dow, hod FORMAT JSONEachRow"

	rows, err := s.queryRows(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]TemplateBucketStat, 0, len(rows))
	for _, m := range rows {
		stat := TemplateBucketStat{
			TemplateHash:  asString(m["template_hash"]),
			QueryTemplate: asString(m["query_template"]),
			Endpoint:      asString(m["endpoint"]),
			WindowSec:     asInt64(m["window_sec"]),
			StepSec:       asInt64(m["step_sec"]),
			DayOfWeek:     int(asInt64(m["dow"])),
			HourOfDay:     int(asInt64(m["hod"])),
			Hits:          asInt64(m["hits"]),
			AvgDurationMs: asFloat64(m["avg_duration_ms"]),
			LastSeen:      asTime(m["last_seen"]),
		}
		if stat.TemplateHash != "" {
			out = append(out, stat)
		}
	}
	return out, nil
}

func (s *ClickHousePrefetchStore) QuerySessionTransitions(ctx context.Context, tenant, scopeHash string, from, to time.Time, maxGap time.Duration) ([]TemplateTransition, error) {
	if s == nil || s.endpoint == "" {
		return nil, fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	if maxGap <= 0 {
		maxGap = 60 * time.Second
	}
	where := buildClickHouseHistoryWhere(tenant, scopeHash, from, to)
	query := fmt.Sprintf(
		"WITH ordered AS ("+
			"SELECT actor_subject, timestamp, "+
			"JSONExtractString(detail, 'template_hash') AS th, "+
			"JSONExtractString(detail, 'query_template') AS qt, "+
			"JSONExtractString(detail, 'endpoint') AS ep, "+
			"JSONExtractInt(detail, 'window_sec') AS ws, "+
			"JSONExtractInt(detail, 'step_sec') AS ss, "+
			"lagInFrame(JSONExtractString(detail, 'template_hash')) OVER (PARTITION BY actor_subject ORDER BY timestamp) AS prev_th, "+
			"lagInFrame(timestamp) OVER (PARTITION BY actor_subject ORDER BY timestamp) AS prev_ts "+
			"FROM %s.events WHERE %s"+
			") SELECT prev_th AS from_template_hash, th AS to_template_hash, any(qt) AS to_query_template, ep AS to_endpoint, ws AS to_window_sec, ss AS to_step_sec, count() AS cnt "+
			"FROM ordered WHERE prev_th != '' AND prev_th != th AND dateDiff('second', prev_ts, timestamp) <= %d "+
			"GROUP BY from_template_hash, to_template_hash, to_endpoint, to_window_sec, to_step_sec ORDER BY cnt DESC FORMAT JSONEachRow",
		s.database, where, int64(maxGap.Seconds()),
	)

	rows, err := s.queryRows(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]TemplateTransition, 0, len(rows))
	for _, m := range rows {
		tr := TemplateTransition{
			FromTemplateHash: asString(m["from_template_hash"]),
			ToTemplateHash:   asString(m["to_template_hash"]),
			ToQueryTemplate:  asString(m["to_query_template"]),
			ToEndpoint:       asString(m["to_endpoint"]),
			ToWindowSec:      asInt64(m["to_window_sec"]),
			ToStepSec:        asInt64(m["to_step_sec"]),
			Count:            asInt64(m["cnt"]),
		}
		if tr.FromTemplateHash != "" && tr.ToTemplateHash != "" {
			out = append(out, tr)
		}
	}
	return out, nil
}

func (s *ClickHousePrefetchStore) ListTopTemplates(ctx context.Context, tenant, scopeHash string, since time.Time, limit int) ([]TemplateSummary, error) {
	if s == nil || s.endpoint == "" {
		return nil, fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	if limit <= 0 {
		limit = 40
	}
	where := buildClickHouseHistoryWhere(tenant, scopeHash, since, time.Time{})
	query := fmt.Sprintf(
		"SELECT JSONExtractString(detail, 'template_hash') AS template_hash, "+
			"any(JSONExtractString(detail, 'query_template')) AS query_template, "+
			"JSONExtractString(detail, 'endpoint') AS endpoint, "+
			"JSONExtractInt(detail, 'window_sec') AS window_sec, "+
			"JSONExtractInt(detail, 'step_sec') AS step_sec, "+
			"count() AS hits, "+
			"avg(JSONExtractFloat(detail, 'duration_ms')) AS avg_duration_ms "+
			"FROM %s.events WHERE %s "+
			"GROUP BY template_hash, endpoint, window_sec, step_sec ORDER BY hits DESC LIMIT %d FORMAT JSONEachRow",
		s.database, where, limit,
	)

	rows, err := s.queryRows(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]TemplateSummary, 0, len(rows))
	for _, m := range rows {
		ts := TemplateSummary{
			TemplateHash:  asString(m["template_hash"]),
			QueryTemplate: asString(m["query_template"]),
			Endpoint:      asString(m["endpoint"]),
			WindowSec:     asInt64(m["window_sec"]),
			StepSec:       asInt64(m["step_sec"]),
			Hits:          asInt64(m["hits"]),
			AvgDurationMs: asFloat64(m["avg_duration_ms"]),
		}
		if ts.TemplateHash != "" {
			out = append(out, ts)
		}
	}
	return out, nil
}

func (s *ClickHousePrefetchStore) WritePrefetchOutcome(ctx context.Context, outcome PrefetchOutcome) error {
	if s == nil || s.endpoint == "" {
		return fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	ts := outcome.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	row := map[string]any{
		"timestamp":        ts.UTC().Format("2006-01-02 15:04:05.000"),
		"tenant":           outcome.Tenant,
		"scope_hash":       outcome.ScopeHash,
		"brain":            outcome.Brain,
		"template_hash":    outcome.TemplateHash,
		"endpoint":         outcome.Endpoint,
		"window_sec":       outcome.WindowSec,
		"step_sec":         outcome.StepSec,
		"predicted_score":  outcome.PredictedScore,
		"outcome":          outcome.Outcome,
		"exec_duration_ms": outcome.ExecDurationMs,
		"saved_ms":         outcome.SavedMs,
		"trigger_reason":   outcome.TriggerReason,
	}
	body, err := json.Marshal(row)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	query := fmt.Sprintf("INSERT INTO %s.prefetch_outcomes FORMAT JSONEachRow", s.database)
	return s.execPost(ctx, query, body)
}

func (s *ClickHousePrefetchStore) ReadPrefetchOutcomes(ctx context.Context, tenant string, from, to time.Time) ([]PrefetchOutcomeStat, error) {
	if s == nil || s.endpoint == "" {
		return nil, fmt.Errorf("clickhouse prefetch store: endpoint is not configured")
	}
	where := make([]string, 0, 3)
	if tenant != "" {
		where = append(where, "tenant = "+sqlString(tenant))
	}
	if !from.IsZero() {
		where = append(where, "timestamp >= toDateTime64('"+from.UTC().Format("2006-01-02 15:04:05.000")+"', 3, 'UTC')")
	}
	if !to.IsZero() {
		where = append(where, "timestamp <= toDateTime64('"+to.UTC().Format("2006-01-02 15:04:05.000")+"', 3, 'UTC')")
	}
	clause := ""
	if len(where) > 0 {
		clause = " WHERE " + strings.Join(where, " AND ")
	}
	query := "SELECT brain, outcome, count() AS cnt, sum(exec_duration_ms) AS total_exec_ms, sum(saved_ms) AS total_saved_ms " +
		"FROM " + s.database + ".prefetch_outcomes" + clause + " GROUP BY brain, outcome FORMAT JSONEachRow"

	rows, err := s.queryRows(ctx, query)
	if err != nil {
		return nil, err
	}
	out := make([]PrefetchOutcomeStat, 0, len(rows))
	for _, m := range rows {
		stat := PrefetchOutcomeStat{
			Brain:        asString(m["brain"]),
			Outcome:      asString(m["outcome"]),
			Count:        asInt64(m["cnt"]),
			TotalExecMs:  asInt64(m["total_exec_ms"]),
			TotalSavedMs: asInt64(m["total_saved_ms"]),
		}
		if stat.Outcome != "" {
			out = append(out, stat)
		}
	}
	return out, nil
}

func buildClickHouseHistoryWhere(tenant, scopeHash string, from, to time.Time) string {
	where := []string{
		"service = 'doctor'",
		"action = 'read'",
		"JSONExtractString(detail, 'template_hash') != ''",
	}
	if tenant != "" {
		where = append(where, "tenant = "+sqlString(tenant))
	}
	if scopeHash != "" {
		where = append(where, "JSONExtractString(detail, 'scope_hash') = "+sqlString(scopeHash))
	}
	if !from.IsZero() {
		where = append(where, "timestamp >= toDateTime64('"+from.UTC().Format("2006-01-02 15:04:05.000000")+"', 6, 'UTC')")
	}
	if !to.IsZero() {
		where = append(where, "timestamp <= toDateTime64('"+to.UTC().Format("2006-01-02 15:04:05.000000")+"', 6, 'UTC')")
	}
	return strings.Join(where, " AND ")
}

func (s *ClickHousePrefetchStore) execPost(ctx context.Context, query string, payload []byte) error {
	u, err := url.Parse(s.endpoint)
	if err != nil {
		return err
	}
	params := u.Query()
	params.Set("query", query)
	u.RawQuery = params.Encode()

	var body io.Reader
	if len(payload) > 0 {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), body)
	if err != nil {
		return err
	}
	if s.user != "" || s.password != "" {
		req.SetBasicAuth(s.user, s.password)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("clickhouse prefetch store: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("clickhouse prefetch store: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (s *ClickHousePrefetchStore) queryRows(ctx context.Context, query string) ([]map[string]any, error) {
	u, err := url.Parse(s.endpoint)
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("query", query)
	params.Set("date_time_output_format", "iso")
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if s.user != "" || s.password != "" {
		req.SetBasicAuth(s.user, s.password)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("clickhouse prefetch query: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("clickhouse prefetch query: status %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var rows []map[string]any
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("decode prefetch row: %w", err)
		}
		rows = append(rows, row)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return rows, nil
}

func rowToMap(cols []string, row []any) map[string]any {
	m := make(map[string]any, len(cols))
	for i, c := range cols {
		if i < len(row) {
			m[c] = row[i]
		}
	}
	return m
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		return 0
	}
}

func asFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int64:
		return float64(x)
	case int:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	default:
		return 0
	}
}

func asTime(v any) time.Time {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return parsed
	}
	if parsed, err := time.Parse("2006-01-02 15:04:05", s); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}
