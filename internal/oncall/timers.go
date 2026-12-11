package oncall

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

// TimerStore persists escalation state. Load returns (nil, nil) when the
// escalation does not exist.
type TimerStore interface {
	Save(ctx context.Context, esc *Escalation) error
	Load(ctx context.Context, tenant, partition, fingerprint string) (*Escalation, error)
	ListDue(ctx context.Context, now time.Time) ([]*Escalation, error)
}

// MemoryTimerStore is an in-memory TimerStore for tests and local development.
type MemoryTimerStore struct {
	mu    sync.Mutex
	items map[string]*Escalation
}

// NewMemoryTimerStore creates an empty timer store.
func NewMemoryTimerStore() *MemoryTimerStore {
	return &MemoryTimerStore{items: map[string]*Escalation{}}
}

func memoryTimerKey(esc *Escalation) string {
	return esc.Tenant + "\x00" + esc.Partition + "\x00" + esc.PolicyID + "\x00" + esc.AlertFingerprint
}

// Save implements TimerStore.
func (m *MemoryTimerStore) Save(_ context.Context, esc *Escalation) error {
	if esc == nil {
		return fmt.Errorf("oncall: nil escalation")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *esc
	m.items[memoryTimerKey(esc)] = &cp
	return nil
}

// Load implements TimerStore. An empty partition searches every partition for
// the tenant, so provider ack callbacks need not carry it.
func (m *MemoryTimerStore) Load(_ context.Context, tenant, partition, fingerprint string) (*Escalation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, esc := range m.items {
		if esc.Tenant == tenant && (partition == "" || esc.Partition == partition) && esc.AlertFingerprint == fingerprint {
			cp := *esc
			return &cp, nil
		}
	}
	return nil, nil
}

// ListDue implements TimerStore.
func (m *MemoryTimerStore) ListDue(_ context.Context, now time.Time) ([]*Escalation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Escalation
	for _, esc := range m.items {
		if esc.State == EscalationWaiting && !esc.NextFireAt.After(now) {
			cp := *esc
			out = append(out, &cp)
		}
	}
	return out, nil
}

// MonoFSTimerStore persists escalation state in MonoFS under
// <root>/state/<tenant>/<partition>/<policy>/<fingerprint>.json.
type MonoFSTimerStore struct {
	Files alerting.FileStore
	Token string
	Root  string
}

// NewMonoFSTimerStore builds a timer store rooted at root (default
// /doctor/v1/oncall).
func NewMonoFSTimerStore(files alerting.FileStore, token, root string) *MonoFSTimerStore {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/oncall"
	}
	return &MonoFSTimerStore{Files: files, Token: token, Root: "/" + root}
}

func (s *MonoFSTimerStore) stateRoot() string { return s.Root + "/state" }

func (s *MonoFSTimerStore) path(esc *Escalation) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s.json", s.stateRoot(), esc.Tenant, esc.Partition, esc.PolicyID, esc.AlertFingerprint)
}

func (s *MonoFSTimerStore) latestVersion(ctx context.Context, logicalPath string) string {
	versions, err := s.Files.ListVersions(ctx, s.Token, logicalPath)
	if err != nil || len(versions) == 0 {
		return "absent"
	}
	return versions[0].VersionID
}

// Save implements TimerStore with CAS on the current version.
func (s *MonoFSTimerStore) Save(ctx context.Context, esc *Escalation) error {
	if esc == nil {
		return fmt.Errorf("oncall: nil escalation")
	}
	data, err := json.Marshal(esc)
	if err != nil {
		return err
	}
	path := s.path(esc)
	_, err = s.Files.UpsertPaths(ctx, s.Token, []doctorstore.PathWrite{{
		LogicalPath:       path,
		Content:           data,
		ExpectedVersionID: s.latestVersion(ctx, path),
	}}, doctorstore.MutationContext{PrincipalID: "doctor-oncall", Reason: "escalation update"})
	return err
}

// Load implements TimerStore. An empty partition searches every partition for
// the tenant.
func (s *MonoFSTimerStore) Load(ctx context.Context, tenant, partition, fingerprint string) (*Escalation, error) {
	if partition != "" {
		return s.loadInPartition(ctx, tenant, partition, fingerprint)
	}
	partitions, err := s.Files.ListDir(ctx, s.stateRoot()+"/"+tenant)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for _, p := range partitions {
		if !p.IsDir {
			continue
		}
		if esc, err := s.loadInPartition(ctx, tenant, p.Name, fingerprint); err != nil {
			return nil, err
		} else if esc != nil {
			return esc, nil
		}
	}
	return nil, nil
}

func (s *MonoFSTimerStore) loadInPartition(ctx context.Context, tenant, partition, fingerprint string) (*Escalation, error) {
	dir := fmt.Sprintf("%s/%s/%s", s.stateRoot(), tenant, partition)
	policies, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for _, p := range policies {
		if !p.IsDir {
			continue
		}
		data, err := s.Files.ReadFile(ctx, dir+"/"+p.Name+"/"+fingerprint+".json")
		if err != nil {
			continue
		}
		var esc Escalation
		if json.Unmarshal(data, &esc) == nil {
			return &esc, nil
		}
	}
	return nil, nil
}

// ListDue implements TimerStore by walking the state tree. The state volume is
// bounded by the number of active alerts, so a walk is acceptable for phase 2.
func (s *MonoFSTimerStore) ListDue(ctx context.Context, now time.Time) ([]*Escalation, error) {
	var out []*Escalation
	tenants, err := s.Files.ListDir(ctx, s.stateRoot())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	for _, tenant := range tenants {
		if !tenant.IsDir {
			continue
		}
		tenantDir := s.stateRoot() + "/" + tenant.Name
		partitions, err := s.Files.ListDir(ctx, tenantDir)
		if err != nil {
			continue
		}
		for _, partition := range partitions {
			if !partition.IsDir {
				continue
			}
			partitionDir := tenantDir + "/" + partition.Name
			policies, err := s.Files.ListDir(ctx, partitionDir)
			if err != nil {
				continue
			}
			for _, policy := range policies {
				if !policy.IsDir {
					continue
				}
				policyDir := partitionDir + "/" + policy.Name
				entries, err := s.Files.ListDir(ctx, policyDir)
				if err != nil {
					continue
				}
				for _, entry := range entries {
					if entry.IsDir || !strings.HasSuffix(entry.Name, ".json") {
						continue
					}
					data, err := s.Files.ReadFile(ctx, policyDir+"/"+entry.Name)
					if err != nil {
						continue
					}
					var esc Escalation
					if json.Unmarshal(data, &esc) != nil {
						continue
					}
					if esc.State == EscalationWaiting && !esc.NextFireAt.After(now) {
						out = append(out, &esc)
					}
				}
			}
		}
	}
	return out, nil
}
