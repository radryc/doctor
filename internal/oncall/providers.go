package oncall

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ProviderOptions configures an external on-call provider adapter.
type ProviderOptions struct {
	BaseURL string
	Token   string
	Client  *http.Client
	Timeout time.Duration
	// Fallback is consulted when the provider is unavailable. The returned
	// Resolution is marked Degraded so the caller can raise a config alert.
	Fallback Resolver
}

func (o ProviderOptions) httpClient() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

// fallback returns the fallback resolution marked degraded, or the original
// error when no fallback is configured.
func (o ProviderOptions) fallback(ctx context.Context, req Request, cause error) (Resolution, error) {
	if o.Fallback == nil {
		return Resolution{}, cause
	}
	res, err := o.Fallback.Resolve(ctx, req)
	if err != nil {
		return Resolution{}, cause
	}
	res.Degraded = true
	res.Detail = cause.Error()
	return res, nil
}

func atOrNow(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now().UTC()
	}
	return at.UTC()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// GoAlertResolver resolves the current on-call user via GoAlert's GraphQL API.
type GoAlertResolver struct {
	Options ProviderOptions
}

// Name implements Resolver.
func (r *GoAlertResolver) Name() string { return "goalert" }

const goalertOnCallQuery = `query($id: ID!) { schedule(id: $id) { onCallUsers { id name email } } }`

// Resolve implements Resolver.
func (r *GoAlertResolver) Resolve(ctx context.Context, req Request) (Resolution, error) {
	base := strings.TrimSpace(r.Options.BaseURL)
	if base == "" {
		return r.Options.fallback(ctx, req, fmt.Errorf("goalert: base URL is required"))
	}
	payload, err := json.Marshal(map[string]any{
		"query":     goalertOnCallQuery,
		"variables": map[string]any{"id": req.Schedule},
	})
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/api/graphql", bytes.NewReader(payload))
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if r.Options.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+r.Options.Token)
	}
	resp, err := r.Options.httpClient().Do(httpReq)
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return r.Options.fallback(ctx, req, fmt.Errorf("goalert: HTTP %d", resp.StatusCode))
	}
	var out struct {
		Data struct {
			Schedule struct {
				OnCallUsers []struct {
					ID    string `json:"id"`
					Name  string `json:"name"`
					Email string `json:"email"`
				} `json:"onCallUsers"`
			} `json:"schedule"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	if len(out.Errors) > 0 {
		return r.Options.fallback(ctx, req, fmt.Errorf("goalert: %s", out.Errors[0].Message))
	}
	users := out.Data.Schedule.OnCallUsers
	if len(users) == 0 {
		return r.Options.fallback(ctx, req, fmt.Errorf("goalert: no on-call user for schedule %q", req.Schedule))
	}
	user := firstNonEmpty(users[0].Email, users[0].Name, users[0].ID)
	return Resolution{
		Tenant: req.Tenant, Partition: req.Partition, Schedule: req.Schedule,
		User: user, Source: "goalert", At: atOrNow(req.At),
	}, nil
}

// FCBResolver resolves the current on-call user via the FCB (fcm-bridge)
// rotation API. The expected response is {"user":"..."} or {"users":["..."]}.
type FCBResolver struct {
	Options ProviderOptions
}

// Name implements Resolver.
func (r *FCBResolver) Name() string { return "fcb" }

// Resolve implements Resolver.
func (r *FCBResolver) Resolve(ctx context.Context, req Request) (Resolution, error) {
	base := strings.TrimSpace(r.Options.BaseURL)
	if base == "" {
		return r.Options.fallback(ctx, req, fmt.Errorf("fcb: base URL is required"))
	}
	endpoint := strings.TrimRight(base, "/") + "/v1/rotation/" + url.PathEscape(req.Schedule) + "/oncall"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	if r.Options.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+r.Options.Token)
	}
	resp, err := r.Options.httpClient().Do(httpReq)
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return r.Options.fallback(ctx, req, fmt.Errorf("fcb: HTTP %d", resp.StatusCode))
	}
	var out struct {
		User  string   `json:"user"`
		Users []string `json:"users"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	user := out.User
	if strings.TrimSpace(user) == "" && len(out.Users) > 0 {
		user = out.Users[0]
	}
	if strings.TrimSpace(user) == "" {
		return r.Options.fallback(ctx, req, fmt.Errorf("fcb: no on-call user for schedule %q", req.Schedule))
	}
	return Resolution{
		Tenant: req.Tenant, Partition: req.Partition, Schedule: req.Schedule,
		User: user, Source: "fcb", At: atOrNow(req.At),
	}, nil
}

// PagerDutyResolver resolves the current on-call user via the PagerDuty REST API.
type PagerDutyResolver struct {
	Options ProviderOptions
}

// Name implements Resolver.
func (r *PagerDutyResolver) Name() string { return "pagerduty" }

// Resolve implements Resolver.
func (r *PagerDutyResolver) Resolve(ctx context.Context, req Request) (Resolution, error) {
	base := strings.TrimSpace(r.Options.BaseURL)
	if base == "" {
		base = "https://api.pagerduty.com"
	}
	endpoint := strings.TrimRight(base, "/") + "/oncalls?earliest=true&schedule_ids%5B%5D=" + url.QueryEscape(req.Schedule)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	if r.Options.Token != "" {
		httpReq.Header.Set("Authorization", "Token token="+r.Options.Token)
	}
	httpReq.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
	resp, err := r.Options.httpClient().Do(httpReq)
	if err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return r.Options.fallback(ctx, req, fmt.Errorf("pagerduty: HTTP %d", resp.StatusCode))
	}
	var out struct {
		OnCalls []struct {
			User struct {
				ID      string `json:"id"`
				Summary string `json:"summary"`
				Email   string `json:"email"`
			} `json:"user"`
		} `json:"oncalls"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return r.Options.fallback(ctx, req, err)
	}
	if len(out.OnCalls) == 0 {
		return r.Options.fallback(ctx, req, fmt.Errorf("pagerduty: no on-call user for schedule %q", req.Schedule))
	}
	u := out.OnCalls[0].User
	user := firstNonEmpty(u.Email, u.Summary, u.ID)
	return Resolution{
		Tenant: req.Tenant, Partition: req.Partition, Schedule: req.Schedule,
		User: user, Source: "pagerduty", At: atOrNow(req.At),
	}, nil
}
