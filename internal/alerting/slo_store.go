package alerting

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// SLOStore persists SLO definitions, status snapshots, and dismissed suggestions.
type SLOStore struct {
	Files     FileStore
	Token     string
	Root      string
	Principal string
}

// NewSLOStore builds a store rooted at root (default /doctor/v1/slo).
func NewSLOStore(files FileStore, token, root string) *SLOStore {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/slo"
	}
	return &SLOStore{Files: files, Token: token, Root: "/" + root, Principal: "doctor-sentinel"}
}

func (s *SLOStore) sloPath(tenant, partition, id string) string {
	return fmt.Sprintf("%s/%s/%s/%s.yaml", s.Root, tenant, partition, id)
}

func (s *SLOStore) statusPath(tenant, partition, id string) string {
	return fmt.Sprintf("%s/status/%s/%s/%s.json", s.Root, tenant, partition, id)
}

func (s *SLOStore) dismissedPath(tenant, partition, key string) string {
	sum := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s/dismissed/%s/%s/%s.json", s.Root, tenant, partition, hex.EncodeToString(sum[:12]))
}

// Get loads one SLO definition.
func (s *SLOStore) Get(ctx context.Context, tenant, partition, id string) (*SLO, error) {
	data, err := s.Files.ReadFile(ctx, s.sloPath(tenant, partition, id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var slo SLO
	if err := yaml.Unmarshal(data, &slo); err != nil {
		return nil, err
	}
	if slo.Tenant == "" {
		slo.Tenant = tenant
	}
	if slo.Partition == "" {
		slo.Partition = partition
	}
	if slo.ID == "" {
		slo.ID = id
	}
	if err := slo.EnsureDefaults(); err != nil {
		return nil, err
	}
	return &slo, nil
}

// Put stores one SLO definition.
func (s *SLOStore) Put(ctx context.Context, slo SLO) (*SLO, error) {
	if err := slo.EnsureDefaults(); err != nil {
		return nil, err
	}
	data, err := yaml.Marshal(slo)
	if err != nil {
		return nil, err
	}
	path := s.sloPath(slo.Tenant, slo.Partition, slo.ID)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "slo update"})
	if err != nil {
		if strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), "version") {
			return nil, doctorstore.ErrConflict
		}
		return nil, err
	}
	return &slo, nil
}

// Delete removes one SLO definition and its status snapshot.
func (s *SLOStore) Delete(ctx context.Context, tenant, partition, id string) error {
	path := s.sloPath(tenant, partition, id)
	if _, err := s.Files.ReadFile(ctx, path); err != nil {
		if isNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	version := s.latestVersion(ctx, path)
	if version == "absent" {
		return ErrNotFound
	}
	_, err := s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
		LogicalPath:       path,
		ExpectedVersionID: version,
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "slo delete"})
	if err != nil {
		return err
	}
	statusPath := s.statusPath(tenant, partition, id)
	if statusVersion := s.latestVersion(ctx, statusPath); statusVersion != "absent" {
		_, _ = s.Files.DeletePaths(ctx, s.Token, []doctorstore.PathDelete{{
			LogicalPath:       statusPath,
			ExpectedVersionID: statusVersion,
		}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "slo status delete"})
	}
	return nil
}

// List returns SLO definitions for a tenant. An empty partition lists every
// partition the tenant has.
func (s *SLOStore) List(ctx context.Context, tenant, partition string) ([]SLO, error) {
	tenants := []string{tenant}
	if tenant == "" {
		entries, err := s.Files.ListDir(ctx, s.Root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		tenants = nil
		for _, entry := range entries {
			if entry.IsDir {
				tenants = append(tenants, entry.Name)
			}
		}
	}
	var out []SLO
	for _, tenantName := range tenants {
		partitions := []string{partition}
		if partition == "" {
			entries, err := s.Files.ListDir(ctx, s.Root+"/"+tenantName)
			if err != nil {
				continue
			}
			partitions = nil
			for _, entry := range entries {
				if entry.IsDir {
					partitions = append(partitions, entry.Name)
				}
			}
		}
		for _, partitionName := range partitions {
			files, err := s.Files.ListDir(ctx, s.Root+"/"+tenantName+"/"+partitionName)
			if err != nil {
				continue
			}
			for _, entry := range files {
				if entry.IsDir || !strings.HasSuffix(entry.Name, ".yaml") {
					continue
				}
				id := strings.TrimSuffix(entry.Name, ".yaml")
				slo, err := s.Get(ctx, tenantName, partitionName, id)
				if err != nil {
					continue
				}
				out = append(out, *slo)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tenant != out[j].Tenant {
			return out[i].Tenant < out[j].Tenant
		}
		if out[i].Partition != out[j].Partition {
			return out[i].Partition < out[j].Partition
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// GetStatus loads the latest evaluation snapshot.
func (s *SLOStore) GetStatus(ctx context.Context, tenant, partition, id string) (*SLOStatus, error) {
	data, err := s.Files.ReadFile(ctx, s.statusPath(tenant, partition, id))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var status SLOStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// PutStatus writes the latest evaluation snapshot.
func (s *SLOStore) PutStatus(ctx context.Context, status SLOStatus) error {
	data, err := json.Marshal(status)
	if err != nil {
		return err
	}
	path := s.statusPath(status.Tenant, status.Partition, status.ID)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "slo status"})
	return err
}

// DismissSuggestion records that an auto-discovered SLO suggestion was hidden.
func (s *SLOStore) DismissSuggestion(ctx context.Context, tenant, partition, key string) error {
	data, err := json.Marshal(map[string]any{
		"key":         key,
		"dismissedAt": time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	path := s.dismissedPath(tenant, partition, key)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "slo suggestion dismiss"})
	return err
}

// IsDismissed reports whether a suggestion key was dismissed.
func (s *SLOStore) IsDismissed(ctx context.Context, tenant, partition, key string) bool {
	_, err := s.Files.ReadFile(ctx, s.dismissedPath(tenant, partition, key))
	return err == nil
}

func (s *SLOStore) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return "absent"
	}
	return versions[0].VersionID
}
