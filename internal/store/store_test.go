package store

import (
	"strings"
	"testing"
)

func TestNormalizeLogicalPath(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":                       "/",
		"/":                      "/",
		"foo":                    "/foo",
		"foo/bar":                "/foo/bar",
		"/foo//bar":              "/foo/bar",
		"/foo/../bar":            "/bar",
		"/foo/bar/":              "/foo/bar",
		"../escape":              "/../escape",
		"/partitions/demo/./x":   "/partitions/demo/x",
		"//double//slash//path/": "/double/slash/path",
	}
	for in, want := range tests {
		if got := NormalizeLogicalPath(in); got != want {
			t.Fatalf("NormalizeLogicalPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestContentHash(t *testing.T) {
	t.Parallel()

	if got, want := ContentHash(nil), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"; got != want {
		t.Fatalf("ContentHash(nil) = %q, want %q", got, want)
	}
	first := ContentHash([]byte("hello"))
	second := ContentHash([]byte("hello"))
	if first != second || len(first) != 64 {
		t.Fatalf("ContentHash = %q / %q", first, second)
	}
	if ContentHash([]byte("hello")) == ContentHash([]byte("world")) {
		t.Fatal("ContentHash collided for different content")
	}
}

func TestNewIDs(t *testing.T) {
	t.Parallel()

	versionIDs := make(map[string]struct{}, 100)
	batchIDs := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		versionID := NewVersionID()
		if !strings.HasPrefix(versionID, "ver_") {
			t.Fatalf("version id %q lacks ver_ prefix", versionID)
		}
		if _, ok := versionIDs[versionID]; ok {
			t.Fatalf("duplicate version id %q", versionID)
		}
		versionIDs[versionID] = struct{}{}

		batchID := NewBatchRevisionID()
		if !strings.HasPrefix(batchID, "batch_") {
			t.Fatalf("batch id %q lacks batch_ prefix", batchID)
		}
		if _, ok := batchIDs[batchID]; ok {
			t.Fatalf("duplicate batch id %q", batchID)
		}
		batchIDs[batchID] = struct{}{}
	}
}

func TestRandomHex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   int
		want int
	}{
		{0, 12},
		{-1, 12},
		{1, 2},
		{8, 16},
	}
	for _, tt := range tests {
		got := randomHex(tt.in)
		if len(got) != tt.want {
			t.Fatalf("randomHex(%d) length = %d, want %d", tt.in, len(got), tt.want)
		}
		if strings.ToLower(got) != got {
			t.Fatalf("randomHex(%d) = %q, want lowercase hex", tt.in, got)
		}
	}
}
