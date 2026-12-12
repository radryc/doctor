// Package status implements the status-page component model and state
// derivation used by doctor-status.
package status

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// State is a public component state.
type State string

const (
	StateOperational   State = "operational"
	StateDegraded      State = "degraded_performance"
	StatePartialOutage State = "partial_outage"
	StateMajorOutage   State = "major_outage"
	StateMaintenance   State = "maintenance"
	StateUnknown       State = "unknown"
)

var stateRanks = map[State]int{
	StateOperational:   0,
	StateMaintenance:   0,
	StateUnknown:       1,
	StateDegraded:      1,
	StatePartialOutage: 2,
	StateMajorOutage:   3,
}

// Valid reports whether the state is recognized.
func (s State) Valid() bool {
	_, ok := stateRanks[s]
	return ok
}

func (s State) rank() int { return stateRanks[s] }

// Page is one status page.
type Page struct {
	Version    int         `json:"version" yaml:"version"`
	ID         string      `json:"id" yaml:"id"`
	Name       string      `json:"name" yaml:"name"`
	Tenant     string      `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Visibility string      `json:"visibility,omitempty" yaml:"visibility,omitempty"` // public|internal
	Domain     string      `json:"domain,omitempty" yaml:"domain,omitempty"`
	Components []Component `json:"components" yaml:"components"`
	CreatedAt  time.Time   `json:"createdAt,omitempty" yaml:"createdAt,omitempty"`
	UpdatedAt  time.Time   `json:"updatedAt,omitempty" yaml:"updatedAt,omitempty"`
}

// Component is one public status component.
type Component struct {
	ID           string   `json:"id" yaml:"id"`
	Name         string   `json:"name" yaml:"name"`
	Group        string   `json:"group,omitempty" yaml:"group,omitempty"`
	Sources      []Source `json:"sources" yaml:"sources"`
	DegradeAfter string   `json:"degradeAfter,omitempty" yaml:"degradeAfter,omitempty"`
	RecoverAfter string   `json:"recoverAfter,omitempty" yaml:"recoverAfter,omitempty"`
	StaleAfter   string   `json:"staleAfter,omitempty" yaml:"staleAfter,omitempty"`
	ShowUptime   bool     `json:"showUptime,omitempty" yaml:"showUptime,omitempty"`
	ShowLatency  bool     `json:"showLatency,omitempty" yaml:"showLatency,omitempty"`
	// RequireHuman keeps automated (Sentinel) drafts off this component.
	RequireHuman bool `json:"requireHuman,omitempty" yaml:"requireHuman,omitempty"`
}

// Source maps one observed signal to public states.
type Source struct {
	Kind      string           `json:"kind" yaml:"kind"` // partition|probe|slo
	Partition string           `json:"partition,omitempty" yaml:"partition,omitempty"`
	Probe     string           `json:"probe,omitempty" yaml:"probe,omitempty"`
	SLO       string           `json:"slo,omitempty" yaml:"slo,omitempty"`
	Mapping   map[string]State `json:"mapping,omitempty" yaml:"mapping,omitempty"`
}

// Maintenance is a scheduled maintenance window.
type Maintenance struct {
	Version     int       `json:"version" yaml:"version"`
	ID          string    `json:"id" yaml:"id"`
	Tenant      string    `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Page        string    `json:"page" yaml:"page"`
	Components  []string  `json:"components,omitempty" yaml:"components,omitempty"`
	From        time.Time `json:"from" yaml:"from"`
	To          time.Time `json:"to" yaml:"to"`
	Description string    `json:"description,omitempty" yaml:"description,omitempty"`
}

