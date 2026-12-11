// Package oncall resolves who is on call for a schedule at a point in time.
//
// Phase 0 is read-only: schedules, overrides, and escalation policies are
// stored as versioned documents and the resolver answers "who is on call".
// Provider adapters (GoAlert, FCB, PagerDuty) and the escalation timer engine
// are added in later phases; the resolver interface is deliberately provider
// agnostic so delivery code does not branch when they land.
package oncall

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound reports a missing schedule, override, or escalation policy.
var ErrNotFound = errors.New("oncall: not found")

// ErrOverrideOverlap reports an override whose window overlaps an existing one
// for the same schedule.
var ErrOverrideOverlap = errors.New("oncall: override overlaps an existing override")

// Schedule describes a rotation that answers "who is on call".
//
// Precedence when resolving is override > rotation > layer > fallback.
type Schedule struct {
	Version   int        `json:"version"`
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Tenant    string     `json:"tenant,omitempty"`
	Partition string     `json:"partition,omitempty"`
	Timezone  string     `json:"timezone,omitempty"`
	Teams     []string   `json:"teams,omitempty"`
	Rotations []Rotation `json:"rotations,omitempty"`
	Layers    []Layer    `json:"layers,omitempty"`
	CreatedAt time.Time  `json:"createdAt,omitempty"`
	UpdatedAt time.Time  `json:"updatedAt,omitempty"`
}

// Rotation cycles through users for a fixed shift length. The first user
// starts at Start and each user covers Duration before handing off.
type Rotation struct {
	ID       string   `json:"id"`
	Users    []string `json:"users"`
	Start    string   `json:"start"`    // RFC3339, e.g. 2026-12-01T00:00:00Z
	Duration string   `json:"duration"` // e.g. 168h
	Handoff  string   `json:"handoff,omitempty"`
}

// Layer is an optional follow-the-sun layer. It behaves like a rotation and is
// consulted only when no rotation covers the requested time.
type Layer struct {
	ID       string   `json:"id,omitempty"`
	Users    []string `json:"users,omitempty"`
	Start    string   `json:"start,omitempty"`
	Duration string   `json:"duration,omitempty"`
}

// Override replaces the rotation for one user over a window.
type Override struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Tenant    string    `json:"tenant,omitempty"`
	Partition string    `json:"partition,omitempty"`
	Schedule  string    `json:"schedule"`
	User      string    `json:"user"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Reason    string    `json:"reason"`
	CreatedBy string    `json:"createdBy"`
	CreatedAt time.Time `json:"createdAt,omitempty"`
}

// EscalationPolicy pages a sequence of targets until the alert is acknowledged.
type EscalationPolicy struct {
	Version   int       `json:"version"`
	ID        string    `json:"id"`
	Tenant    string    `json:"tenant,omitempty"`
	Partition string    `json:"partition,omitempty"`
	Match     Match     `json:"match"`
	Steps     []Step    `json:"steps"`
	Repeat    string    `json:"repeat,omitempty"` // e.g. 15m
	Until     string    `json:"until,omitempty"`  // e.g. acknowledged
	CreatedAt time.Time `json:"createdAt,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

