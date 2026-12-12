package appobs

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
)

// Store persists error issues as JSON documents under
// /doctor/v1/errors/<tenant>/<partition>/<id>.json.
type Store struct {
	Files     alerting.FileStore
	Token     string
	Root      string
	Principal string
}

// NewStore builds an error-issue store.
func NewStore(files alerting.FileStore, token, root string) *Store {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/errors"
	}
	return &Store{Files: files, Token: token, Root: "/" + root, Principal: "doctor-query"}
}

func (s *Store) dir(tenant, partition string) string {
	return fmt.Sprintf("%s/%s/%s", s.Root, safe(tenant), safe(partition))
}

func (s *Store) path(tenant, partition, id string) string {
	return s.dir(tenant, partition) + "/" + safe(id) + ".json"
}

func safe(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	if value == "" || value == "." || value == ".." {
		return "default"
	}
	return value
}

// Get loads one issue and its CAS token.
func (s *Store) Get(ctx context.Context, tenant, partition, id string) (*Issue, string, error) {
	path := s.path(tenant, partition, id)
	data, err := s.Files.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "absent", nil
		}
		return nil, "", err
	}
	var issue Issue
	if err := json.Unmarshal(data, &issue); err != nil {
		return nil, "", fmt.Errorf("appobs: decode issue: %w", err)
	}
	version := s.latestVersion(ctx, path)
	if strings.TrimSpace(version) == "" {
		version = "absent"
	}
	return &issue, version, nil
}

// List returns every issue for a tenant/partition, optionally filtered by
// service and status.
func (s *Store) List(ctx context.Context, tenant, partition, service, status string) ([]Issue, error) {
	entries, err := s.Files.ListDir(ctx, s.dir(tenant, partition))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Issue
	for _, entry := range entries {
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".json") {
			continue
		}
		data, err := s.Files.ReadFile(ctx, s.dir(tenant, partition)+"/"+entry.Name)
		if err != nil {
			continue
		}
		var issue Issue
		if json.Unmarshal(data, &issue) != nil {
			continue
		}
		if strings.TrimSpace(service) != "" && issue.Service != service {
			continue
		}
		if strings.TrimSpace(status) != "" && !strings.EqualFold(string(issue.Status), status) {
			continue
		}
		out = append(out, issue)
	}
	return out, nil
}

// Put creates or replaces an issue.
func (s *Store) Put(ctx context.Context, issue Issue, expected string) error {
	if strings.TrimSpace(issue.ID) == "" {
		return fmt.Errorf("appobs: issue id is required")
	}
	data, err := json.Marshal(issue)
	if err != nil {
		return err
	}
	if strings.TrimSpace(expected) == "" {
		expected = "absent"
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       s.path(issue.Tenant, issue.Partition, issue.ID),
		Content:           data,
		ExpectedVersionID: expected,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "error issue update"})
	return err
}

// Observe merges one occurrence into the stored issue (or creates it).
func (s *Store) Observe(ctx context.Context, tenant, partition, service, exceptionType string, frames []Frame, at time.Time) (Issue, error) {
	fp := Fingerprint(exceptionType, frames)
	id := "err_" + fp
	existing, version, err := s.Get(ctx, tenant, partition, id)
	if err != nil {
		return Issue{}, err
	}
	if existing == nil {
		issue := NewIssue(tenant, partition, service, exceptionType, frames, at)
		return issue, s.Put(ctx, issue, "absent")
	}
	existing.Observe(at)
	return *existing, s.Put(ctx, *existing, version)
}

func (s *Store) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return ""
	}
	return versions[0].VersionID
}
