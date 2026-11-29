package query

import (
	"context"
	"os"
	"strings"

	"github.com/radryc/prefetcher"
)

const defaultHabitHalfLifeDays = prefetcher.DefaultHabitHalfLifeDays

type PrefetchCandidate = prefetcher.Candidate
type HabitTemplateEntry = prefetcher.HabitTemplateEntry
type HabitTransitionEntry = prefetcher.HabitTransitionEntry
type HabitModelState = prefetcher.HabitModelState
type ModelStateStore = prefetcher.ModelStateStore
type MemoryModelStateStore = prefetcher.MemoryStateStore
type DiskModelStateStore = prefetcher.DiskStateStore
type HabitEngine = prefetcher.HabitEngine

func NewMemoryModelStateStore() *MemoryModelStateStore {
	return prefetcher.NewMemoryStateStore()
}

func NewDiskModelStateStore(dir string) *DiskModelStateStore {
	return prefetcher.NewDiskStateStore(dir)
}

func NewModelStateStoreFromEnv() ModelStateStore {
	kind := strings.ToLower(strings.TrimSpace(os.Getenv("PREFETCH_MODEL_STATE_STORE")))
	dir := strings.TrimSpace(os.Getenv("PREFETCH_MODEL_STATE_DIR"))
	if (kind == "disk" || kind == "kvs" || kind == "") && dir != "" {
		return NewDiskModelStateStore(dir)
	}
	return NewMemoryModelStateStore()
}

func SaveHabitState(ctx context.Context, store ModelStateStore, key string, state *HabitModelState) (string, error) {
	return prefetcher.SaveHabitState(ctx, store, key, state)
}
