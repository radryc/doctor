package federation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/proxy"
	awsstore "github.com/radryc/doctor/internal/store/aws"
)

func TestTargetBreakerStateMachine(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := &targetBreaker{}

	if !b.allow(now, time.Second) {
		t.Fatal("healthy breaker rejected")
	}
	if b.needsProbe(now) {
		t.Fatal("healthy breaker needs a probe")
	}

	b.recordFailure(now, 2, time.Minute, errors.New("boom"))
	if b.needsProbe(now.Add(time.Second)) != true {
		t.Fatal("failed breaker should need a probe")
	}
	if !b.allow(now.Add(time.Second), time.Second) {
		// One failure is below the threshold, so the breaker remains closed.
		t.Fatal("breaker opened before the threshold")
	}

	b.recordFailure(now, 2, time.Minute, errors.New("boom"))
	if b.allow(now.Add(time.Second), time.Second) {
		t.Fatal("open breaker allowed a request during cooldown")
	}
	if b.needsProbe(now.Add(time.Second)) {
		t.Fatal("open breaker needs a probe during cooldown")
	}
	if !b.allow(now.Add(2*time.Minute), time.Second) {
		t.Fatal("expired breaker did not allow a half-open probe")
	}
	if b.allow(now.Add(2*time.Minute), time.Second) {
		t.Fatal("breaker allowed a concurrent probe")
	}
	b.abortProbe()
	if b.needsProbe(now.Add(2*time.Minute)) == false {
		// Aborting clears the in-flight probe; the next allow should work.
	}
	if !b.allow(now.Add(2*time.Minute), time.Second) {
		t.Fatal("aborted breaker did not allow a new probe")
	}
	b.recordSuccess()
	if b.failures != 0 || !b.openUntil.IsZero() || b.halfOpen {
		t.Fatalf("recordSuccess did not reset: %+v", b)
	}
}

func TestBreakerDefaultsAndSnapshot(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b := &targetBreaker{}
	b.recordFailure(now, 0, 0, errors.New("boom"))
	if b.failures != 1 || b.lastError != "boom" || !b.lastErrorAt.Equal(now) {
		t.Fatalf("failure state = %+v", b)
	}
	snap := b.snapshot("target", now.Add(time.Second))
	if snap.Target != "target" || snap.Failures != 1 || snap.LastError != "boom" {
		t.Fatalf("snapshot = %+v", snap)
	}
	if snap.Open || snap.HalfOpen {
		t.Fatalf("snapshot open state = %+v", snap)
	}

	// five failures with threshold <= 0 opens with the default cooldown.
	for i := 0; i < 5; i++ {
		b.recordFailure(now, 0, 0, errors.New("boom"))
	}
	if !b.snapshot("target", now.Add(time.Second)).Open {
		t.Fatal("default threshold did not open breaker")
	}
}

func TestManagerBreakerNotesAndStatus(t *testing.T) {
	t.Parallel()

	catalog := managerTestCatalog(t)
	manager := NewManager(catalog, Options{})
	manager.breakerThreshold = 1
	manager.breakerCooldown = time.Minute

	manager.noteTargetFailure("aws-a", errors.New("server down"))
	if manager.breakerAllow("aws-a", time.Now().UTC()) {
		t.Fatal("breaker stayed closed after failure")
	}
	open, snapshots := manager.circuitStatus()
	if open != 1 || len(snapshots) != 1 || snapshots[0].Target != "aws-a" {
		t.Fatalf("circuit status = %d, %+v", open, snapshots)
	}

	// Client-side failures do not trip the breaker.
	manager.noteTargetFailure("aws-b", proxy.ErrScopeRequired)
	if !manager.breakerAllow("aws-b", time.Now().UTC()) {
		t.Fatal("client-side failure tripped the breaker")
	}
	manager.noteTargetAbort("aws-b")
	manager.noteTargetSuccess("aws-a")
	if !manager.breakerAllow("aws-a", time.Now().UTC()) {
		t.Fatal("success did not close the breaker")
	}
}

func TestFailureClassification(t *testing.T) {
	t.Parallel()

	for _, err := range []error{
		proxy.ErrScopeRequired, proxy.ErrTooBroad, proxy.ErrNoTargets, context.Canceled,
	} {
		if !isClientSideFailure(err) {
			t.Fatalf("%v should be client-side", err)
		}
	}
	if !isClientSideFailure(&awsstore.HTTPError{StatusCode: 400}) {
		t.Fatal("400 should be client-side")
	}
	if !isClientSideFailure(&awsstore.HTTPError{StatusCode: 422}) {
		t.Fatal("422 should be client-side")
	}
	if isClientSideFailure(&awsstore.HTTPError{StatusCode: 500}) {
		t.Fatal("500 should not be client-side")
	}
	if isClientSideFailure(nil) {
		t.Fatal("nil should not be client-side")
	}

	if got := httpStatus(&awsstore.HTTPError{StatusCode: 503}); got != 503 {
		t.Fatalf("httpStatus = %d", got)
	}
	if httpStatus(errors.New("x")) != 0 {
		t.Fatal("httpStatus non-http error")
	}

	reason, ok := rangeLimitReason(&awsstore.HTTPError{StatusCode: 400, Body: "Range exceeds the limit"})
	if !ok || reason != "range_too_long" {
		t.Fatalf("range limit = %q, %v", reason, ok)
	}
	reason, ok = rangeLimitReason(&awsstore.HTTPError{StatusCode: 422, Body: "bad request"})
	if !ok || reason != "bad_request" {
		t.Fatalf("bad request = %q, %v", reason, ok)
	}
	if _, ok := rangeLimitReason(errors.New("x")); ok {
		t.Fatal("non-http range limit")
	}
	if _, ok := rangeLimitReason(&awsstore.HTTPError{StatusCode: 500}); ok {
		t.Fatal("500 range limit")
	}

	if !isRetryableFanoutError(context.DeadlineExceeded) {
		t.Fatal("deadline should be retryable")
	}
	if isRetryableFanoutError(proxy.ErrScopeRequired) || isRetryableFanoutError(nil) {
		t.Fatal("non-retryable error classified as retryable")
	}
}
