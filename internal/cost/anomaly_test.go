package cost

import (
	"testing"
	"time"
)

func TestDetectAnomaliesUsesSameWeekday(t *testing.T) {
	// Four Mondays at $100, then one Monday at $400.
	var rows []Row
	mondays := []string{"2026-11-02", "2026-11-09", "2026-11-16", "2026-11-23", "2026-11-30"}
	for i, day := range mondays {
		parsed, _ := time.Parse("2006-01-02", day)
		amount := 100.0
		if i == len(mondays)-1 {
			amount = 400
		}
		rows = append(rows, Row{UsageStart: parsed, Cost: amount})
	}
	anomalies, err := DetectAnomalies(rows, AnomalyOptions{Z: 3, MinDays: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(anomalies) != 1 || anomalies[0].Date != "2026-11-30" || anomalies[0].Amount != 400 {
		t.Fatalf("anomalies=%+v", anomalies)
	}
}

func TestDetectAnomaliesSuppression(t *testing.T) {
	var rows []Row
	for _, day := range []string{"2026-11-02", "2026-11-09", "2026-11-16", "2026-11-23", "2026-11-30"} {
		parsed, _ := time.Parse("2006-01-02", day)
		amount := 100.0
		if day == "2026-11-30" {
			amount = 400
		}
		rows = append(rows, Row{UsageStart: parsed, Cost: amount})
	}
	anomalies, err := DetectAnomalies(rows, AnomalyOptions{
		Z: 3, MinDays: 3, Suppress: []DateRange{{Start: "2026-11-30", End: "2026-11-30"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(anomalies) != 0 {
		t.Fatalf("suppressed anomaly returned: %+v", anomalies)
	}
}

func TestParseSuppressRanges(t *testing.T) {
	ranges, err := ParseSuppressRanges("2026-12-01..2026-12-03, 2026-12-25")
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 2 || ranges[0].Start != "2026-12-01" || ranges[1].End != "2026-12-25" {
		t.Fatalf("ranges=%+v", ranges)
	}
	if _, err := ParseSuppressRanges("nope"); err == nil {
		t.Fatal("invalid range accepted")
	}
}
