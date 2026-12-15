package ingest

import (
	"strings"

	"github.com/radryc/doctor/internal/segment"
)

// filterUnscopedMetrics drops metric records that carry no canonical
// guardian_partition. The plan requires every stored metric record to carry a
// partition so the metrics ACL can scope queries; the historical behavior of
// accepting unscoped series is preserved by Service.allowUnscopedMetrics.
//
// It returns the records that may be stored and the number that were dropped.
// The input slice is not mutated.
func filterUnscopedMetrics(records []segment.MetricPointRecord) ([]segment.MetricPointRecord, []segment.MetricPointRecord) {
	if len(records) == 0 {
		return records, nil
	}
	kept := make([]segment.MetricPointRecord, 0, len(records))
	rejected := make([]segment.MetricPointRecord, 0)
	for _, record := range records {
		if strings.TrimSpace(record.Partition) == "" {
			rejected = append(rejected, record)
			continue
		}
		kept = append(kept, record)
	}
	return kept, rejected
}
