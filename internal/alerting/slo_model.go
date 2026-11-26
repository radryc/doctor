package alerting

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

// SLO SLI kinds.
const (
	SLIKindProbeAvailability = "probe_availability"
	SLIKindHTTPErrors        = "http_errors"
	SLIKindHTTPLatency       = "http_latency"
	SLIKindCustomRatio       = "custom_ratio"
)

// SLO lifecycle/discovery sources.
const (
	SLOSourceUser = "user"
	SLOSourceAuto = "auto"
)

// SLO status states.
const (
	SLOStateHealthy   = "healthy"
	SLOStateFastBurn  = "fast_burn"
	SLOStateSlowBurn  = "slow_burn"
	SLOStateExhausted = "exhausted"
	SLOStateNoData    = "no_data"
	SLOStatePaused    = "paused"
	SLOStateError     = "error"
)

const (
	defaultSLOObjective = 99.0
	defaultSLOWindow    = 28 * 24 * time.Hour
)

var sloIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]*$`)

// SLO is one service-level objective stored by Sentinel.
type SLO struct {
	Version     int               `json:"version,omitempty" yaml:"version,omitempty"`
	ID          string            `json:"id" yaml:"id"`
	Tenant      string            `json:"tenant" yaml:"tenant"`
	Partition   string            `json:"partition" yaml:"partition"`
	Name        string            `json:"name" yaml:"name"`
	Description string            `json:"description,omitempty" yaml:"description,omitempty"`
	Service     string            `json:"service,omitempty" yaml:"service,omitempty"`
	Labels      map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Objective   float64           `json:"objective" yaml:"objective"`
	Window      Duration          `json:"window,omitempty" yaml:"window,omitempty"`
	Enabled     *bool             `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	SLI         SLISpec           `json:"sli" yaml:"sli"`
	Burn        BurnPolicy        `json:"burn,omitempty" yaml:"burn,omitempty"`
	Notify      []string          `json:"notify,omitempty" yaml:"notify,omitempty"`
	RunbookURL  string            `json:"runbookUrl,omitempty" yaml:"runbookUrl,omitempty"`
	Discovery   *SLODiscovery     `json:"discovery,omitempty" yaml:"discovery,omitempty"`
}

// SLODiscovery records where an auto-created SLO came from.
type SLODiscovery struct {
	Source string `json:"source,omitempty" yaml:"source,omitempty"`
	Key    string `json:"key,omitempty" yaml:"key,omitempty"`
}

// SLISpec describes how to compute the good/valid event ratio.
type SLISpec struct {
	Kind      string            `json:"kind" yaml:"kind"`
	Service   string            `json:"service,omitempty" yaml:"service,omitempty"`
	Probe     string            `json:"probe,omitempty" yaml:"probe,omitempty"`
	Threshold string            `json:"threshold,omitempty" yaml:"threshold,omitempty"`
	Good      string            `json:"good,omitempty" yaml:"good,omitempty"`
	Valid     string            `json:"valid,omitempty" yaml:"valid,omitempty"`
	Filters   map[string]string `json:"filters,omitempty" yaml:"filters,omitempty"`
}

// BurnWindow is one burn-rate alert window.
type BurnWindow struct {
	Window        Duration `json:"window,omitempty" yaml:"window,omitempty"`
	Threshold     float64  `json:"threshold,omitempty" yaml:"threshold,omitempty"`
	For           Duration `json:"for,omitempty" yaml:"for,omitempty"`
	KeepFiringFor Duration `json:"keepFiringFor,omitempty" yaml:"keepFiringFor,omitempty"`
	Severity      string   `json:"severity,omitempty" yaml:"severity,omitempty"`
}

// BurnPolicy holds the fast and slow burn-rate windows.
type BurnPolicy struct {
	Fast *BurnWindow `json:"fast,omitempty" yaml:"fast,omitempty"`
	Slow *BurnWindow `json:"slow,omitempty" yaml:"slow,omitempty"`
}

