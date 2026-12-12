package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
	"sigs.k8s.io/yaml"
)

// Store persists pages, maintenance windows, and updates as versioned
// documents in MonoFS with compare-and-swap semantics.
type Store struct {
	Files     alerting.FileStore
	Token     string
	Root      string
	Principal string
}

// NewStore builds a status store rooted at root (default /doctor/v1/status).
func NewStore(files alerting.FileStore, token, root string) *Store {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/status"
	}
	return &Store{Files: files, Token: token, Root: "/" + root, Principal: "doctor-status"}
}

func (s *Store) pagePath(tenant, page string) string {
	return fmt.Sprintf("%s/pages/%s/%s.yaml", s.Root, tenant, page)
}

func (s *Store) pagesDir(tenant string) string {
	return fmt.Sprintf("%s/pages/%s", s.Root, tenant)
}

func (s *Store) observationDir(tenant, page string) string {
	return fmt.Sprintf("%s/observations/%s/%s", s.Root, tenant, page)
}

func (s *Store) observationPath(tenant, page, component string) string {
	return s.observationDir(tenant, page) + "/" + component + ".json"
}

func (s *Store) maintenanceDir(tenant, page string) string {
	return fmt.Sprintf("%s/maintenance/%s/%s", s.Root, tenant, page)
}

func (s *Store) maintenancePath(tenant, page, id string) string {
	return fmt.Sprintf("%s/%s.yaml", s.maintenanceDir(tenant, page), id)
}

func (s *Store) updatesDir(tenant, page string) string {
	return fmt.Sprintf("%s/updates/%s/%s", s.Root, tenant, page)
}

func (s *Store) updatePath(tenant, page, id string) string {
	return fmt.Sprintf("%s/%s.yaml", s.updatesDir(tenant, page), id)
}

func (s *Store) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return "absent"
	}
	return versions[0].VersionID
}

// ListPages returns every page for a tenant.
func (s *Store) ListPages(ctx context.Context, tenant string) ([]Page, error) {
	entries, err := s.Files.ListDir(ctx, s.pagesDir(tenant))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Page
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, s.pagesDir(tenant)+"/"+entry.Name)
		if err != nil {
			continue
		}
		var page Page
		if yaml.Unmarshal(data, &page) != nil {
			continue
		}
		page.Normalize()
		out = append(out, page)
	}
	return out, nil
}

// GetPage loads one page and its version token.
func (s *Store) GetPage(ctx context.Context, tenant, page string) (*Page, string, error) {
	path := s.pagePath(tenant, page)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var p Page
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, "", fmt.Errorf("status: decode page: %w", err)
	}
	p.Normalize()
	// Version listing can be unavailable in degraded MonoFS windows. The
	// document itself is authoritative for existence; fall back to the
	// create token so an update can still be written.
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &p, version, nil
}

// PutPage creates or replaces a page.
func (s *Store) PutPage(ctx context.Context, page Page, expected string) error {
	if err := page.Validate(); err != nil {
		return err
	}
	now := time.Now().UTC()
	if page.CreatedAt.IsZero() {
		page.CreatedAt = now
	}
	page.UpdatedAt = now
	data, err := yaml.Marshal(page)
	if err != nil {
		return err
	}
	if expected == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.pagePath(page.Tenant, page.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status page update"})
	return err
}

// DeletePage removes a page.
func (s *Store) DeletePage(ctx context.Context, tenant, page string) error {
	path := s.pagePath(tenant, page)
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return nil
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status page delete"})
	return err
}

// ListMaintenance returns every maintenance window for a page.
func (s *Store) ListMaintenance(ctx context.Context, tenant, page string) ([]Maintenance, error) {
	dir := s.maintenanceDir(tenant, page)
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Maintenance
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+entry.Name)
		if err != nil {
			continue
		}
		var m Maintenance
		if yaml.Unmarshal(data, &m) != nil {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// PutMaintenance creates or replaces a maintenance window.
func (s *Store) PutMaintenance(ctx context.Context, m Maintenance) error {
	if err := m.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	path := s.maintenancePath(m.Tenant, m.Page, m.ID)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status maintenance update"})
	return err
}

// GetObservation loads one component observation.
func (s *Store) GetObservation(ctx context.Context, tenant, page, component string) (*Observation, string, error) {
	path := s.observationPath(tenant, page, component)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var obs Observation
	if err := json.Unmarshal(data, &obs); err != nil {
		return nil, "", fmt.Errorf("status: decode observation: %w", err)
	}
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &obs, version, nil
}

// ListObservations returns every observation for a page.
func (s *Store) ListObservations(ctx context.Context, tenant, page string) ([]Observation, error) {
	entries, err := s.Files.ListDir(ctx, s.observationDir(tenant, page))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Observation
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".json") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, s.observationDir(tenant, page)+"/"+entry.Name)
		if err != nil {
			continue
		}
		var obs Observation
		if json.Unmarshal(data, &obs) != nil {
			continue
		}
		out = append(out, obs)
	}
	return out, nil
}

// PutObservation creates or replaces a component observation.
func (s *Store) PutObservation(ctx context.Context, obs Observation, expected string) error {
	if err := obs.Validate(); err != nil {
		return err
	}
	obs.Version = 1
	obs.UpdatedAt = time.Now().UTC()
	data, err := json.Marshal(obs)
	if err != nil {
		return err
	}
	if strings.TrimSpace(expected) == "" {
		expected = "absent"
	}
	path := s.observationPath(obs.Tenant, obs.Page, obs.Component)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status observation update"})
	return err
}

// ListUpdates returns every update for a page.
func (s *Store) ListUpdates(ctx context.Context, tenant, page string) ([]Update, error) {
	dir := s.updatesDir(tenant, page)
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Update
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+entry.Name)
		if err != nil {
			continue
		}
		var u Update
		if yaml.Unmarshal(data, &u) != nil {
			continue
		}
		out = append(out, u)
	}
	return out, nil
}

// GetUpdate loads one update and its version token.
func (s *Store) GetUpdate(ctx context.Context, tenant, page, id string) (*Update, string, error) {
	path := s.updatePath(tenant, page, id)
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return nil, "absent", nil
	}
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var u Update
	if err := yaml.Unmarshal(data, &u); err != nil {
		return nil, "", fmt.Errorf("status: decode update: %w", err)
	}
	return &u, version, nil
}

// PutUpdate creates or replaces an update.
func (s *Store) PutUpdate(ctx context.Context, u Update) error {
	if err := u.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(u)
	if err != nil {
		return err
	}
	path := s.updatePath(u.Tenant, u.Page, u.ID)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "status update"})
	return err
}
