package oncall

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// EscalationState is the lifecycle of one alert moving through a policy.
type EscalationState string

const (
	// EscalationWaiting is an active escalation with a pending step timer.
	EscalationWaiting EscalationState = "waiting"
	// EscalationAcknowledged is stopped by an ack.
	EscalationAcknowledged EscalationState = "acknowledged"
	// EscalationResolved is stopped by resolution.
	EscalationResolved EscalationState = "resolved"
	// EscalationSilenced is stopped by a silence.
	EscalationSilenced EscalationState = "silenced"
	// EscalationExhausted ran every step and every allowed repeat.
	EscalationExhausted EscalationState = "exhausted"
)

// Escalation is the durable state of one alert in a policy.
type Escalation struct {
	Version          int               `json:"version"`
	Tenant           string            `json:"tenant"`
	Partition        string            `json:"partition"`
	PolicyID         string            `json:"policyId"`
	AlertFingerprint string            `json:"alertFingerprint"`
	Severity         string            `json:"severity,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	State            EscalationState   `json:"state"`
	Step             int               `json:"step"`
	StepAttempt      int               `json:"stepAttempt"`
	Repeats          int               `json:"repeats"`
	NextFireAt       time.Time         `json:"nextFireAt,omitempty"`
	FiredAt          []time.Time       `json:"firedAt,omitempty"`
	AckBy            string            `json:"ackBy,omitempty"`
	CreatedAt        time.Time         `json:"createdAt"`
	UpdatedAt        time.Time         `json:"updatedAt"`
}

// AlertRef identifies an alert that starts an escalation.
type AlertRef struct {
	Tenant      string
	Partition   string
	Fingerprint string
	Severity    string
	Labels      map[string]string
}

// PageRequest is one notification the pager must deliver. Step and StepAttempt
// form the idempotency key: channels may de-duplicate a re-delivery of the same
// step after a crash (at-least-once contract).
type PageRequest struct {
	Tenant           string
	Partition        string
	PolicyID         string
	AlertFingerprint string
	Severity         string
	Labels           map[string]string
	Step             int
	StepAttempt      int
	Target           Target
	ResolvedUser     string
}

// Pager delivers one escalation notification.
type Pager interface {
	Page(ctx context.Context, req PageRequest) error
}

// PagerFunc adapts a function to Pager.
type PagerFunc func(ctx context.Context, req PageRequest) error

// Page implements Pager.
func (f PagerFunc) Page(ctx context.Context, req PageRequest) error { return f(ctx, req) }

// RunbookRequest asks the Guardian runbook service to start a run.
type RunbookRequest struct {
	Tenant           string
	Partition        string
	PolicyID         string
	AlertFingerprint string
	Step             int
	StepAttempt      int
	Runbook          string
	Parameters       map[string]string
}

// RunbookDispatcher starts a Guardian runbook from an escalation step.
type RunbookDispatcher interface {
	DispatchRunbook(ctx context.Context, req RunbookRequest) error
}

// RunbookDispatcherFunc adapts a function to RunbookDispatcher.
type RunbookDispatcherFunc func(ctx context.Context, req RunbookRequest) error

// DispatchRunbook implements RunbookDispatcher.
func (f RunbookDispatcherFunc) DispatchRunbook(ctx context.Context, req RunbookRequest) error {
	return f(ctx, req)
}

// Engine advances escalations through policies using durable step timers.
type Engine struct {
	Timers     TimerStore
	Policies   *Store
	Pager      Pager
	Resolver   Resolver
	Runbook    RunbookDispatcher
	Now        func() time.Time
	MaxRepeats int
	Logger     *log.Logger
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) logger() *log.Logger {
	if e.Logger != nil {
		return e.Logger
	}
	return log.Default()
}

func (e *Engine) maxRepeats() int {
	if e.MaxRepeats > 0 {
		return e.MaxRepeats
	}
	return 10
}

// Start creates an escalation for an alert and schedules the first step.
func (e *Engine) Start(ctx context.Context, policy EscalationPolicy, alert AlertRef) (*Escalation, error) {
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(alert.Fingerprint) == "" {
		return nil, fmt.Errorf("oncall: alert fingerprint is required")
	}
	if e.Timers == nil {
		return nil, fmt.Errorf("oncall: engine has no timer store")
	}
	now := e.now()
	esc := &Escalation{
		Version:          1,
		Tenant:           alert.Tenant,
		Partition:        alert.Partition,
		PolicyID:         policy.ID,
		AlertFingerprint: alert.Fingerprint,
		Severity:         alert.Severity,
		Labels:           alert.Labels,
		State:            EscalationWaiting,
		Step:             0,
		NextFireAt:       now.Add(delayOf(policy.Steps[0])),
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := e.Timers.Save(ctx, esc); err != nil {
		return nil, err
	}
	return esc, nil
}

// Scan fires every due escalation step and returns the number fired.
func (e *Engine) Scan(ctx context.Context) (int, error) {
	if e.Timers == nil {
		return 0, nil
	}
	now := e.now()
	due, err := e.Timers.ListDue(ctx, now)
	if err != nil {
		return 0, err
	}
	fired := 0
	for _, esc := range due {
		if esc.State != EscalationWaiting || esc.NextFireAt.After(now) {
			continue
		}
		if e.Policies == nil {
			continue
		}
		policy, err := e.Policies.GetPolicy(ctx, esc.Tenant, esc.Partition, esc.PolicyID)
		if err != nil || policy == nil {
			e.logger().Printf("oncall: escalation %s/%s/%s: policy %q unavailable: %v",
				esc.Tenant, esc.Partition, esc.AlertFingerprint, esc.PolicyID, err)
			continue
		}
		if esc.Step >= len(policy.Steps) {
			esc.State = EscalationExhausted
			esc.UpdatedAt = now
			_ = e.Timers.Save(ctx, esc)
			continue
		}
		step := policy.Steps[esc.Step]
		req := PageRequest{
			Tenant:           esc.Tenant,
			Partition:        esc.Partition,
			PolicyID:         esc.PolicyID,
			AlertFingerprint: esc.AlertFingerprint,
			Severity:         esc.Severity,
			Labels:           esc.Labels,
			Step:             esc.Step,
			StepAttempt:      esc.StepAttempt + 1,
			Target:           step.Target,
		}
		if step.Target.Schedule != "" && e.Resolver != nil {
			if res, rerr := e.Resolver.Resolve(ctx, Request{
				Tenant: esc.Tenant, Partition: esc.Partition, Schedule: step.Target.Schedule, At: now,
			}); rerr == nil {
				req.ResolvedUser = res.User
			}
		}
		if e.Pager != nil {
			if err := e.Pager.Page(ctx, req); err != nil {
				e.logger().Printf("oncall: page failed for %s/%s/%d: %v",
					esc.Partition, esc.AlertFingerprint, esc.Step, err)
				continue // retry on the next scan (at-least-once)
			}
		}
		if step.Target.Runbook != "" && e.Runbook != nil {
			params := map[string]string{
				"partition":   esc.Partition,
				"fingerprint": esc.AlertFingerprint,
				"policy":      esc.PolicyID,
				"severity":    esc.Severity,
				"step":        fmt.Sprintf("%d", esc.Step),
			}
			for key, value := range esc.Labels {
				if key != "" && value != "" {
					params["label."+key] = value
				}
			}
			if err := e.Runbook.DispatchRunbook(ctx, RunbookRequest{
				Tenant: esc.Tenant, Partition: esc.Partition, PolicyID: esc.PolicyID,
				AlertFingerprint: esc.AlertFingerprint, Step: esc.Step,
				StepAttempt: esc.StepAttempt + 1, Runbook: step.Target.Runbook,
				Parameters: params,
			}); err != nil {
				e.logger().Printf("oncall: runbook dispatch failed for %s/%s/%d (%s): %v",
					esc.Partition, esc.AlertFingerprint, esc.Step, step.Target.Runbook, err)
				continue // retry on the next scan (at-least-once)
			}
		}
		esc.StepAttempt++
		esc.FiredAt = append(esc.FiredAt, now)
		esc.UpdatedAt = now
		if esc.Step+1 < len(policy.Steps) {
			esc.Step++
			esc.StepAttempt = 0
			// Delays are absolute offsets from the escalation start (0m, 10m,
			// 20m ...), so a late scan catches up rather than drifting.
			esc.NextFireAt = esc.CreatedAt.Add(delayOf(policy.Steps[esc.Step]))
		} else if strings.TrimSpace(policy.Repeat) != "" && esc.Repeats < e.maxRepeats() {
			esc.Repeats++
			esc.Step = 0
			esc.StepAttempt = 0
			esc.NextFireAt = now.Add(durationOrZero(policy.Repeat))
		} else {
			esc.State = EscalationExhausted
		}
		if err := e.Timers.Save(ctx, esc); err != nil {
			e.logger().Printf("oncall: save escalation %s/%s: %v", esc.Partition, esc.AlertFingerprint, err)
			continue
		}
		fired++
	}
	return fired, nil
}

// Ack stops an escalation. It is idempotent.
func (e *Engine) Ack(ctx context.Context, tenant, partition, fingerprint, actor string) error {
	return e.stop(ctx, tenant, partition, fingerprint, EscalationAcknowledged, actor)
}

// Resolve stops an escalation on resolution.
func (e *Engine) Resolve(ctx context.Context, tenant, partition, fingerprint string) error {
	return e.stop(ctx, tenant, partition, fingerprint, EscalationResolved, "")
}

// Silence stops an escalation while retaining state.
func (e *Engine) Silence(ctx context.Context, tenant, partition, fingerprint string) error {
	return e.stop(ctx, tenant, partition, fingerprint, EscalationSilenced, "")
}

func (e *Engine) stop(ctx context.Context, tenant, partition, fingerprint string, state EscalationState, actor string) error {
	if e.Timers == nil {
		return fmt.Errorf("oncall: engine has no timer store")
	}
	esc, err := e.Timers.Load(ctx, tenant, partition, fingerprint)
	if err != nil {
		return err
	}
	if esc == nil {
		return fmt.Errorf("%w: escalation %q", ErrNotFound, fingerprint)
	}
	if esc.State != EscalationWaiting {
		return nil // already stopped: ack/resolve are idempotent
	}
	esc.State = state
	esc.AckBy = actor
	esc.NextFireAt = time.Time{}
	esc.UpdatedAt = e.now()
	return e.Timers.Save(ctx, esc)
}

func delayOf(step Step) time.Duration {
	return durationOrZero(step.Delay)
}

func durationOrZero(raw string) time.Duration {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil || d < 0 {
		return 0
	}
	return d
}
