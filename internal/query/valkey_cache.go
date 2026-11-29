package query

import (
	"bufio"
	"context"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/radryc/prefetcher"
)

const (
	metricCacheTierL2         = prefetcher.TierL2
	defaultValkeyL2MaxEntryKB = 512
)

// valkeyL2Cache delegates RESP2 Valkey caching to standalone github.com/radryc/prefetcher.
type valkeyL2Cache struct {
	addr          string
	password      string
	timeout       time.Duration
	maxEntryBytes int

	once  sync.Once
	inner *prefetcher.ValkeyCache
}

func parseValkeyAddress(rawURL, fallbackPass string) (addr, password string, err error) {
	return prefetcher.ParseValkeyAddress(rawURL, fallbackPass)
}

func newValkeyL2CacheFromEnv() *valkeyL2Cache {
	rawURL := strings.TrimSpace(os.Getenv("PREFETCH_CACHE_L2_URL"))
	if rawURL == "" {
		return nil
	}
	addr, pass, err := parseValkeyAddress(rawURL, os.Getenv("PREFETCH_CACHE_L2_PASSWORD"))
	if err != nil {
		return nil
	}
	maxEntryKB := envIntDefault("PREFETCH_CACHE_L1_MAX_ENTRY_KB", defaultValkeyL2MaxEntryKB)
	if maxEntryKB <= 0 {
		maxEntryKB = defaultValkeyL2MaxEntryKB
	}
	return &valkeyL2Cache{
		addr:          addr,
		password:      pass,
		maxEntryBytes: maxEntryKB * 1024,
	}
}

func (c *valkeyL2Cache) client() *prefetcher.ValkeyCache {
	if c == nil {
		return nil
	}
	c.once.Do(func() {
		if c.inner == nil && c.addr != "" {
			vc, err := prefetcher.NewValkeyCache(c.addr, c.password, c.maxEntryBytes, doctorPrefetchObserver{})
			if err == nil {
				if c.timeout > 0 {
					vc.Timeout = c.timeout
				}
				c.inner = vc
			}
		}
	})
	return c.inner
}

func (c *valkeyL2Cache) Ping(ctx context.Context) (time.Duration, error) {
	return c.client().Ping(ctx)
}

func (c *valkeyL2Cache) Get(ctx context.Context, key string) (*CachedMetricResult, time.Duration, bool, error) {
	return c.client().Get(ctx, key)
}

func (c *valkeyL2Cache) Set(ctx context.Context, key string, entry *CachedMetricResult, ttl time.Duration) error {
	return c.client().Set(ctx, key, entry, ttl)
}

func (c *valkeyL2Cache) TierStats(ctx context.Context) CacheTierStats {
	return c.client().TierStats(ctx)
}

func readRESPValue(r *bufio.Reader) (any, error) {
	return prefetcher.ReadRESPValue(r)
}
