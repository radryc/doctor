package oncall

import (
	"context"
	"fmt"
	"time"
)

// Request asks who is on call for a schedule at a time.
type Request struct {
	Tenant    string
	Partition string
	Schedule  string
	At        time.Time
}

// Resolution is the answer to a Request. Source is one of static, override,
// rotation, layer, or fallback. An empty User with source "fallback" means no
// rotation covered the time and the caller should page the partition fallback.
type Resolution struct {
	Tenant    string    `json:"tenant"`
	Partition string    `json:"partition"`
	Schedule  string    `json:"schedule,omitempty"`
	User      string    `json:"user,omitempty"`
	Rotation  string    `json:"rotation,omitempty"`
	Override  string    `json:"override,omitempty"`
	Source    string    `json:"source"`
	At        time.Time `json:"at"`
	// Degraded is true when an external provider failed and the answer came
	// from the fallback. The caller should raise a config alert.
	Degraded bool   `json:"degraded,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Resolver resolves who is on call. Providers implement the same interface so
// delivery code does not branch when native scheduling lands.
type Resolver interface {
	// Name reports the provider name (static, schedule, goalert, ...).
	Name() string
	// Resolve returns the current target for a request.
	Resolve(ctx context.Context, req Request) (Resolution, error)
}

// StaticResolver preserves today's receiver behaviour: there is no schedule,
// and the caller pages the configured target.
type StaticResolver struct {
	User     string
	Receiver string
}

// Name implements Resolver.
func (s *StaticResolver) Name() string { return "static" }

// Resolve implements Resolver.
func (s *StaticResolver) Resolve(_ context.Context, req Request) (Resolution, error) {
	at := req.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	return Resolution{
		Tenant:    req.Tenant,
		Partition: req.Partition,
		Schedule:  req.Schedule,
		User:      s.User,
		Source:    "static",
		At:        at,
	}, nil
}

// ScheduleResolver resolves against schedules stored by Store.
type ScheduleResolver struct {
	Store *Store
}

// Name implements Resolver.
func (r *ScheduleResolver) Name() string { return "schedule" }

// Resolve implements Resolver with precedence override > rotation > layer >
// fallback.
func (r *ScheduleResolver) Resolve(ctx context.Context, req Request) (Resolution, error) {
	at := req.At
	if at.IsZero() {
		at = time.Now().UTC()
	}
	at = at.UTC()

	sched, _, err := r.Store.GetSchedule(ctx, req.Tenant, req.Partition, req.Schedule)
	if err != nil {
		return Resolution{}, err
	}
	if sched == nil {
		return Resolution{}, fmt.Errorf("%w: schedule %q", ErrNotFound, req.Schedule)
	}

	base := Resolution{
		Tenant:    req.Tenant,
		Partition: req.Partition,
		Schedule:  sched.ID,
		At:        at,
	}

	overrides, err := r.Store.ListOverrides(ctx, req.Tenant, req.Partition)
	if err != nil {
		return Resolution{}, err
	}
	for i := range overrides {
		ov := overrides[i]
		if ov.Schedule == sched.ID && !at.Before(ov.From) && at.Before(ov.To) {
			base.User = ov.User
			base.Override = ov.ID
			base.Source = "override"
			return base, nil
		}
	}

	for _, rot := range sched.Rotations {
		if user, ok := rotationUser(rot, at); ok {
			base.User = user
			base.Rotation = rot.ID
			base.Source = "rotation"
			return base, nil
		}
	}

	for _, layer := range sched.Layers {
		if user, ok := rotationUser(layerAsRotation(layer), at); ok {
			base.User = user
			base.Rotation = layer.ID
			base.Source = "layer"
			return base, nil
		}
	}

	base.Source = "fallback"
	return base, nil
}

// rotationUser returns the user covering at for a rotation. Durations are
// evaluated in absolute time (UTC), so daylight-saving transitions do not
// change which shift is active; the schedule timezone is applied only when
// rendering handoff boundaries.
func rotationUser(rot Rotation, at time.Time) (string, bool) {
	if len(rot.Users) == 0 {
		return "", false
	}
	start, err := parseStart(rot.Start)
	if err != nil || start.IsZero() {
		return "", false
	}
	dur, err := time.ParseDuration(rot.Duration)
	if err != nil || dur <= 0 {
		return "", false
	}
	if at.Before(start) {
		return "", false
	}
	idx := int(at.Sub(start)/dur) % len(rot.Users)
	return rot.Users[idx], true
}

// ResolverConfig carries the settings the provider adapters need.
type ResolverConfig struct {
	StaticUser string
	GoAlert    ProviderOptions
	FCB        ProviderOptions
	PagerDuty  ProviderOptions
}

// NewResolver selects a resolver for the configured provider. Phase 0 supports
// static and schedule; phase 1 adds the external provider adapters.
func NewResolver(provider string, store *Store, cfg ResolverConfig) (Resolver, error) {
	switch provider {
	case "", "static":
		return &StaticResolver{User: cfg.StaticUser}, nil
	case "schedule", "native":
		if store == nil {
			return nil, fmt.Errorf("oncall: schedule provider requires a store")
		}
		return &ScheduleResolver{Store: store}, nil
	case "goalert":
		return &GoAlertResolver{Options: cfg.GoAlert}, nil
	case "fcb":
		return &FCBResolver{Options: cfg.FCB}, nil
	case "pagerduty":
		return &PagerDutyResolver{Options: cfg.PagerDuty}, nil
	default:
		return nil, fmt.Errorf("oncall: provider %q is not implemented (static|schedule|goalert|fcb|pagerduty)", provider)
	}
}
