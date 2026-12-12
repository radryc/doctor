package status

import "time"

// Observations are the live inputs for one component.
type Observations struct {
	// Incident is a manual override pinned by a responder.
	Incident *State
	// Maintenance reports whether an active maintenance window covers the
	// component.
	Maintenance bool
	// SLOState is the Sentinel SLO burn state (healthy/slow_burn/fast_burn/
	// exhausted/no_data/error).
	SLOState string
	// ProbeUp reports the latest probe result (nil when there is no probe).
	ProbeUp *bool
	// PartitionState is the Guardian partition state (failing/attention/...).
	PartitionState string
	// Stale reports that every source is older than the component's
	// StaleAfter.
	Stale bool
}

// Observed tracks the published state and the hysteresis timer.
type Observed struct {
	State        State     `json:"state"`
	Since        time.Time `json:"since,omitempty"`
	Pending      State     `json:"pending,omitempty"`
	PendingSince time.Time `json:"pendingSince,omitempty"`
}

// Derive computes the public state for a component. Precedence is
// incident > maintenance > SLO burn > probe failure > partition state >
// unknown; hysteresis delays a transition until it has persisted.
func Derive(c Component, obs Observations, prev *Observed, now time.Time) (State, Observed) {
	raw := deriveRaw(c, obs)
	if prev == nil || prev.State == "" {
		return raw, Observed{State: raw, Since: now}
	}
	next := *prev
	if raw == next.State {
		next.Pending = ""
		next.PendingSince = time.Time{}
		return next.State, next
	}
	if raw != next.Pending {
		next.Pending = raw
		next.PendingSince = now
	}
	threshold := c.RecoverDelay()
	if raw.rank() > next.State.rank() {
		threshold = c.DegradeDelay()
	}
	if now.Sub(next.PendingSince) >= threshold {
		next.State = raw
		next.Since = now
		next.Pending = ""
		next.PendingSince = time.Time{}
	}
	return next.State, next
}

func deriveRaw(c Component, obs Observations) State {
	if obs.Incident != nil && *obs.Incident != "" {
		return *obs.Incident
	}
	if obs.Maintenance {
		return StateMaintenance
	}
	if obs.Stale {
		return StateUnknown
	}
	if state, ok := mappedState(c, obs.SLOState); ok {
		return state
	}
	if obs.ProbeUp != nil && !*obs.ProbeUp {
		if state, ok := mappedState(c, "fail"); ok {
			return state
		}
		return StateMajorOutage
	}
	if state, ok := mappedState(c, obs.PartitionState); ok {
		return state
	}
	return StateUnknown
}

// mappedState resolves a source value through the component's mappings.
func mappedState(c Component, key string) (State, bool) {
	if key == "" {
		return "", false
	}
	for _, source := range c.Sources {
		if state, ok := source.Mapping[key]; ok {
			return state, true
		}
	}
	return "", false
}
