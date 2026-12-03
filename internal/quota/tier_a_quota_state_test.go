package quota

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	"github.com/radryc/doctor/internal/store"
	"github.com/radryc/monofs/pkg/authz/policy"
)

func TestTierASeriesSweepPerMetric(t *testing.T) {
	tracker := NewSeriesTracker(time.Hour)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tracker.now = func() time.Time { return now }
	record := segment.MetricPointRecord{MetricName: "requests_total", Attributes: map[string]string{"route": "/a"}}
	if err := tracker.Check("p", record, policy.MetricsIngestQuota{MaxSeriesPerMetric: 10}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	tracker.now = func() time.Time { return now }
	fresh := record
	fresh.Attributes = map[string]string{"route": "/b"}
	if err := tracker.Check("p", fresh, policy.MetricsIngestQuota{MaxSeriesPerMetric: 10}); err != nil {
		t.Fatal(err)
	}
	if names, series := tracker.Counts("p"); names != 1 || series != 1 {
		t.Fatalf("Counts after sweep = %d, %d", names, series)
	}
}

func TestTierALocalStateSnapshotErrors(t *testing.T) {
	ctx := context.Background()

	dir := t.TempDir()
	state, err := newLocalState(dir, "replica")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "snapshot.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := state.flush(ctx); err == nil {
		t.Fatal("flush should fail when the snapshot temp path is a directory")
	}
	_ = state.close(ctx)

	dir2 := t.TempDir()
	state2, err := newLocalState(dir2, "replica")
	if err != nil {
		t.Fatal(err)
	}
	if err := state2.file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := state2.flush(ctx); err == nil {
		t.Fatal("flush should fail on a closed journal")
	}
	_ = state2.close(ctx)
}

type tierAWalkErrCAS struct{}

func (tierAWalkErrCAS) ReadVersion(context.Context, string) ([]byte, string, error) {
	return nil, "", errors.New("read failed")
}
func (tierAWalkErrCAS) WriteCAS(context.Context, string, []byte, string) error { return nil }
func (tierAWalkErrCAS) ListDir(context.Context, string) ([]store.DirEntry, error) {
	return []store.DirEntry{{Name: "state.json"}}, nil
}

func TestTierASharedWalkAndCloseErrors(t *testing.T) {
	ctx := context.Background()
	if err := newSharedState(tierAWalkErrCAS{}, "/state", "r", 10, "closed").load(ctx); err == nil {
		t.Fatal("walk should surface read errors")
	}

	memory := newMemoryCASStore()
	memory.conflicts = 100
	state := newSharedState(memory, "/state", "r", 10, "closed")
	key := stateKey{Tenant: "t", Partition: "p", Day: "d"}
	state.reserved[key] = 5
	if err := state.close(ctx); err == nil {
		t.Fatal("close should surface adjust errors")
	}
}

func TestTierANewEngineAndBucketConfigure(t *testing.T) {
	if NewEngine(nil, 3, nil).replicas != 3 {
		t.Fatal("NewEngine should honour replicas")
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bucket := newBucket(5, 5, now)
	bucket.configure(5, 5, now.Add(time.Second))
	if bucket.limit != 5 {
		t.Fatalf("limit = %v", bucket.limit)
	}
}
