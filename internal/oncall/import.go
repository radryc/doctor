package oncall

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ImportOptions configures a provider schedule import.
type ImportOptions struct {
	Provider  string // goalert|fcb|pagerduty
	BaseURL   string
	Token     string
	Tenant    string
	Partition string
	Client    *http.Client
	Timeout   time.Duration
	// Fetch is an optional override used by tests and callers that already
	// hold an export document.
	Fetch func(ctx context.Context) ([]byte, error)
}

// ImportResult is the outcome of one provider import.
type ImportResult struct {
	Provider  string     `json:"provider"`
	Schedules []Schedule `json:"schedules"`
	Skipped   []string   `json:"skipped,omitempty"`
}

func (o ImportOptions) httpClient() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return &http.Client{Timeout: timeout}
}

func (o ImportOptions) tenant() string {
	if strings.TrimSpace(o.Tenant) == "" {
		return "default"
	}
	return strings.TrimSpace(o.Tenant)
}

// Import fetches schedules from the configured provider and normalizes them to
// Strata schedules. Rotations without users are skipped and reported.
func (o ImportOptions) Import(ctx context.Context) (ImportResult, error) {
	provider := strings.ToLower(strings.TrimSpace(o.Provider))
	if provider == "" {
		return ImportResult{}, fmt.Errorf("oncall: import provider is required")
	}
	data, err := o.fetch(ctx, provider)
	if err != nil {
		return ImportResult{}, err
	}
	var schedules []Schedule
	switch provider {
	case "pagerduty":
		schedules, err = ParsePagerDutySchedules(data, o.tenant(), o.Partition)
	case "goalert":
		schedules, err = ParseGoAlertSchedules(data, o.tenant(), o.Partition)
	case "fcb":
		schedules, err = ParseFCBSchedules(data, o.tenant(), o.Partition)
	default:
		return ImportResult{}, fmt.Errorf("oncall: unsupported import provider %q", provider)
	}
	if err != nil {
		return ImportResult{}, err
	}
	result := ImportResult{Provider: provider}
	for _, schedule := range schedules {
		if err := schedule.Validate(); err != nil {
			result.Skipped = append(result.Skipped, schedule.ID+": "+err.Error())
			continue
		}
		result.Schedules = append(result.Schedules, schedule)
	}
	return result, nil
}

func (o ImportOptions) fetch(ctx context.Context, provider string) ([]byte, error) {
	if o.Fetch != nil {
		return o.Fetch(ctx)
	}
	base := strings.TrimRight(strings.TrimSpace(o.BaseURL), "/")
	if base == "" {
		return nil, fmt.Errorf("oncall: %s import requires a base URL", provider)
	}
	client := o.httpClient()
	switch provider {
	case "pagerduty":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/schedules?limit=100", nil)
		if err != nil {
			return nil, err
		}
		if o.Token != "" {
			req.Header.Set("Authorization", "Token token="+o.Token)
		}
		req.Header.Set("Accept", "application/vnd.pagerduty+json;version=2")
		return readProviderResponse(client, req, provider)
	case "goalert":
		payload, _ := json.Marshal(map[string]any{"query": goalertSchedulesQuery})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/graphql", bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if o.Token != "" {
			req.Header.Set("Authorization", "Bearer "+o.Token)
		}
		return readProviderResponse(client, req, provider)
	case "fcb":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/rotations", nil)
		if err != nil {
			return nil, err
		}
		if o.Token != "" {
			req.Header.Set("Authorization", "Bearer "+o.Token)
		}
		return readProviderResponse(client, req, provider)
	default:
		return nil, fmt.Errorf("oncall: unsupported import provider %q", provider)
	}
}

