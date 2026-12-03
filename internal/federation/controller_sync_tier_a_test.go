package federation

import (
	"context"
	"errors"
	"testing"
	"time"
)

type tierAPlainSnapshotStore struct {
	snapshot Snapshot
	err      error
}

func (s *tierAPlainSnapshotStore) Load(context.Context) (Snapshot, error) {
	if s.err != nil {
		return Snapshot{}, s.err
	}
	return s.snapshot, nil
}

func (s *tierAPlainSnapshotStore) Save(context.Context, Snapshot, string) (string, error) {
	return "", nil
}

func TestControllerSyncBranches(t *testing.T) {
	ctx := context.Background()
	var nilController *Controller
	if err := nilController.Sync(ctx); err == nil {
		t.Fatal("nil controller should fail")
	}

	controller, _, source := newControllerForTest(t)
	controller.Guardian = nil
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("nil guardian should fail")
	}

	controller, _, source = newControllerForTest(t)
	source.err = errors.New("guardian down")
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("pusher error should fail")
	}

	controller, _, source = newControllerForTest(t)
	source.partitions = nil
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("empty partitions should fail")
	}

	controller, _, _ = newControllerForTest(t)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	controller.Guardian = &fakeGuardianSource{
		pushers:    []PusherInfo{{Name: "aws-a", Account: "1", Region: "r", Endpoint: "http://a"}},
		partitions: []PartitionInfo{{Name: "div-a", Account: "1", Region: "r"}},
	}
	controller.Metadata = &fakeMetadataSource{}
	if err := controller.Sync(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sync = %v", err)
	}

	// Dry run stops before publishing.
	controller, _, _ = newControllerForTest(t)
	controller.Config.DryRun = true
	if err := controller.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// Token encryption key is required when tokens exist.
	controller, _, _ = newControllerForTest(t)
	controller.Tokens.Key = nil
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("missing token key should fail")
	}

	// Token write failures propagate.
	controller, _, _ = newControllerForTest(t)
	controller.Tokens = &TokenBundleWriter{Key: []byte("key")}
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("token write should fail")
	}

	// Expected-version errors propagate.
	controller, _, _ = newControllerForTest(t)
	controller.Store = &tierAFakeSnapshotStore{verErr: errors.New("version failed")}
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("expected version error")
	}

	// Publish errors propagate.
	controller, _, _ = newControllerForTest(t)
	controller.Store = &tierAFakeSnapshotStore{saveErr: errors.New("save failed")}
	if err := controller.Sync(ctx); err == nil {
		t.Fatal("expected save error")
	}

	// Metadata cache save failures are logged but do not fail the sync.
	controller, _, _ = newControllerForTest(t)
	controller.Files = nil
	if err := controller.Sync(ctx); err != nil {
		t.Fatalf("cache save failure should not fail sync: %v", err)
	}
}

func TestControllerExpectedVersion(t *testing.T) {
	ctx := context.Background()

	versioned := &Controller{Store: &tierAFakeSnapshotStore{version: "v1"}}
	if version, err := versioned.expectedVersion(ctx); err != nil || version != "v1" {
		t.Fatalf("versioned = %q %v", version, err)
	}
	versioned.Store = &tierAFakeSnapshotStore{verErr: ErrSnapshotNotFound}
	if version, err := versioned.expectedVersion(ctx); err != nil || version != "absent" {
		t.Fatalf("not found = %q %v", version, err)
	}
	versioned.Store = &tierAFakeSnapshotStore{verErr: errors.New("boom")}
	if _, err := versioned.expectedVersion(ctx); err == nil {
		t.Fatal("expected version error")
	}

	plain := &Controller{Store: &tierAPlainSnapshotStore{snapshot: Snapshot{Version: "v2"}}}
	if version, err := plain.expectedVersion(ctx); err != nil || version != "v2" {
		t.Fatalf("plain = %q %v", version, err)
	}
	plain.Store = &tierAPlainSnapshotStore{err: ErrSnapshotNotFound}
	if version, err := plain.expectedVersion(ctx); err != nil || version != "absent" {
		t.Fatalf("plain not found = %q %v", version, err)
	}
	plain.Store = &tierAPlainSnapshotStore{err: errors.New("boom")}
	if _, err := plain.expectedVersion(ctx); err == nil {
		t.Fatal("expected plain load error")
	}
}

func TestControllerRenewLeaseCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	controller := &Controller{Config: ControllerConfig{LeaseTTL: time.Second}}
	controller.renewLease(ctx, func() { t.Fatal("lost callback should not run") })
}