// Match selects the alerts a policy applies to.
type Match struct {
	Severity string            `json:"severity,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// Step is one rung of an escalation policy.
type Step struct {
	Delay  string `json:"delay"` // e.g. 0m, 10m
	Target Target `json:"target"`
}

// Target is a delivery destination: a schedule, a named user, or a channel.
type Target struct {
	Schedule string   `json:"schedule,omitempty"`
	User     string   `json:"user,omitempty"`
	Channel  string   `json:"channel,omitempty"`
	Notify   []string `json:"notify,omitempty"`
	// Runbook optionally dispatches a Guardian runbook when the step fires.
	Runbook string `json:"runbook,omitempty"`
}

// Normalize applies defaults shared by every schedule read or written.
func (s *Schedule) Normalize() {
	if s.Version == 0 {
		s.Version = 1
	}
	if strings.TrimSpace(s.Timezone) == "" {
		s.Timezone = "UTC"
	}
}

// Validate rejects schedules that cannot be evaluated.
func (s *Schedule) Validate() error {
	s.Normalize()
	if strings.TrimSpace(s.ID) == "" {
		return fmt.Errorf("oncall: schedule id is required")
	}
	if len(s.Rotations) == 0 && len(s.Layers) == 0 {
		return fmt.Errorf("oncall: schedule %q requires at least one rotation or layer", s.ID)
	}
	for i := range s.Rotations {
		if err := s.Rotations[i].validate(); err != nil {
			return fmt.Errorf("oncall: rotation %d: %w", i, err)
		}
	}
	for i := range s.Layers {
		if err := layerAsRotation(s.Layers[i]).validate(); err != nil {
			return fmt.Errorf("oncall: layer %d: %w", i, err)
		}
	}
	if _, err := time.LoadLocation(s.Timezone); err != nil {
		return fmt.Errorf("oncall: schedule %q timezone %q: %w", s.ID, s.Timezone, err)
	}
	return nil
}

func (r Rotation) validate() error {
	if len(r.Users) == 0 {
		return fmt.Errorf("rotation %q has no users", r.ID)
	}
	start, err := parseStart(r.Start)
	if err != nil {
		return fmt.Errorf("rotation %q start: %w", r.ID, err)
	}
	if start.IsZero() {
		return fmt.Errorf("rotation %q start is required", r.ID)
	}
	dur, err := time.ParseDuration(r.Duration)
	if err != nil || dur <= 0 {
		return fmt.Errorf("rotation %q duration %q is invalid", r.ID, r.Duration)
	}
	return nil
}

// Normalize applies defaults to an override.
func (o *Override) Normalize() {
	if o.Version == 0 {
		o.Version = 1
	}
}

// Validate rejects override windows that cannot be evaluated.
func (o *Override) Validate() error {
	o.Normalize()
	if strings.TrimSpace(o.ID) == "" {
		return fmt.Errorf("oncall: override id is required")
	}
	if strings.TrimSpace(o.Schedule) == "" {
		return fmt.Errorf("oncall: override %q requires a schedule", o.ID)
	}
	if strings.TrimSpace(o.User) == "" {
		return fmt.Errorf("oncall: override %q requires a user", o.ID)
	}
	if o.From.IsZero() || o.To.IsZero() {
		return fmt.Errorf("oncall: override %q requires from and to", o.ID)
	}
	if !o.To.After(o.From) {
		return fmt.Errorf("oncall: override %q window %s..%s is empty", o.ID, o.From, o.To)
	}
	if strings.TrimSpace(o.Reason) == "" {
		return fmt.Errorf("oncall: override %q requires a reason", o.ID)
	}
	return nil
}

// Overlaps reports whether two override windows share any instant.
func (o *Override) Overlaps(other Override) bool {
	return o.From.Before(other.To) && other.From.Before(o.To)
}

// Normalize applies defaults to an escalation policy.
func (e *EscalationPolicy) Normalize() {
	if e.Version == 0 {
		e.Version = 1
	}
	if strings.TrimSpace(e.Until) == "" {
		e.Until = "acknowledged"
	}
}

// Validate rejects escalation policies that cannot be evaluated.
func (e *EscalationPolicy) Validate() error {
	e.Normalize()
	if strings.TrimSpace(e.ID) == "" {
		return fmt.Errorf("oncall: escalation id is required")
	}
	if len(e.Steps) == 0 {
		return fmt.Errorf("oncall: escalation %q requires at least one step", e.ID)
	}
	for i, step := range e.Steps {
		if strings.TrimSpace(step.Delay) != "" {
			if _, err := time.ParseDuration(step.Delay); err != nil {
				return fmt.Errorf("oncall: escalation %q step %d delay %q: %w", e.ID, i, step.Delay, err)
			}
		}
		if step.Target.Schedule == "" && step.Target.User == "" && step.Target.Channel == "" && step.Target.Runbook == "" {
			return fmt.Errorf("oncall: escalation %q step %d has an empty target", e.ID, i)
		}
	}
	if strings.TrimSpace(e.Repeat) != "" {
		if _, err := time.ParseDuration(e.Repeat); err != nil {
			return fmt.Errorf("oncall: escalation %q repeat %q: %w", e.ID, e.Repeat, err)
		}
	}
	return nil
}

func layerAsRotation(l Layer) Rotation {
	return Rotation{ID: l.ID, Users: l.Users, Start: l.Start, Duration: l.Duration}
}

// parseStart parses an RFC3339 start. An empty string is not an error; it
// returns the zero time so callers can report "start is required".
func parseStart(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, raw)
}
