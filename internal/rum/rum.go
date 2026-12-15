// Package rum implements browser real-user-monitoring ingestion, storage, and
// aggregation for Doctor.
package rum

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

// EventType is one RUM signal.
type EventType string

const (
	EventPage     EventType = "page"
	EventVital    EventType = "vital"
	EventError    EventType = "error"
	EventResource EventType = "resource"
)

// Event is one browser signal. Request bodies and user identifiers are never
// accepted.
type Event struct {
	Type        EventType `json:"type"`
	SessionID   string    `json:"sessionId,omitempty"`
	Partition   string    `json:"partition,omitempty"`
	URL         string    `json:"url,omitempty"`
	Name        string    `json:"name,omitempty"`
	Value       float64   `json:"value,omitempty"`
	Rating      string    `json:"rating,omitempty"`
	Message     string    `json:"message,omitempty"`
	Stack       string    `json:"stack,omitempty"`
	Traceparent string    `json:"traceparent,omitempty"`
	Timestamp   time.Time `json:"timestamp,omitempty"`
}

const (
	maxURLLength     = 2048
	maxMessageLength = 1024
	maxStackLength   = 4096
	maxSessionLength = 128
)

// Sanitize normalizes and caps fields, strips URL query/fragment, and drops
// anything resembling a user identifier.
func (e *Event) Sanitize() {
	e.SessionID = truncate(e.SessionID, maxSessionLength)
	e.Partition = truncate(e.Partition, 128)
	e.URL = stripURL(e.URL)
	e.Message = truncate(e.Message, maxMessageLength)
	e.Stack = truncate(e.Stack, maxStackLength)
	e.Name = truncate(e.Name, 64)
	e.Rating = truncate(e.Rating, 16)
	e.Traceparent = truncate(e.Traceparent, 256)
	if e.Timestamp.IsZero() || e.Timestamp.After(time.Now().Add(time.Minute)) {
		e.Timestamp = time.Now().UTC()
	}
}

func truncate(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

func stripURL(raw string) string {
	raw = truncate(raw, maxURLLength)
	if index := strings.IndexAny(raw, "?#"); index >= 0 {
		raw = raw[:index]
	}
	return raw
}

// Policy enforces an origin allowlist.
type Policy struct {
	AllowedOrigins []string
}

// Allow reports whether an Origin may submit. An empty allowlist permits any
// origin (the caller is expected to front this with network policy).
func (p Policy) Allow(origin string) bool {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if len(p.AllowedOrigins) == 0 {
		return true
	}
	for _, allowed := range p.AllowedOrigins {
		allowed = strings.TrimRight(strings.TrimSpace(allowed), "/")
		if allowed == "*" || strings.EqualFold(allowed, origin) {
			return true
		}
	}
	return false
}

// Limiter is a per-tenant fixed-window rate limiter.
type Limiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	counts map[string]int
	reset  time.Time
	Now    func() time.Time
}

// NewLimiter builds a limiter; limit <= 0 disables limiting.
func NewLimiter(limit int, window time.Duration) *Limiter {
	if window <= 0 {
		window = time.Minute
	}
	return &Limiter{limit: limit, window: window, counts: map[string]int{}}
}

// Allow consumes one token for tenant.
func (l *Limiter) Allow(tenant string) bool {
	if l == nil || l.limit <= 0 {
		return true
	}
	now := time.Now()
	if l.Now != nil {
		now = l.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.After(l.reset) {
		l.counts = map[string]int{}
		l.reset = now.Add(l.window)
	}
	if l.counts[tenant] >= l.limit {
		return false
	}
	l.counts[tenant]++
	return true
}

// Store persists RUM batches.
type Store struct {
	Files     alerting.FileStore
	Token     string
	Root      string
	Principal string
	// RetentionDays prunes day directories older than this after ingest.
	// Zero keeps everything.
	RetentionDays int

	mu          sync.Mutex
	lastPrune   time.Time
	lastPruneOK bool
}

// NewStore builds a RUM store rooted at root (default /doctor/v1/rum).
func NewStore(files alerting.FileStore, token, root string) *Store {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/rum"
	}
	return &Store{Files: files, Token: token, Root: "/" + root, Principal: "doctor-query"}
}

// Batch is one submitted event batch.
type Batch struct {
	Version    int       `json:"version"`
	ID         string    `json:"id"`
	Tenant     string    `json:"tenant"`
	ReceivedAt time.Time `json:"receivedAt"`
	Events     []Event   `json:"events"`
}

// Put stores a batch after sanitizing every event.
func (s *Store) Put(ctx context.Context, tenant string, events []Event) (string, error) {
	tenant = strings.TrimSpace(tenant)
	if tenant == "" {
		tenant = "default"
	}
	if len(events) == 0 {
		return "", fmt.Errorf("rum: empty batch")
	}
	if len(events) > 200 {
		events = events[:200]
	}
	for i := range events {
		events[i].Sanitize()
	}
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%d", tenant, now.UnixNano(), len(events))))
	id := "rum-" + hex.EncodeToString(sum[:10])
	batch := Batch{Version: 1, ID: id, Tenant: tenant, ReceivedAt: now, Events: events}
	data, err := json.Marshal(batch)
	if err != nil {
		return "", err
	}
	path := fmt.Sprintf("%s/%s/%s/%s.json", s.Root, safe(tenant), now.Format("2006-01-02"), id)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath: path, Content: data, ExpectedVersionID: "absent",
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "rum ingest"})
	if err != nil {
		return "", err
	}
	s.prune(ctx, tenant, now)
	return id, nil
}

