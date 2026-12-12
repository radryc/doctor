package appobs

import (
	"context"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/alerting"
)

func TestProfileStore(t *testing.T) {
	store := NewProfileStore(alerting.NewMemoryStore(), "tok", "")
	ctx := context.Background()
	at := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	rec := ProfileRecord{
		ID: "p1", Tenant: "default", Partition: "payments",
		Meta: ProfileMeta{Service: "api", Type: "cpu", At: at, Version: "v1"},
	}
	if err := store.Put(ctx, rec, []byte("chunk")); err != nil {
		t.Fatal(err)
	}
	second := ProfileRecord{ID: "p2", Tenant: "default", Partition: "payments", Meta: ProfileMeta{Service: "worker", Type: "heap", At: at.Add(time.Hour)}}
	if err := store.Put(ctx, second, nil); err != nil {
		t.Fatal(err)
	}
	listed, err := store.List(ctx, "default", "payments", "", "", time.Time{}, time.Time{})
	if err != nil || len(listed) != 2 {
		t.Fatalf("listed=%d err=%v", len(listed), err)
	}
	if listed[0].ID != "p2" {
		t.Fatalf("newest first: %+v", listed)
	}
	filtered, _ := store.List(ctx, "default", "payments", "api", "cpu", time.Time{}, time.Time{})
	if len(filtered) != 1 || filtered[0].ID != "p1" {
		t.Fatalf("filtered = %+v", filtered)
	}
	services, err := store.Services(ctx, "default", "payments")
	if err != nil || len(services) != 2 {
		t.Fatalf("services = %v err=%v", services, err)
	}
	chunk, err := store.Chunk(ctx, filtered[0])
	if err != nil || string(chunk) != "chunk" {
		t.Fatalf("chunk = %q err=%v", chunk, err)
	}
	bad := ProfileRecord{Meta: ProfileMeta{Service: "", Type: "cpu"}}
	if err := store.Put(ctx, bad, nil); err == nil {
		t.Fatal("invalid meta should fail")
	}
}
