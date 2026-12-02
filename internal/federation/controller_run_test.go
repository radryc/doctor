package federation

import (
	"context"
	"testing"
	"time"
)

func TestControllerRunOnce(t *testing.T) {
	t.Parallel()

	controller, files, _ := newControllerForTest(t)
	if err := controller.Run(context.Background(), true); err != nil {
		t.Fatalf("Run once: %v", err)
	}

	// The lease is released after the once-only run, so a second controller
	// can acquire it.
	second, err := NewController(ControllerConfig{
		GuardianURL: "http://guardian", SnapshotRoot: "/doctor/v1/federation",
		Tenant: "default", MetadataTTL: time.Hour, MetadataTimeout: time.Second,
		Interval: time.Minute, Holder: "second-controller", TokenKey: "test-federation-key",
	}, files)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	second.Guardian = controller.Guardian
	second.Metadata = controller.Metadata
	if err := second.Run(context.Background(), true); err != nil {
		t.Fatalf("second Run once: %v", err)
	}
}

func TestControllerRunOnceLeaseConflictAndNil(t *testing.T) {
	t.Parallel()

	var nilController *Controller
	if err := nilController.Run(context.Background(), true); err == nil {
		t.Fatal("nil controller accepted")
	}

	controller, files, _ := newControllerForTest(t)
	if acquired, err := controller.Lease.Acquire(context.Background()); err != nil || !acquired {
		t.Fatalf("lease acquire: %v, %v", acquired, err)
	}
	defer controller.Lease.Release(context.Background())

	other, err := NewController(ControllerConfig{
		GuardianURL: "http://guardian", SnapshotRoot: "/doctor/v1/federation",
		Tenant: "default", MetadataTTL: time.Hour, MetadataTimeout: time.Second,
		Interval: time.Minute, Holder: "other-controller", TokenKey: "test-federation-key",
	}, files)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	if err := other.Run(context.Background(), true); err == nil {
		t.Fatal("second controller acquired a held lease")
	}
}

func TestControllerRunLoopStopsOnCancel(t *testing.T) {
	t.Parallel()

	controller, _, _ := newControllerForTest(t)
	controller.Config.Interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- controller.Run(ctx, false)
	}()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run loop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run loop did not stop")
	}
}