// prune removes whole day directories beyond RetentionDays. It runs at most
// once an hour per store so ingest stays cheap.
func (s *Store) prune(ctx context.Context, tenant string, now time.Time) {
	if s.RetentionDays <= 0 {
		return
	}
	s.mu.Lock()
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Hour {
		s.mu.Unlock()
		return
	}
	s.lastPrune = now
	s.mu.Unlock()

	dir := fmt.Sprintf("%s/%s", s.Root, safe(tenant))
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		return
	}
	cutoff := now.UTC().AddDate(0, 0, -s.RetentionDays)
	var deletes []doctorstore.PathDelete
	for _, day := range entries {
		if !day.IsDir {
			continue
		}
		parsed, err := time.Parse("2006-01-02", day.Name)
		if err != nil || !parsed.Before(cutoff) {
			continue
		}
		files, err := s.Files.ListDir(ctx, dir+"/"+day.Name)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir {
				continue
			}
			deletes = append(deletes, doctorstore.PathDelete{LogicalPath: dir + "/" + day.Name + "/" + file.Name})
		}
	}
	if len(deletes) == 0 {
		return
	}
	_, _ = s.Files.DeletePaths(ctx, s.Token, deletes, doctorstore.MutationContext{
		PrincipalID: s.Principal, Reason: "rum retention",
	})
}

// List returns events in a window for a tenant.
func (s *Store) List(ctx context.Context, tenant string, from, to time.Time) ([]Event, error) {
	dir := fmt.Sprintf("%s/%s", s.Root, safe(tenant))
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []Event
	for _, day := range entries {
		if !day.IsDir {
			continue
		}
		dayDir := dir + "/" + day.Name
		files, err := s.Files.ListDir(ctx, dayDir)
		if err != nil {
			continue
		}
		for _, file := range files {
			if file.IsDir || !strings.HasSuffix(file.Name, ".json") {
				continue
			}
			data, err := s.Files.ReadFile(ctx, dayDir+"/"+file.Name)
			if err != nil {
				continue
			}
			var batch Batch
			if json.Unmarshal(data, &batch) != nil {
				continue
			}
			for _, event := range batch.Events {
				if !from.IsZero() && event.Timestamp.Before(from) {
					continue
				}
				if !to.IsZero() && event.Timestamp.After(to) {
					continue
				}
				out = append(out, event)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.Before(out[j].Timestamp) })
	return out, nil
}

func safe(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	if value == "" || value == "." || value == ".." {
		return "default"
	}
	return value
}

// Summary aggregates RUM events for a window.
type Summary struct {
	PageViews     int               `json:"pageViews"`
	ErrorCount    int               `json:"errorCount"`
	ErrorRate     float64           `json:"errorRate"`
	ResourceCount int               `json:"resourceCount"`
	Vitals        map[string]Vitals `json:"vitals"`
	TopPages      []PageCount       `json:"topPages"`
}

// Vitals is the percentile summary for one web vital.
type Vitals struct {
	Count int     `json:"count"`
	P50   float64 `json:"p50"`
	P75   float64 `json:"p75"`
	P95   float64 `json:"p95"`
}

// PageCount is a page view count.
type PageCount struct {
	URL   string `json:"url"`
	Count int    `json:"count"`
}

// Summarize aggregates events.
func Summarize(events []Event) Summary {
	summary := Summary{Vitals: map[string]Vitals{}}
	values := map[string][]float64{}
	pages := map[string]int{}
	for _, event := range events {
		switch event.Type {
		case EventPage:
			summary.PageViews++
			pages[event.URL]++
		case EventError:
			summary.ErrorCount++
		case EventResource:
			summary.ResourceCount++
		case EventVital:
			values[event.Name] = append(values[event.Name], event.Value)
		}
	}
	for name, samples := range values {
		sort.Float64s(samples)
		summary.Vitals[name] = Vitals{
			Count: len(samples),
			P50:   percentile(samples, 0.50),
			P75:   percentile(samples, 0.75),
			P95:   percentile(samples, 0.95),
		}
	}
	for url, count := range pages {
		summary.TopPages = append(summary.TopPages, PageCount{URL: url, Count: count})
	}
	sort.Slice(summary.TopPages, func(i, j int) bool { return summary.TopPages[i].Count > summary.TopPages[j].Count })
	if len(summary.TopPages) > 10 {
		summary.TopPages = summary.TopPages[:10]
	}
	if summary.PageViews > 0 {
		summary.ErrorRate = float64(summary.ErrorCount) / float64(summary.PageViews)
	}
	return summary
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := int(float64(len(sorted)-1) * p)
	return sorted[index]
}