// SLOStatus is the latest evaluation snapshot for one SLO.
type SLOStatus struct {
	ID              string    `json:"id"`
	Tenant          string    `json:"tenant"`
	Partition       string    `json:"partition"`
	EvaluatedAt     time.Time `json:"evaluatedAt"`
	SLI             float64   `json:"sli"`
	Objective       float64   `json:"objective"`
	BudgetRemaining float64   `json:"budgetRemaining"`
	BurnFast        float64   `json:"burnFast"`
	BurnSlow        float64   `json:"burnSlow"`
	State           string    `json:"state"`
	Partial         bool      `json:"partial,omitempty"`
	Error           string    `json:"error,omitempty"`
	FastThreshold   float64   `json:"fastThreshold,omitempty"`
	SlowThreshold   float64   `json:"slowThreshold,omitempty"`
}

// SLOView merges a definition with its latest status and chart expressions.
type SLOView struct {
	SLO         SLO               `json:"slo"`
	Status      *SLOStatus        `json:"status,omitempty"`
	Expressions map[string]string `json:"expressions,omitempty"`
}

// SLOSuggestion is an auto-discovered SLO candidate.
type SLOSuggestion struct {
	Key        string `json:"key"`
	Kind       string `json:"kind"`
	Partition  string `json:"partition"`
	Service    string `json:"service"`
	ProbeMode  string `json:"probeMode,omitempty"`
	ProbeCount int    `json:"probeCount,omitempty"`
	Reason     string `json:"reason"`
	AutoCreate bool   `json:"autoCreate"`
	SLO        SLO    `json:"slo"`
}

// SLOSeries is a time-bucketed view of one SLO used by the detail charts. Each
// point covers one step-sized window, so callers can see which day or hour
// contributed failures instead of only the rolling objective.
type SLOSeries struct {
	Tenant    string           `json:"tenant"`
	Partition string           `json:"partition"`
	ID        string           `json:"id"`
	Objective float64          `json:"objective"`
	Window    string           `json:"window,omitempty"`
	From      time.Time        `json:"from"`
	To        time.Time        `json:"to"`
	Step      string           `json:"step"`
	Points    []SLOSeriesPoint `json:"points"`
}

// SLOSeriesPoint is one evaluated bucket.
type SLOSeriesPoint struct {
	T     time.Time `json:"t"`
	SLI   *float64  `json:"sli,omitempty"`
	Good  float64   `json:"good"`
	Valid float64   `json:"valid"`
	Bad   float64   `json:"bad"`
	Burn  float64   `json:"burn"`
}

// ParseSLO parses a YAML or JSON SLO document.
func ParseSLO(data []byte) (*SLO, error) {
	var slo SLO
	if err := yaml.Unmarshal(data, &slo); err != nil {
		return nil, fmt.Errorf("alerting: parse slo: %w", err)
	}
	if err := slo.EnsureDefaults(); err != nil {
		return nil, err
	}
	return &slo, nil
}

// IsEnabled reports whether the SLO is evaluated. The default is enabled.
func (s SLO) IsEnabled() bool {
	return s.Enabled == nil || *s.Enabled
}

// ObjectiveFraction returns the objective as a 0..1 ratio.
func (s SLO) ObjectiveFraction() float64 {
	return s.Objective / 100
}