// Observation is the externally supplied set of live inputs for one
// component. A collector (Sentinel/probe/partition sync) writes it; the status
// service applies the precedence and hysteresis rules.
type Observation struct {
	Version        int       `json:"version" yaml:"version"`
	Tenant         string    `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Page           string    `json:"page" yaml:"page"`
	Component      string    `json:"component" yaml:"component"`
	Incident       *State    `json:"incident,omitempty" yaml:"incident,omitempty"`
	SLOState       string    `json:"sloState,omitempty" yaml:"sloState,omitempty"`
	ProbeUp        *bool     `json:"probeUp,omitempty" yaml:"probeUp,omitempty"`
	PartitionState string    `json:"partitionState,omitempty" yaml:"partitionState,omitempty"`
	Stale          bool      `json:"stale,omitempty" yaml:"stale,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt,omitempty" yaml:"updatedAt,omitempty"`
	// Derived is the reconciled public state, persisted by the status
	// reconciler so hysteresis survives restarts and replicas.
	State        *State    `json:"state,omitempty" yaml:"state,omitempty"`
	Since        time.Time `json:"since,omitempty" yaml:"since,omitempty"`
	Pending      *State    `json:"pending,omitempty" yaml:"pending,omitempty"`
	PendingSince time.Time `json:"pendingSince,omitempty" yaml:"pendingSince,omitempty"`
}

// Validate checks one observation.
func (o *Observation) Validate() error {
	if strings.TrimSpace(o.Page) == "" {
		return fmt.Errorf("status: observation requires a page")
	}
	if strings.TrimSpace(o.Component) == "" {
		return fmt.Errorf("status: observation requires a component")
	}
	if o.Incident != nil && !o.Incident.Valid() {
		return fmt.Errorf("status: observation incident state %q is invalid", *o.Incident)
	}
	return nil
}

// UpdateStatus is the lifecycle status of a manual incident update.
type UpdateStatus string

const (
	UpdateInvestigating UpdateStatus = "investigating"
	UpdateIdentified    UpdateStatus = "identified"
	UpdateMonitoring    UpdateStatus = "monitoring"
	UpdateResolved      UpdateStatus = "resolved"
)

// Valid reports whether the update status is recognized.
func (s UpdateStatus) Valid() bool {
	switch s {
	case UpdateInvestigating, UpdateIdentified, UpdateMonitoring, UpdateResolved:
		return true
	}
	return false
}

// Update is one published incident update.
type Update struct {
	Version    int          `json:"version" yaml:"version"`
	ID         string       `json:"id" yaml:"id"`
	Tenant     string       `json:"tenant,omitempty" yaml:"tenant,omitempty"`
	Page       string       `json:"page" yaml:"page"`
	Incident   string       `json:"incident,omitempty" yaml:"incident,omitempty"`
	Status     UpdateStatus `json:"status" yaml:"status"`
	Components []string     `json:"components,omitempty" yaml:"components,omitempty"`
	Body       string       `json:"body" yaml:"body"`
	PublishAt  time.Time    `json:"publishAt" yaml:"publishAt"`
	Author     string       `json:"author,omitempty" yaml:"author,omitempty"`
	Published  bool         `json:"published" yaml:"published"`
}

// Normalize applies defaults to a page.
func (p *Page) Normalize() {
	if p.Version == 0 {
		p.Version = 1
	}
	if p.Visibility == "" {
		p.Visibility = "internal"
	}
}

// Validate checks a page.
func (p *Page) Validate() error {
	p.Normalize()
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("status: page id is required")
	}
	if p.Visibility != "public" && p.Visibility != "internal" {
		return fmt.Errorf("status: invalid visibility %q (public|internal)", p.Visibility)
	}
	if len(p.Components) == 0 {
		return fmt.Errorf("status: page %q requires at least one component", p.ID)
	}
	seen := map[string]struct{}{}
	for i := range p.Components {
		c := &p.Components[i]
		if err := c.Validate(); err != nil {
			return fmt.Errorf("status: component[%d]: %w", i, err)
		}
		if _, ok := seen[c.ID]; ok {
			return fmt.Errorf("status: duplicate component %q", c.ID)
		}
		seen[c.ID] = struct{}{}
	}
	return nil
}

// Validate checks a component.
func (c *Component) Validate() error {
	if strings.TrimSpace(c.ID) == "" {
		return fmt.Errorf("component id is required")
	}
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("component %q name is required", c.ID)
	}
	if len(c.Sources) == 0 {
		return fmt.Errorf("component %q requires at least one source", c.ID)
	}
	for _, s := range c.Sources {
		if err := s.Validate(); err != nil {
			return fmt.Errorf("component %q: %w", c.ID, err)
		}
	}
	return nil
}

// Validate checks a source.
func (s *Source) Validate() error {
	switch s.Kind {
	case "partition":
		if strings.TrimSpace(s.Partition) == "" {
			return fmt.Errorf("partition source requires a partition")
		}
	case "probe":
		if strings.TrimSpace(s.Probe) == "" {
			return fmt.Errorf("probe source requires a probe")
		}
	case "slo":
		if strings.TrimSpace(s.SLO) == "" {
			return fmt.Errorf("slo source requires an slo")
		}
	default:
		return fmt.Errorf("invalid source kind %q (partition|probe|slo)", s.Kind)
	}
	for key, state := range s.Mapping {
		if !state.Valid() {
			return fmt.Errorf("source mapping %q has invalid state %q", key, state)
		}
	}
	return nil
}

// Covers reports whether the window is active at t.
func (m *Maintenance) Covers(t time.Time) bool {
	if m == nil {
		return false
	}
	return !t.Before(m.From) && t.Before(m.To)
}

// Validate checks a maintenance window.
func (m *Maintenance) Validate() error {
	if strings.TrimSpace(m.ID) == "" {
		return fmt.Errorf("status: maintenance id is required")
	}
	if strings.TrimSpace(m.Page) == "" {
		return fmt.Errorf("status: maintenance %q requires a page", m.ID)
	}
	if !m.To.After(m.From) {
		return fmt.Errorf("status: maintenance %q window is empty", m.ID)
	}
	m.Description = SanitizeMarkdown(m.Description)
	return nil
}

var (
	rawHTMLElement = regexp.MustCompile(`(?is)<\s*(script|style|iframe|object|embed|form)[^>]*>.*?<\s*/\s*(script|style|iframe|object|embed|form)\s*>`)
	htmlTag        = regexp.MustCompile(`(?is)<\s*/?\s*[a-z][^>]*>`)
	unsafeScheme   = regexp.MustCompile(`(?i)(javascript|vbscript|data):`)
	controlChars   = regexp.MustCompile(`[\x00-\x08\x0b\x0c\x0e-\x1f]`)
)

// SanitizeMarkdown removes raw HTML, unsafe URL schemes, and control
// characters from operator-authored incident bodies before they are stored or
// served. Markdown syntax itself is preserved.
func SanitizeMarkdown(input string) string {
	out := rawHTMLElement.ReplaceAllString(input, "")
	out = htmlTag.ReplaceAllString(out, "")
	out = unsafeScheme.ReplaceAllString(out, "")
	out = controlChars.ReplaceAllString(out, "")
	return strings.TrimSpace(out)
}

// Validate checks a status update.
func (u *Update) Validate() error {
	if strings.TrimSpace(u.ID) == "" {
		return fmt.Errorf("status: update id is required")
	}
	if strings.TrimSpace(u.Page) == "" {
		return fmt.Errorf("status: update %q requires a page", u.ID)
	}
	if !u.Status.Valid() {
		return fmt.Errorf("status: update %q has invalid status %q", u.ID, u.Status)
	}
	u.Body = SanitizeMarkdown(u.Body)
	u.Incident = SanitizeMarkdown(u.Incident)
	if strings.TrimSpace(u.Body) == "" {
		return fmt.Errorf("status: update %q requires a body", u.ID)
	}
	return nil
}

func parseDur(raw string, fallback time.Duration) time.Duration {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

// DegradeDelay returns the hysteresis delay before a worse state publishes.
func (c Component) DegradeDelay() time.Duration { return parseDur(c.DegradeAfter, 2*time.Minute) }

// RecoverDelay returns the hysteresis delay before a healthier state publishes.
func (c Component) RecoverDelay() time.Duration { return parseDur(c.RecoverAfter, 5*time.Minute) }

// StaleDelay returns the staleness threshold.
func (c Component) StaleDelay() time.Duration { return parseDur(c.StaleAfter, 5*time.Minute) }
