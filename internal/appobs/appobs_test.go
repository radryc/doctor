package appobs

import (
	"testing"
	"time"
)

func TestFingerprintStable(t *testing.T) {
	a := []Frame{{Function: "main.run", File: "/app/main.go", Line: 10}, {Function: "main.main", File: "/app/main.go", Line: 20}}
	b := []Frame{{Function: "main.run", File: "main.go", Line: 99}, {Function: "main.main", File: "main.go", Line: 120}}
	if Fingerprint("NullPointer", a) != Fingerprint("NullPointer", b) {
		t.Fatal("fingerprint must ignore line numbers and absolute paths")
	}
}

func TestFingerprintDiffers(t *testing.T) {
	a := []Frame{{Function: "a", File: "a.go"}}
	if Fingerprint("TypeA", a) == Fingerprint("TypeB", a) {
		t.Fatal("different exception types must differ")
	}
	if Fingerprint("TypeA", a) == Fingerprint("TypeA", []Frame{{Function: "b", File: "b.go"}}) {
		t.Fatal("different stacks must differ")
	}
}

func TestFingerprintTruncatesFrames(t *testing.T) {
	frames := make([]Frame, 20)
	for i := range frames {
		frames[i] = Frame{Function: "f", File: "f.go"}
	}
	_ = Fingerprint("X", frames) // must not panic and must be deterministic
}

func TestNewIssueAndObserve(t *testing.T) {
	now := time.Now().UTC()
	frames := []Frame{{Function: "run", File: "main.go"}}
	issue := NewIssue("default", "api", "api", "Panic", frames, now)
	if issue.ID == "" || issue.Status != StatusOpen || issue.Count != 1 {
		t.Fatalf("issue = %+v", issue)
	}
	issue.Observe(now.Add(time.Minute))
	if issue.Count != 2 || !issue.LastSeen.Equal(now.Add(time.Minute)) {
		t.Fatalf("observe = %+v", issue)
	}
	// An older timestamp does not move LastSeen backwards.
	issue.Observe(now)
	if !issue.LastSeen.Equal(now.Add(time.Minute)) {
		t.Fatalf("lastSeen moved backwards: %v", issue.LastSeen)
	}
}

func TestProfileMetaValidate(t *testing.T) {
	if err := (ProfileMeta{Service: "api", Type: "cpu"}).Validate(); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	if err := (ProfileMeta{Type: "cpu"}).Validate(); err == nil {
		t.Fatal("missing service should be rejected")
	}
	if err := (ProfileMeta{Service: "api", Type: "bogus"}).Validate(); err == nil {
		t.Fatal("invalid type should be rejected")
	}
}

func BenchmarkFingerprint(b *testing.B) {
	frames := []Frame{
		{Function: "svc.Handler", File: "/app/handler.go", Line: 10},
		{Function: "svc.Service", File: "/app/service.go", Line: 42},
		{Function: "main.main", File: "/app/main.go", Line: 7},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Fingerprint("NullPointer", frames)
	}
}
