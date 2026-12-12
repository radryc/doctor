package cost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	doctorstore "github.com/radryc/doctor/internal/store"
	"sigs.k8s.io/yaml"
)

// FileStore is the small storage surface the cost store needs.
type FileStore interface {
	ReadFile(ctx context.Context, logicalPath string) ([]byte, error)
	ListDir(ctx context.Context, logicalDir string) ([]doctorstore.DirEntry, error)
	UpsertPaths(ctx context.Context, token string, writes []doctorstore.PathWrite, mutation doctorstore.MutationContext) (doctorstore.BatchRevision, error)
	DeletePaths(ctx context.Context, token string, deletes []doctorstore.PathDelete, mutation doctorstore.MutationContext) (doctorstore.BatchRevision, error)
	ListVersions(ctx context.Context, token, logicalPath string) ([]doctorstore.FileVersion, error)
}

// Store persists normalized cost rows and allocation rules as versioned
// documents under /doctor/v1/cost.
type Store struct {
	Files     FileStore
	Token     string
	Root      string
	Principal string
}

// NewStore builds a cost store rooted at root (default /doctor/v1/cost).
func NewStore(files FileStore, token, root string) *Store {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/cost"
	}
	return &Store{Files: files, Token: token, Root: "/" + root, Principal: "doctor-cost"}
}

// Batch is one day of normalized rows.
type Batch struct {
	Version   int       `json:"version"`
	Tenant    string    `json:"tenant"`
	Period    string    `json:"period"` // YYYY-MM-DD
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	Rows      []Row     `json:"rows"`
}

func (s *Store) rowsPath(tenant, period string) string {
	return fmt.Sprintf("%s/%s/%s/rows.json", s.Root, safeTenant(tenant), period)
}

func (s *Store) rulesPath(tenant string) string {
	return fmt.Sprintf("%s/%s/rules.yaml", s.Root, safeTenant(tenant))
}

func safeTenant(tenant string) string {
	tenant = strings.TrimSpace(tenant)
	tenant = strings.ReplaceAll(tenant, "/", "_")
	tenant = strings.ReplaceAll(tenant, "\\", "_")
	if tenant == "" || tenant == "." || tenant == ".." {
		return "default"
	}
	return tenant
}

// PutRows stores one day of rows, merging same-day duplicates by replacing the
// source batch. Source rows are never mutated.
func (s *Store) PutRows(ctx context.Context, batch Batch) error {
	if strings.TrimSpace(batch.Tenant) == "" || strings.TrimSpace(batch.Period) == "" {
		return fmt.Errorf("cost: batch tenant and period are required")
	}
	if _, err := time.Parse("2006-01-02", batch.Period); err != nil {
		return fmt.Errorf("cost: batch period must be YYYY-MM-DD")
	}
	batch.Version = 1
	if batch.CreatedAt.IsZero() {
		batch.CreatedAt = time.Now().UTC()
	}
	data, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	path := s.rowsPath(batch.Tenant, batch.Period)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "cost batch ingest"})
	return err
}

// GetBatch loads one day.
func (s *Store) GetBatch(ctx context.Context, tenant, period string) (*Batch, error) {
	data, err := s.Files.ReadFile(ctx, s.rowsPath(tenant, period))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var batch Batch
	if err := json.Unmarshal(data, &batch); err != nil {
		return nil, fmt.Errorf("cost: decode batch: %w", err)
	}
	return &batch, nil
}

// ListDays returns the stored periods for a tenant in ascending order.
func (s *Store) ListDays(ctx context.Context, tenant string) ([]string, error) {
	entries, err := s.Files.ListDir(ctx, fmt.Sprintf("%s/%s", s.Root, safeTenant(tenant)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		if entry.IsDir && len(entry.Name) == len("2006-01-02") {
			if _, err := time.Parse("2006-01-02", entry.Name); err == nil {
				out = append(out, entry.Name)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// Rows returns rows in [from, to] (dates, inclusive).
func (s *Store) Rows(ctx context.Context, tenant string, from, to time.Time) ([]Row, []string, error) {
	days, err := s.ListDays(ctx, tenant)
	if err != nil {
		return nil, nil, err
	}
	var rows []Row
	var included []string
	for _, day := range days {
		date, _ := time.Parse("2006-01-02", day)
		if !from.IsZero() && date.Before(dayStart(from)) {
			continue
		}
		if !to.IsZero() && date.After(dayStart(to)) {
			continue
		}
		batch, err := s.GetBatch(ctx, tenant, day)
		if err != nil {
			return nil, nil, err
		}
		if batch != nil {
			rows = append(rows, batch.Rows...)
			included = append(included, day)
		}
	}
	return rows, included, nil
}

// PutRules stores the allocation rules document.
func (s *Store) PutRules(ctx context.Context, tenant string, data []byte) error {
	path := s.rulesPath(tenant)
	_, err := s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "cost allocation rules"})
	return err
}

// Rules returns the stored allocation rules for a tenant.
func (s *Store) Rules(ctx context.Context, tenant string) ([]AllocationRule, error) {
	data, err := s.Files.ReadFile(ctx, s.rulesPath(tenant))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var wrapper struct {
		Rules []AllocationRule `json:"rules" yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &wrapper); err == nil && len(wrapper.Rules) > 0 {
		return wrapper.Rules, nil
	}
	var rules []AllocationRule
	if err := yaml.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("cost: decode rules: %w", err)
	}
	return rules, nil
}

func (s *Store) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return "absent"
	}
	return versions[0].VersionID
}

func dayStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
