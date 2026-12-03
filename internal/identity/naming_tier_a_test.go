package identity

import (
	"strings"
	"testing"
)

func TestSplitServiceNameRejectsBlankSegments(t *testing.T) {
	for _, name := range []string{"doctor..query", ".query.query", "doctor.query.", " ,  ,  "} {
		if _, _, _, ok := SplitServiceName(name); ok {
			t.Fatalf("SplitServiceName(%q) accepted non-canonical name", name)
		}
	}
	if _, _, _, ok := SplitServiceName("doctor.query.query"); !ok {
		t.Fatal("SplitServiceName rejected canonical name")
	}
	if IsCanonicalServiceName("doctor.query") {
		t.Fatal("two-segment name reported canonical")
	}
	if !IsCanonicalServiceName(" doctor.query.query ") {
		t.Fatal("canonical name with surrounding spaces rejected")
	}
}

func TestCanonicalServiceNameTrimsAndSkipsBlanks(t *testing.T) {
	if got := CanonicalServiceName(" doctor ", " ", " query "); got != "doctor.query" {
		t.Fatalf("CanonicalServiceName = %q, want doctor.query", got)
	}
}

func TestCanonicalServiceNameFallsBackToServicePrefix(t *testing.T) {
	// A part consisting only of separators makes the truncated prefix empty.
	dots := strings.Repeat(".", MaxServiceNameLength+10)
	got := CanonicalServiceName(dots, "", "")
	if len(got) > MaxServiceNameLength {
		t.Fatalf("length = %d, want <= %d", len(got), MaxServiceNameLength)
	}
	if !strings.HasPrefix(got, "service.") {
		t.Fatalf("CanonicalServiceName = %q, want service.<hash>", got)
	}
}
