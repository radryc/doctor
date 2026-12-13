package appobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/radryc/doctor/internal/alerting"
	doctorstore "github.com/radryc/doctor/internal/store"
)

// ProfileRecord is one stored profile chunk and its metadata.
type ProfileRecord struct {
	ID        string      `json:"id"`
	Tenant    string      `json:"tenant"`
	Partition string      `json:"partition,omitempty"`
	Meta      ProfileMeta `json:"meta"`
	Bytes     int         `json:"bytes"`
	CreatedAt time.Time   `json:"createdAt"`
}

// ProfileStore persists profile metadata and chunks under
// /doctor/v1/profiles/<tenant>/<partition>/<service>/<date>/.
type ProfileStore struct {
	Files     alerting.FileStore
	Token     string
	Root      string
	Principal string
}

// NewProfileStore builds a profile store.
func NewProfileStore(files alerting.FileStore, token, root string) *ProfileStore {
	root = strings.Trim(strings.TrimSpace(root), "/")
	if root == "" {
		root = "doctor/v1/profiles"
	}
	return &ProfileStore{Files: files, Token: token, Root: "/" + root, Principal: "doctor-query"}
}

func (s *ProfileStore) dir(tenant, partition, service string, at time.Time) string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", s.Root, safeSegment(tenant), safeSegment(partition), safeSegment(service), at.UTC().Format("2006-01-02"))
}

func safeSegment(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "/", "_")
	value = strings.ReplaceAll(value, "\\", "_")
	if value == "" || value == "." || value == ".." {
		return "default"
	}
	return value
}

// Put stores metadata plus an optional chunk. The chunk is stored beside the
// metadata so flame-graph queries can fetch bytes without parsing the index.
func (s *ProfileStore) Put(ctx context.Context, rec ProfileRecord, chunk []byte) error {
	if err := rec.Meta.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = fmt.Sprintf("prof-%d", time.Now().UTC().UnixNano())
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if rec.Meta.At.IsZero() {
		rec.Meta.At = rec.CreatedAt
	}
	rec.Bytes = len(chunk)
	dir := s.dir(rec.Tenant, rec.Partition, rec.Meta.Service, rec.Meta.At)
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	writes := []doctorstore.PathWrite{{
		LogicalPath:       dir + "/" + rec.ID + ".json",
		Content:           data,
		ExpectedVersionID: "absent",
	}}
	if len(chunk) > 0 {
		writes = append(writes, doctorstore.PathWrite{
			LogicalPath:       dir + "/" + rec.ID + ".pprof",
			Content:           chunk,
			ExpectedVersionID: "absent",
		})
	}
	_, err = s.Files.UpsertPaths(ctx, s.Token, writes, doctorstore.MutationContext{PrincipalID: s.Principal, Reason: "profile ingest"})
	return err
}

// List returns profile metadata for a tenant/partition, optionally filtered by
// service, type, and window.
func (s *ProfileStore) List(ctx context.Context, tenant, partition, service, typ string, from, to time.Time) ([]ProfileRecord, error) {
	root := fmt.Sprintf("%s/%s", s.Root, safeSegment(tenant))
	if strings.TrimSpace(partition) != "" {
		root += "/" + safeSegment(partition)
	}
	var out []ProfileRecord
	err := s.walk(ctx, root, 4, func(path string, data []byte) {
		if !strings.HasSuffix(path, ".json") {
			return
		}
		var rec ProfileRecord
		if json.Unmarshal(data, &rec) != nil {
			return
		}
		if service != "" && rec.Meta.Service != service {
			return
		}
		if typ != "" && rec.Meta.Type != typ {
			return
		}
		if !from.IsZero() && rec.Meta.At.Before(from) {
			return
		}
		if !to.IsZero() && rec.Meta.At.After(to) {
			return
		}
		out = append(out, rec)
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Meta.At.After(out[j].Meta.At) })
	return out, nil
}

// Services returns the distinct services seen for a tenant/partition.
func (s *ProfileStore) Services(ctx context.Context, tenant, partition string) ([]string, error) {
	root := fmt.Sprintf("%s/%s", s.Root, safeSegment(tenant))
	seen := map[string]struct{}{}
	addServices := func(dir string) {
		entries, err := s.Files.ListDir(ctx, dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir {
				seen[entry.Name] = struct{}{}
			}
		}
	}
	if strings.TrimSpace(partition) != "" {
		addServices(root + "/" + safeSegment(partition))
	} else {
		// Layout is <tenant>/<partition>/<service>/<date>. Without a partition
		// filter, descend one level so the picker lists services, not
		// partition names.
		partitions, err := s.Files.ListDir(ctx, root)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		for _, entry := range partitions {
			if entry.IsDir {
				addServices(root + "/" + entry.Name)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// ProfileSummary is the columnar aggregate used by the profiles overview.
type ProfileSummary struct {
	Service   string `json:"service"`
	Type      string `json:"type"`
	Partition string `json:"partition,omitempty"`
	Date      string `json:"date"`
	Count     int    `json:"count"`
	Bytes     int64  `json:"bytes"`
}

// Summary aggregates profile metadata into service/type/day buckets without
// loading pprof bytes, which is the columnar shape the UI needs for trends.
func (s *ProfileStore) Summary(ctx context.Context, tenant, partition string, from, to time.Time) ([]ProfileSummary, error) {
	root := fmt.Sprintf("%s/%s", s.Root, safeSegment(tenant))
	if strings.TrimSpace(partition) != "" {
		root += "/" + safeSegment(partition)
	}
	index := map[string]*ProfileSummary{}
	err := s.walk(ctx, root, 4, func(path string, data []byte) {
		if !strings.HasSuffix(path, ".json") {
			return
		}
		var rec ProfileRecord
		if json.Unmarshal(data, &rec) != nil {
			return
		}
		if !from.IsZero() && rec.Meta.At.Before(from) {
			return
		}
		if !to.IsZero() && rec.Meta.At.After(to) {
			return
		}
		key := rec.Partition + "|" + rec.Meta.Service + "|" + rec.Meta.Type + "|" + rec.Meta.At.UTC().Format("2006-01-02")
		row, ok := index[key]
		if !ok {
			row = &ProfileSummary{
				Service: rec.Meta.Service, Type: rec.Meta.Type, Partition: rec.Partition,
				Date: rec.Meta.At.UTC().Format("2006-01-02"),
			}
			index[key] = row
		}
		row.Count++
		row.Bytes += int64(rec.Bytes)
	})
	if err != nil {
		return nil, err
	}
	out := make([]ProfileSummary, 0, len(index))
	for _, row := range index {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date > out[j].Date
		}
		if out[i].Service != out[j].Service {
			return out[i].Service < out[j].Service
		}
		return out[i].Type < out[j].Type
	})
	return out, nil
}

// Chunk returns the stored pprof bytes for a record.
func (s *ProfileStore) Chunk(ctx context.Context, rec ProfileRecord) ([]byte, error) {
	dir := s.dir(rec.Tenant, rec.Partition, rec.Meta.Service, rec.Meta.At)
	return s.Files.ReadFile(ctx, dir+"/"+rec.ID+".pprof")
}

func (s *ProfileStore) walk(ctx context.Context, dir string, depth int, visit func(path string, data []byte)) error {
	entries, err := s.Files.ListDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		path := dir + "/" + entry.Name
		if entry.IsDir {
			if depth > 0 {
				_ = s.walk(ctx, path, depth-1, visit)
			}
			continue
		}
		data, err := s.Files.ReadFile(ctx, path)
		if err != nil {
			continue
		}
		visit(path, data)
	}
	return nil
}
