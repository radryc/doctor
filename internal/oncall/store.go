package oncall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
	"sigs.k8s.io/yaml"
)

// Store persists schedules, overrides, and escalation policies as versioned
// documents in MonoFS with compare-and-swap semantics.
type Store struct {
	Files     alerting.FileStore
	Token     string
	Root      string
	Principal string
}

// NewStore builds an on-call store rooted at root (default /doctor/v1/oncall).
func NewStore(files alerting.FileStore, token, root string) *Store {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/oncall"
	}
	return &Store{
		Files:     files,
		Token:     token,
		Root:      "/" + root,
		Principal: "doctor-oncall",
	}
}

func (s *Store) schedulePath(tenant, partition, id string) string {
	return fmt.Sprintf("%s/schedules/%s/%s/%s.yaml", s.Root, tenant, partition, id)
}

func (s *Store) schedulesDir(tenant, partition string) string {
	return fmt.Sprintf("%s/schedules/%s/%s", s.Root, tenant, partition)
}

func (s *Store) overridePath(tenant, partition, id string) string {
	return fmt.Sprintf("%s/overrides/%s/%s/%s.yaml", s.Root, tenant, partition, id)
}

func (s *Store) overridesDir(tenant, partition string) string {
	return fmt.Sprintf("%s/overrides/%s/%s", s.Root, tenant, partition)
}

func (s *Store) escalationPath(tenant, partition, id string) string {
	return fmt.Sprintf("%s/escalations/%s/%s/%s.yaml", s.Root, tenant, partition, id)
}

func (s *Store) escalationsDir(tenant, partition string) string {
	return fmt.Sprintf("%s/escalations/%s/%s", s.Root, tenant, partition)
}

func (s *Store) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return "absent"
	}
	return versions[0].VersionID
}

// ListSchedules returns every schedule for a tenant/partition.
func (s *Store) ListSchedules(ctx context.Context, tenant, partition string) ([]Schedule, error) {
	dir := s.schedulesDir(tenant, partition)
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Schedule
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+entry.Name)
		if err != nil {
			continue
		}
		var sched Schedule
		if err := yaml.Unmarshal(data, &sched); err != nil {
			continue
		}
		sched.Normalize()
		out = append(out, sched)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// GetSchedule loads one schedule and its version token. A missing schedule
// returns (nil, "absent", nil).
func (s *Store) GetSchedule(ctx context.Context, tenant, partition, id string) (*Schedule, string, error) {
	path := s.schedulePath(tenant, partition, id)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var sched Schedule
	if err := yaml.Unmarshal(data, &sched); err != nil {
		return nil, "", fmt.Errorf("oncall: decode schedule: %w", err)
	}
	sched.Normalize()
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &sched, version, nil
}

// PutSchedule creates or replaces a schedule. expected is the CAS token read
// by the caller ("absent" for a new schedule).
func (s *Store) PutSchedule(ctx context.Context, sched Schedule, expected string) error {
	if err := sched.Validate(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if sched.CreatedAt.IsZero() {
		sched.CreatedAt = now
	}
	sched.UpdatedAt = now
	data, err := yaml.Marshal(sched)
	if err != nil {
		return err
	}
	if expected == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.schedulePath(sched.Tenant, sched.Partition, sched.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call schedule update"})
	return err
}

// DeleteSchedule removes a schedule.
func (s *Store) DeleteSchedule(ctx context.Context, tenant, partition, id string) error {
	path := s.schedulePath(tenant, partition, id)
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return nil
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call schedule delete"})
	return err
}

// ListOverrides returns every override for a tenant/partition.
func (s *Store) ListOverrides(ctx context.Context, tenant, partition string) ([]Override, error) {
	dir := s.overridesDir(tenant, partition)
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Override
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+entry.Name)
		if err != nil {
			continue
		}
		var ov Override
		if err := yaml.Unmarshal(data, &ov); err != nil {
			continue
		}
		ov.Normalize()
		out = append(out, ov)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From.Before(out[j].From) })
	return out, nil
}

// GetOverride loads one override and its version token.
func (s *Store) GetOverride(ctx context.Context, tenant, partition, id string) (*Override, string, error) {
	path := s.overridePath(tenant, partition, id)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var ov Override
	if err := yaml.Unmarshal(data, &ov); err != nil {
		return nil, "", fmt.Errorf("oncall: decode override: %w", err)
	}
	ov.Normalize()
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &ov, version, nil
}

// PutOverride creates or replaces an override. Overlapping windows for the same
// schedule are rejected at write time; the plan states that expired overrides
// are ignored, not deleted.
func (s *Store) PutOverride(ctx context.Context, ov Override, expected string) error {
	if err := ov.Validate(); err != nil {
		return err
	}
	existing, err := s.ListOverrides(ctx, ov.Tenant, ov.Partition)
	if err != nil {
		return err
	}
	for _, other := range existing {
		if other.ID == ov.ID || other.Schedule != ov.Schedule {
			continue
		}
		if ov.Overlaps(other) {
			return fmt.Errorf("%w: %q overlaps %q for schedule %q", ErrOverrideOverlap, ov.ID, other.ID, ov.Schedule)
		}
	}
	now := time.Now().UTC()
	if ov.CreatedAt.IsZero() {
		ov.CreatedAt = now
	}
	data, err := yaml.Marshal(ov)
	if err != nil {
		return err
	}
	if expected == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.overridePath(ov.Tenant, ov.Partition, ov.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call override update"})
	return err
}

// DeleteOverride removes an override.
func (s *Store) DeleteOverride(ctx context.Context, tenant, partition, id string) error {
	path := s.overridePath(tenant, partition, id)
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return nil
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call override delete"})
	return err
}

// ListEscalations returns every escalation policy for a tenant/partition.
func (s *Store) ListEscalations(ctx context.Context, tenant, partition string) ([]EscalationPolicy, error) {
	dir := s.escalationsDir(tenant, partition)
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []EscalationPolicy
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+entry.Name)
		if err != nil {
			continue
		}
		var policy EscalationPolicy
		if err := yaml.Unmarshal(data, &policy); err != nil {
			continue
		}
		policy.Normalize()
		out = append(out, policy)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// GetPolicy loads an escalation policy by id (used by the escalation engine).
func (s *Store) GetPolicy(ctx context.Context, tenant, partition, id string) (*EscalationPolicy, error) {
	policy, _, err := s.GetEscalation(ctx, tenant, partition, id)
	return policy, err
}

// GetEscalation loads one escalation policy and its version token.
func (s *Store) GetEscalation(ctx context.Context, tenant, partition, id string) (*EscalationPolicy, string, error) {
	path := s.escalationPath(tenant, partition, id)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var policy EscalationPolicy
	if err := yaml.Unmarshal(data, &policy); err != nil {
		return nil, "", fmt.Errorf("oncall: decode escalation: %w", err)
	}
	policy.Normalize()
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &policy, version, nil
}

// PutEscalation creates or replaces an escalation policy.
func (s *Store) PutEscalation(ctx context.Context, policy EscalationPolicy, expected string) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if policy.CreatedAt.IsZero() {
		policy.CreatedAt = now
	}
	policy.UpdatedAt = now
	data, err := yaml.Marshal(policy)
	if err != nil {
		return err
	}
	if expected == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.escalationPath(policy.Tenant, policy.Partition, policy.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call escalation update"})
	return err
}

// DeleteEscalation removes an escalation policy.
func (s *Store) DeleteEscalation(ctx context.Context, tenant, partition, id string) error {
	path := s.escalationPath(tenant, partition, id)
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return nil
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "on-call escalation delete"})
	return err
}
