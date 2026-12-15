package cost

import (
	"strconv"
	"strings"
	"time"
)

// EffectiveRate is the latest amortized per-pool unit rate derived from cost
// rows. Atlas blends these into placement scoring when they are fresh (<48h).
type EffectiveRate struct {
	Pool                 string    `json:"pool"`
	Currency             string    `json:"currency"`
	VCPUHourlyUSD        float64   `json:"vcpuHourlyUsd"`
	MemoryGiBHourlyUSD   float64   `json:"memoryGiBHourlyUsd"`
	AccelHourlyUSD       float64   `json:"accelHourlyUsd"`
	InputPer1MTokensUSD  float64   `json:"inputPer1MTokensUsd"`
	OutputPer1MTokensUSD float64   `json:"outputPer1MTokensUsd"`
	UpdatedAt            time.Time `json:"updatedAt"`
	Source               string    `json:"source"`
}

const DoctorRateMaxAge = 48 * time.Hour

func (r EffectiveRate) Fresh(now time.Time, maxAge time.Duration) bool {
	if r.UpdatedAt.IsZero() {
		return false
	}
	if maxAge <= 0 {
		maxAge = DoctorRateMaxAge
	}
	age := now.Sub(r.UpdatedAt)
	return age >= -5*time.Minute && age <= maxAge
}

func tagFloat(tags map[string]string, keys ...string) float64 {
	for _, key := range keys {
		if raw := strings.TrimSpace(tags[key]); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil {
				return v
			}
		}
	}
	return 0
}

func tagString(tags map[string]string, keys ...string) string {
	for _, key := range keys {
		if v := strings.TrimSpace(tags[key]); v != "" {
			return v
		}
	}
	return ""
}

// EffectiveRates aggregates amortized billing rows into per-pool unit rates.
// Rows may carry atlas.pool/pool/strata.io/pool plus usage tags such as
// vcpu_hours, memory_gib_hours, accel_hours, input_tokens, output_tokens (or
// explicit *_hourly_usd tags). When allocations are provided, unmatched rows
// are attributed to their allocated partition as a fallback pool key.
func EffectiveRates(rows []Row, allocations []AllocationRule, now time.Time) map[string]EffectiveRate {
	type agg struct {
		cost         float64
		vcpuHours    float64
		memGiBHours  float64
		accelHours   float64
		inputTokens  float64
		outputTokens float64
		explicit     map[string]float64
		currency     string
		updated      time.Time
	}
	byPool := map[string]*agg{}
	record := func(pool string, row Row, amount float64) {
		if strings.TrimSpace(pool) == "" {
			return
		}
		a := byPool[pool]
		if a == nil {
			a = &agg{explicit: map[string]float64{}}
			byPool[pool] = a
		}
		a.cost += amount
		a.vcpuHours += tagFloat(row.Tags, "vcpu_hours", "cpu_hours")
		a.memGiBHours += tagFloat(row.Tags, "memory_gib_hours", "mem_gib_hours")
		a.accelHours += tagFloat(row.Tags, "accel_hours", "gpu_hours")
		a.inputTokens += tagFloat(row.Tags, "input_tokens", "prompt_tokens")
		a.outputTokens += tagFloat(row.Tags, "output_tokens", "completion_tokens")
		for _, key := range []string{"vcpu_hourly_usd", "memory_gib_hourly_usd", "accel_hourly_usd", "input_per_1m_tokens_usd", "output_per_1m_tokens_usd"} {
			if v := tagFloat(row.Tags, key); v > 0 {
				a.explicit[key] = v
			}
		}
		if a.currency == "" {
			a.currency = strings.TrimSpace(row.Currency)
		}
		ts := row.UsageEnd
		if ts.IsZero() {
			ts = row.UsageStart
		}
		if ts.After(a.updated) {
			a.updated = ts
		}
	}
	for _, row := range rows {
		pool := tagString(row.Tags, "atlas.pool", "pool", "strata.io/pool", "atlas_pool")
		if pool != "" {
			record(pool, row, row.Amount())
		}
	}
	if len(allocations) > 0 {
		// Rows without an explicit pool tag can still be attributed by the
		// allocation rules; use the partition name as a pool fallback.
		taggedRows := make([]Row, 0, len(rows))
		for _, row := range rows {
			if tagString(row.Tags, "atlas.pool", "pool", "strata.io/pool", "atlas_pool") == "" {
				taggedRows = append(taggedRows, row)
			}
		}
		if len(taggedRows) > 0 {
			allocated, _ := AllocateRows(taggedRows, allocations)
			for _, item := range allocated {
				if item.Partition != "" && item.Partition != Untagged {
					record(item.Partition, item.Row, item.Amount)
				}
			}
		}
	}
	out := make(map[string]EffectiveRate, len(byPool))
	for pool, a := range byPool {
		if a.cost == 0 {
			continue
		}
		rate := EffectiveRate{
			Pool:      pool,
			Currency:  firstNonEmpty(a.currency, "USD"),
			UpdatedAt: a.updated,
			Source:    "doctor-cost",
		}
		rate.VCPUHourlyUSD = a.explicit["vcpu_hourly_usd"]
		if rate.VCPUHourlyUSD == 0 && a.vcpuHours > 0 {
			rate.VCPUHourlyUSD = a.cost / a.vcpuHours
		}
		rate.MemoryGiBHourlyUSD = a.explicit["memory_gib_hourly_usd"]
		if rate.MemoryGiBHourlyUSD == 0 && a.memGiBHours > 0 {
			rate.MemoryGiBHourlyUSD = a.cost / a.memGiBHours
		}
		rate.AccelHourlyUSD = a.explicit["accel_hourly_usd"]
		if rate.AccelHourlyUSD == 0 && a.accelHours > 0 {
			rate.AccelHourlyUSD = a.cost / a.accelHours
		}
		rate.InputPer1MTokensUSD = a.explicit["input_per_1m_tokens_usd"]
		if rate.InputPer1MTokensUSD == 0 && a.inputTokens > 0 {
			rate.InputPer1MTokensUSD = a.cost / (a.inputTokens / 1_000_000.0)
		}
		rate.OutputPer1MTokensUSD = a.explicit["output_per_1m_tokens_usd"]
		if rate.OutputPer1MTokensUSD == 0 && a.outputTokens > 0 {
			rate.OutputPer1MTokensUSD = a.cost / (a.outputTokens / 1_000_000.0)
		}
		out[pool] = rate
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