// EnsureDefaults fills common defaults and validates the document.
func (s *SLO) EnsureDefaults() error {
	s.Tenant = strings.TrimSpace(s.Tenant)
	s.Partition = strings.TrimSpace(s.Partition)
	s.Name = strings.TrimSpace(s.Name)
	s.Service = strings.TrimSpace(s.Service)
	s.SLI.Kind = strings.TrimSpace(strings.ToLower(s.SLI.Kind))
	s.SLI.Service = strings.TrimSpace(s.SLI.Service)
	s.SLI.Probe = strings.TrimSpace(s.SLI.Probe)
	if s.Version == 0 {
		s.Version = 1
	}
	if s.Objective == 0 {
		s.Objective = defaultSLOObjective
	}
	if s.Window <= 0 {
		s.Window = Duration(defaultSLOWindow)
	}
	if s.SLI.Kind == "" {
		switch {
		case s.SLI.Good != "" || s.SLI.Valid != "":
			s.SLI.Kind = SLIKindCustomRatio
		case strings.Contains(strings.ToLower(s.SLI.Service), "probe"):
			s.SLI.Kind = SLIKindProbeAvailability
		default:
			s.SLI.Kind = SLIKindProbeAvailability
		}
	}
	if s.Name == "" {
		s.Name = defaultSLOName(*s)
	}
	if s.ID == "" {
		s.ID = sloIDFor(*s)
	}
	if s.Burn.Fast == nil {
		s.Burn.Fast = &BurnWindow{
			Window: Duration(time.Hour), Threshold: 14.4, For: Duration(2 * time.Minute),
			KeepFiringFor: Duration(10 * time.Minute), Severity: "critical",
		}
	}
	if s.Burn.Slow == nil {
		s.Burn.Slow = &BurnWindow{
			Window: Duration(6 * time.Hour), Threshold: 6, For: Duration(15 * time.Minute),
			KeepFiringFor: Duration(30 * time.Minute), Severity: "warning",
		}
	}
	if s.Burn.Fast.Window <= 0 {
		s.Burn.Fast.Window = Duration(time.Hour)
	}
	if s.Burn.Fast.Threshold <= 0 {
		s.Burn.Fast.Threshold = 14.4
	}
	if s.Burn.Fast.Severity == "" {
		s.Burn.Fast.Severity = "critical"
	}
	if s.Burn.Slow.Window <= 0 {
		s.Burn.Slow.Window = Duration(6 * time.Hour)
	}
	if s.Burn.Slow.Threshold <= 0 {
		s.Burn.Slow.Threshold = 6
	}
	if s.Burn.Slow.Severity == "" {
		s.Burn.Slow.Severity = "warning"
	}
	if s.Labels == nil {
		s.Labels = map[string]string{}
	}
	if s.Service != "" {
		s.Labels["service"] = s.Service
	}
	return s.Validate()
}

// Validate checks the SLO document.
func (s *SLO) Validate() error {
	if s == nil {
		return fmt.Errorf("alerting: slo is nil")
	}
	if strings.TrimSpace(s.Tenant) == "" {
		return fmt.Errorf("alerting: slo tenant is required")
	}
	if strings.TrimSpace(s.Partition) == "" {
		return fmt.Errorf("alerting: slo partition is required")
	}
	if !sloIDPattern.MatchString(strings.TrimSpace(s.ID)) {
		return fmt.Errorf("alerting: slo id %q is invalid", s.ID)
	}
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("alerting: slo name is required")
	}
	if s.Objective <= 0 || s.Objective >= 100 {
		return fmt.Errorf("alerting: slo objective must be between 0 and 100")
	}
	if s.Window < Duration(time.Minute) {
		return fmt.Errorf("alerting: slo window must be at least 1m")
	}
	if s.Window > Duration(400*24*time.Hour) {
		return fmt.Errorf("alerting: slo window must be at most 400d")
	}
	switch s.SLI.Kind {
	case SLIKindProbeAvailability:
		if s.SLI.Service == "" && s.SLI.Probe == "" && len(s.SLI.Filters) == 0 {
			return fmt.Errorf("alerting: probe availability SLI needs a service, probe, or filter")
		}
	case SLIKindHTTPErrors, SLIKindHTTPLatency:
		if s.SLI.Service == "" && len(s.SLI.Filters) == 0 {
			return fmt.Errorf("alerting: %s SLI needs a service or filter", s.SLI.Kind)
		}
		if s.SLI.Kind == SLIKindHTTPLatency {
			if _, err := parseSLOThreshold(s.SLI.Threshold); err != nil {
				return err
			}
		}
	case SLIKindCustomRatio:
		if strings.TrimSpace(s.SLI.Good) == "" || strings.TrimSpace(s.SLI.Valid) == "" {
			return fmt.Errorf("alerting: custom ratio SLI needs good and valid expressions")
		}
	default:
		return fmt.Errorf("alerting: unsupported SLI kind %q", s.SLI.Kind)
	}
	if s.Burn.Fast != nil {
		if err := validateBurnWindow(*s.Burn.Fast); err != nil {
			return fmt.Errorf("alerting: fast burn: %w", err)
		}
	}
	if s.Burn.Slow != nil {
		if err := validateBurnWindow(*s.Burn.Slow); err != nil {
			return fmt.Errorf("alerting: slow burn: %w", err)
		}
	}
	return nil
}

