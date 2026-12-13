package cost

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// AnomalyOptions controls seasonal cost anomaly detection.
type AnomalyOptions struct {
	// Z is the robust z-score threshold (default 3).
	Z float64
	// MinDays is the minimum number of historical days per weekday before a
	// baseline is trusted (default 3).
	MinDays int
	// Suppress lists date ranges excluded from detection (deploys, game days,
	// experiments). A range is inclusive.
	Suppress []DateRange
}

// DateRange is an inclusive day range.
type DateRange struct {
	Start string
	End   string
}

// Anomaly is one flagged day.
type Anomaly struct {
	Date      string  `json:"date"`
	Amount    float64 `json:"amount"`
	Expected  float64 `json:"expected"`
	Deviation float64 `json:"deviation"`
	Z         float64 `json:"z"`
	Weekday   string  `json:"weekday"`
}

// DetectAnomalies flags daily spend that deviates from the same weekday's
// robust baseline. Seasonal baselines matter because cloud spend follows the
// working week; a Monday is compared with Mondays, not with the weekend.
func DetectAnomalies(rows []Row, opts AnomalyOptions) ([]Anomaly, error) {
	if opts.Z <= 0 {
		opts.Z = 3
	}
	if opts.MinDays <= 0 {
		opts.MinDays = 3
	}
	ranges, err := parseRanges(opts.Suppress)
	if err != nil {
		return nil, err
	}
	byDay := map[string]float64{}
	for _, row := range rows {
		if row.UsageStart.IsZero() {
			continue
		}
		day := row.UsageStart.UTC().Format("2006-01-02")
		byDay[day] += row.Amount()
	}
	if len(byDay) == 0 {
		return nil, nil
	}
	days := make([]string, 0, len(byDay))
	for day := range byDay {
		days = append(days, day)
	}
	sort.Strings(days)

	type sample struct {
		day   string
		value float64
	}
	history := map[time.Weekday][]sample{}
	for _, day := range days {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil {
			continue
		}
		history[parsed.Weekday()] = append(history[parsed.Weekday()], sample{day: day, value: byDay[day]})
	}

	var out []Anomaly
	for _, day := range days {
		parsed, err := time.Parse("2006-01-02", day)
		if err != nil || suppressed(parsed, ranges) {
			continue
		}
		// A day must not contribute to its own baseline.
		var values []float64
		for _, item := range history[parsed.Weekday()] {
			if item.day != day {
				values = append(values, item.value)
			}
		}
		if len(values) < opts.MinDays {
			continue
		}
		baseline := append([]float64(nil), values...)
		sort.Float64s(baseline)
		median := percentile(baseline, 0.5)
		mad := 0.0
		for _, value := range baseline {
			mad += math.Abs(value - median)
		}
		mad /= float64(len(baseline))
		scale := 1.4826 * mad
		if scale == 0 {
			// Fall back to the standard deviation when every weekday sample
			// is identical (MAD collapses to zero).
			scale = stddev(baseline, median)
		}
		z := 0.0
		if scale == 0 {
			// Every same-weekday baseline sample is identical. Any difference
			// is significant; equal spend is not an anomaly.
			if byDay[day] == median {
				continue
			}
			z = math.Inf(1)
			if byDay[day] < median {
				z = math.Inf(-1)
			}
		} else {
			z = (byDay[day] - median) / scale
			if math.Abs(z) < opts.Z {
				continue
			}
		}
		out = append(out, Anomaly{
			Date: day, Amount: byDay[day], Expected: median,
			Deviation: byDay[day] - median, Z: z, Weekday: parsed.Weekday().String(),
		})
	}
	return out, nil
}

// ParseSuppressRanges parses `2026-12-01..2026-12-03,2026-12-25` values.
func ParseSuppressRanges(raw string) ([]DateRange, error) {
	var out []DateRange
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		start, end, ok := strings.Cut(part, "..")
		if !ok {
			start, end = part, part
		}
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(start)); err != nil {
			return nil, fmt.Errorf("invalid suppress start %q: %w", start, err)
		}
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(end)); err != nil {
			return nil, fmt.Errorf("invalid suppress end %q: %w", end, err)
		}
		out = append(out, DateRange{Start: strings.TrimSpace(start), End: strings.TrimSpace(end)})
	}
	return out, nil
}

func parseRanges(ranges []DateRange) ([]DateRange, error) {
	for _, r := range ranges {
		for _, value := range []string{r.Start, r.End} {
			if _, err := time.Parse("2006-01-02", value); err != nil {
				return nil, fmt.Errorf("invalid suppress date %q: %w", value, err)
			}
		}
	}
	return ranges, nil
}

func suppressed(day time.Time, ranges []DateRange) bool {
	date := day.Format("2006-01-02")
	for _, r := range ranges {
		if date >= r.Start && date <= r.End {
			return true
		}
	}
	return false
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	index := p * float64(len(sorted)-1)
	lower := int(math.Floor(index))
	upper := int(math.Ceil(index))
	if lower == upper {
		return sorted[lower]
	}
	weight := index - float64(lower)
	return sorted[lower]*(1-weight) + sorted[upper]*weight
}

func stddev(values []float64, mean float64) float64 {
	if len(values) < 2 {
		return 0
	}
	sum := 0.0
	for _, value := range values {
		delta := value - mean
		sum += delta * delta
	}
	return math.Sqrt(sum / float64(len(values)-1))
}