func readProviderResponse(client *http.Client, req *http.Request, provider string) ([]byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("oncall: %s import HTTP %d", provider, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	return data, nil
}

const goalertSchedulesQuery = `query { schedules(first: 200) { nodes { id name timeZone rotations { id name start shiftLength userIDs users { id name email } } } } }`

// ParsePagerDutySchedules normalizes a PagerDuty /schedules response.
func ParsePagerDutySchedules(data []byte, tenant, partition string) ([]Schedule, error) {
	var out struct {
		Schedules []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			Timezone      string `json:"time_zone"`
			ScheduleLayer []struct {
				ID                        string `json:"id"`
				Name                      string `json:"name"`
				Start                     string `json:"start"`
				RotationVirtualStart      string `json:"rotation_virtual_start"`
				RotationTurnLengthSeconds int    `json:"rotation_turn_length_seconds"`
				Users                     []struct {
					User struct {
						ID      string `json:"id"`
						Summary string `json:"summary"`
						Email   string `json:"email"`
					} `json:"user"`
				} `json:"users"`
			} `json:"schedule_layers"`
		} `json:"schedules"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("oncall: decode pagerduty schedules: %w", err)
	}
	schedules := make([]Schedule, 0, len(out.Schedules))
	for _, raw := range out.Schedules {
		schedule := Schedule{
			Version: 1, ID: strings.TrimSpace(raw.ID), Name: strings.TrimSpace(raw.Name),
			Tenant: tenant, Partition: partition, Timezone: strings.TrimSpace(raw.Timezone),
		}
		for _, layer := range raw.ScheduleLayer {
			users := make([]string, 0, len(layer.Users))
			for _, user := range layer.Users {
				if name := firstNonEmpty(user.User.Email, user.User.Summary, user.User.ID); name != "" {
					users = append(users, name)
				}
			}
			start := firstNonEmpty(layer.RotationVirtualStart, layer.Start)
			if len(users) == 0 || start == "" {
				continue
			}
			if _, err := time.Parse(time.RFC3339, start); err != nil {
				continue
			}
			duration := time.Duration(layer.RotationTurnLengthSeconds) * time.Second
			if duration <= 0 {
				duration = 7 * 24 * time.Hour
			}
			schedule.Rotations = append(schedule.Rotations, Rotation{
				ID: firstNonEmpty(layer.ID, layer.Name), Users: users,
				Start: start, Duration: duration.String(),
			})
		}
		schedules = append(schedules, schedule)
	}
	return schedules, nil
}

// ParseGoAlertSchedules normalizes a GoAlert GraphQL schedules response.
func ParseGoAlertSchedules(data []byte, tenant, partition string) ([]Schedule, error) {
	var out struct {
		Data struct {
			Schedules struct {
				Nodes []struct {
					ID        string `json:"id"`
					Name      string `json:"name"`
					TimeZone  string `json:"timeZone"`
					Rotations []struct {
						ID          string   `json:"id"`
						Name        string   `json:"name"`
						Start       string   `json:"start"`
						ShiftLength string   `json:"shiftLength"`
						UserIDs     []string `json:"userIDs"`
						Users       []struct {
							ID    string `json:"id"`
							Name  string `json:"name"`
							Email string `json:"email"`
						} `json:"users"`
					} `json:"rotations"`
				} `json:"nodes"`
			} `json:"schedules"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("oncall: decode goalert schedules: %w", err)
	}
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("oncall: goalert: %s", out.Errors[0].Message)
	}
	schedules := make([]Schedule, 0, len(out.Data.Schedules.Nodes))
	for _, raw := range out.Data.Schedules.Nodes {
		schedule := Schedule{
			Version: 1, ID: strings.TrimSpace(raw.ID), Name: strings.TrimSpace(raw.Name),
			Tenant: tenant, Partition: partition, Timezone: strings.TrimSpace(raw.TimeZone),
		}
		for _, rotation := range raw.Rotations {
			var users []string
			for _, user := range rotation.Users {
				if name := firstNonEmpty(user.Email, user.Name, user.ID); name != "" {
					users = append(users, name)
				}
			}
			if len(users) == 0 {
				for _, id := range rotation.UserIDs {
					if strings.TrimSpace(id) != "" {
						users = append(users, strings.TrimSpace(id))
					}
				}
			}
			if len(users) == 0 || strings.TrimSpace(rotation.Start) == "" {
				continue
			}
			if _, err := time.Parse(time.RFC3339, rotation.Start); err != nil {
				continue
			}
			duration, err := time.ParseDuration(rotation.ShiftLength)
			if err != nil || duration <= 0 {
				duration = 7 * 24 * time.Hour
			}
			schedule.Rotations = append(schedule.Rotations, Rotation{
				ID: firstNonEmpty(rotation.ID, rotation.Name), Users: users,
				Start: rotation.Start, Duration: duration.String(),
			})
		}
		schedules = append(schedules, schedule)
	}
	return schedules, nil
}

// ParseFCBSchedules normalizes an fcm-bridge rotation export:
// {"rotations":[{"id","name","users":["..."],"start":"RFC3339","duration":"168h"}]}.
func ParseFCBSchedules(data []byte, tenant, partition string) ([]Schedule, error) {
	var out struct {
		Rotations []struct {
			ID       string   `json:"id"`
			Name     string   `json:"name"`
			Users    []string `json:"users"`
			Start    string   `json:"start"`
			Duration string   `json:"duration"`
			Timezone string   `json:"timezone"`
		} `json:"rotations"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("oncall: decode fcb rotations: %w", err)
	}
	schedules := make([]Schedule, 0, len(out.Rotations))
	for _, raw := range out.Rotations {
		users := make([]string, 0, len(raw.Users))
		for _, user := range raw.Users {
			if strings.TrimSpace(user) != "" {
				users = append(users, strings.TrimSpace(user))
			}
		}
		if len(users) == 0 || strings.TrimSpace(raw.Start) == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339, raw.Start); err != nil {
			continue
		}
		duration, err := time.ParseDuration(raw.Duration)
		if err != nil || duration <= 0 {
			duration = 7 * 24 * time.Hour
		}
		schedules = append(schedules, Schedule{
			Version: 1, ID: strings.TrimSpace(raw.ID), Name: strings.TrimSpace(raw.Name),
			Tenant: tenant, Partition: partition, Timezone: strings.TrimSpace(raw.Timezone),
			Rotations: []Rotation{{
				ID: "rotation-1", Users: users, Start: raw.Start, Duration: duration.String(),
			}},
		})
	}
	return schedules, nil
}