func validateBurnWindow(w BurnWindow) error {
	if w.Window < Duration(time.Minute) {
		return fmt.Errorf("window must be at least 1m")
	}
	if w.Threshold <= 0 {
		return fmt.Errorf("threshold must be greater than zero")
	}
	if w.For < 0 || w.KeepFiringFor < 0 {
		return fmt.Errorf("durations must not be negative")
	}
	return nil
}

// CompileSLI returns the good and valid PromQL expressions for a window.
func CompileSLI(slo SLO, window time.Duration) (good, valid string, err error) {
	if window <= 0 {
		window = time.Duration(slo.Window)
	}
	win := formatDuration(window)
	filters := sloBaseFilters(slo)
	switch slo.SLI.Kind {
	case SLIKindProbeAvailability:
		runs := metricSelector(SignalQuery{Metric: "guardian_probe_runs", Filters: filters})
		failures := metricSelector(SignalQuery{Metric: "guardian_probe_failures", Filters: filters})
		valid = fmt.Sprintf("sum(increase(%s[%s]))", runs, win)
		bad := fmt.Sprintf("sum(increase(%s[%s]))", failures, win)
		good = fmt.Sprintf("(%s - %s)", valid, bad)
		return good, valid, nil
	case SLIKindHTTPErrors:
		valid = fmt.Sprintf("sum(increase(http_server_request_duration_count{%s}[%s])) or sum(increase(http_requests_total{%s}[%s]))", selectorBody(filters), win, selectorBody(filters), win)
		badFilters := append(append([]Matcher(nil), filters...), Matcher{Name: "http_response_status_code", Operator: "=~", Value: "5.."})
		badFiltersLegacy := append(append([]Matcher(nil), filters...), Matcher{Name: "status_code", Operator: "=~", Value: "5.."})
		bad := fmt.Sprintf("sum(increase(http_server_request_duration_count{%s}[%s])) or sum(increase(http_requests_total{%s}[%s]))", selectorBody(badFilters), win, selectorBody(badFiltersLegacy), win)
		good = fmt.Sprintf("(%s - %s)", valid, bad)
		return good, valid, nil
	case SLIKindHTTPLatency:
		threshold, err := parseSLOThreshold(slo.SLI.Threshold)
		if err != nil {
			return "", "", err
		}
		le := formatNumber(threshold.Seconds())
		valid = fmt.Sprintf("sum(increase(http_server_request_duration_count{%s}[%s])) or sum(increase(http_requests_total{%s}[%s]))", selectorBody(filters), win, selectorBody(filters), win)
		goodFilters := append(append([]Matcher(nil), filters...), Matcher{Name: "le", Operator: "=", Value: le})
		good = fmt.Sprintf("sum(increase(http_server_request_duration_bucket{%s}[%s])) or sum(increase(http_request_duration_seconds_bucket{%s}[%s]))", selectorBody(goodFilters), win, selectorBody(goodFilters), win)
		return good, valid, nil
	case SLIKindCustomRatio:
		good = strings.TrimSpace(slo.SLI.Good)
		valid = strings.TrimSpace(slo.SLI.Valid)
		if good == "" || valid == "" {
			return "", "", fmt.Errorf("alerting: custom ratio SLI needs good and valid expressions")
		}
		return good, valid, nil
	default:
		return "", "", fmt.Errorf("alerting: unsupported SLI kind %q", slo.SLI.Kind)
	}
}

// SLOExpression returns a 0..1 SLI expression that is empty when the SLO has
// no valid events in the window.
func SLOExpression(good, valid string) string {
	return fmt.Sprintf("((%s) / clamp_min(%s, 0.001)) and (%s > 0.001)", good, valid, valid)
}

