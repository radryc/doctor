package cost

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// ParseCURCSV normalizes an AWS Cost and Usage Report CSV into FOCUS-aligned
// rows. It is intentionally tolerant of missing optional columns so older CUR
// exports still import.
func ParseCURCSV(r io.Reader) ([]Row, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("cost: read CUR header: %w", err)
	}
	index := make(map[string]int, len(header))
	for i, name := range header {
		index[strings.TrimSpace(name)] = i
	}
	value := func(record []string, names ...string) string {
		for _, name := range names {
			if i, ok := index[name]; ok && i < len(record) {
				if v := strings.TrimSpace(record[i]); v != "" {
					return v
				}
			}
		}
		return ""
	}
	var rows []Row
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("cost: read CUR row: %w", err)
		}
		amount, err := strconv.ParseFloat(value(record, "lineItem/UnblendedCost", "lineItem/BlendedCost", "lineItem/NetUnblendedCost"), 64)
		if err != nil {
			continue // subtotal or malformed row
		}
		start, _ := parseCURTime(value(record, "lineItem/UsageStartDate", "bill/BillingPeriodStartDate"))
		end, _ := parseCURTime(value(record, "lineItem/UsageEndDate", "bill/BillingPeriodEndDate"))
		tags := map[string]string{}
		for name, i := range index {
			if !strings.HasPrefix(name, "resourceTags/") || i >= len(record) {
				continue
			}
			key := strings.TrimSpace(strings.TrimPrefix(name, "resourceTags/"))
			if user := strings.TrimPrefix(key, "user/"); user != key {
				key = user
			}
			if v := strings.TrimSpace(record[i]); v != "" {
				tags[key] = v
			}
		}
		rows = append(rows, Row{
			BillingAccount: value(record, "bill/BillingAccountId", "management/BillingAccountId"),
			Provider:       "aws",
			Service:        value(record, "product/ProductName", "lineItem/ProductCode"),
			ResourceID:     value(record, "lineItem/ResourceId"),
			ResourceType:   value(record, "lineItem/UsageType", "product/ProductFamily"),
			Region:         value(record, "product/region", "product/Region"),
			UsageStart:     start,
			UsageEnd:       end,
			Cost:           amount,
			Currency:       value(record, "lineItem/CurrencyCode", "pricing/Currency"),
			ChargeType:     value(record, "lineItem/LineItemType"),
			Tags:           tags,
		})
	}
	return rows, nil
}

func parseCURTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02 15:04:05", "2006-01-02"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}