// BurnExpression returns a PromQL expression that yields a sample only when the
// burn rate exceeds the threshold and the SLO has valid events.
func BurnExpression(good, valid string, objective, threshold float64) string {
	budget := (100 - objective) / 100
	if budget <= 0 {
		budget = 0.001
	}
	return fmt.Sprintf("((1 - ((%s) / clamp_min(%s, 0.001))) / %s) > %s and (%s > 0.001)",
		good, valid, formatNumber(budget), formatNumber(threshold), valid)
}

func sloBaseFilters(slo SLO) []Matcher {
	filters := []Matcher{{Name: "guardian_partition", Operator: "=", Value: slo.Partition}}
	seen := map[string]bool{"guardian_partition": true}
	add := func(name, value string) {
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || value == "" || seen[name] {
			return
		}
		seen[name] = true
		filters = append(filters, Matcher{Name: name, Operator: "=", Value: value})
	}
	add("service", slo.SLI.Service)
	if slo.SLI.Service == "" {
		add("service", slo.Service)
	}
	add("guardian_probe_name", slo.SLI.Probe)
	for key, value := range slo.SLI.Filters {
		add(key, value)
	}
	sort.Slice(filters, func(i, j int) bool { return filters[i].Name < filters[j].Name })
	return filters
}

func selectorBody(filters []Matcher) string {
	if len(filters) == 0 {
		return ""
	}
	parts := make([]string, 0, len(filters))
	for _, f := range filters {
		parts = append(parts, fmt.Sprintf(`%s%s"%s"`, strings.TrimSpace(f.Name), f.Operator, escapeLabelValue(f.Value)))
	}
	return strings.Join(parts, ",")
}

func parseSLOThreshold(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "500ms"
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("alerting: invalid latency threshold %q", raw)
	}
	return parsed, nil
}

func defaultSLOName(slo SLO) string {
	subject := strings.TrimSpace(slo.Service)
	if subject == "" {
		subject = strings.TrimSpace(slo.SLI.Service)
	}
	if subject == "" {
		subject = strings.TrimSpace(slo.SLI.Probe)
	}
	if subject == "" {
		subject = slo.Partition
	}
	kind := strings.ReplaceAll(slo.SLI.Kind, "_", " ")
	return fmt.Sprintf("%s %s", subject, kind)
}

func sloIDFor(slo SLO) string {
	base := strings.TrimSpace(slo.Name)
	if base == "" {
		base = defaultSLOName(slo)
	}
	return sloSlug(base)
}

func sloSlug(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case r == '_' || r == '.' || r == '-' || r == ':' || r == ' ':
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "slo"
	}
	return out
}

// SLOBudgetRemaining converts an SLI to the fraction of the error budget left.
func SLOBudgetRemaining(sli, objective float64) float64 {
	budget := (100 - objective) / 100
	if budget <= 0 {
		return 0
	}
	remaining := (sli - objective/100) / budget
	if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
		return 0
	}
	if remaining < 0 {
		return 0
	}
	if remaining > 1 {
		return 1
	}
	return remaining
}

// SLOBurnRate converts an SLI to a burn-rate multiple for the objective.
func SLOBurnRate(sli, objective float64) float64 {
	budget := (100 - objective) / 100
	if budget <= 0 {
		return math.Inf(1)
	}
	rate := (1 - sli) / budget
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return 0
	}
	return rate
}

// SLOState computes the display state from the status values.
func SLOState(status SLOStatus) string {
	if status.Error != "" {
		return SLOStateError
	}
	if status.State == SLOStateNoData || status.State == SLOStatePaused {
		return status.State
	}
	if status.SLI < status.Objective/100 || status.BudgetRemaining <= 0 {
		return SLOStateExhausted
	}
	if status.FastThreshold > 0 && status.BurnFast > status.FastThreshold {
		return SLOStateFastBurn
	}
	if status.SlowThreshold > 0 && status.BurnSlow > status.SlowThreshold {
		return SLOStateSlowBurn
	}
	return SLOStateHealthy
}
