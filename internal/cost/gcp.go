package cost

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ParseGCPCSV normalizes a Google Cloud billing export CSV into FOCUS-aligned
// rows. Labels become tags; the project ID is used as a partition fallback.
func ParseGCPCSV(r io.Reader) ([]Row, error) {
	reader := csv.NewReader(r)
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("cost: read GCP header: %w", err)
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
			return nil, fmt.Errorf("cost: read GCP row: %w", err)
		}
		amount, err := strconv.ParseFloat(value(record, "cost", "cost_at_list"), 64)
		if err != nil {
			continue
		}
		start, _ := parseCURTime(value(record, "usage_start_time"))
		end, _ := parseCURTime(value(record, "usage_end_time"))
		tags := parseGCPLabels(value(record, "labels"))
		project := value(record, "project.id", "project_id")
		if strings.TrimSpace(tags["partition"]) == "" && project != "" {
			tags["partition"] = project
		}
		rows = append(rows, Row{
			BillingAccount: value(record, "billing_account_id", "billing_account_name"),
			Provider:       "gcp",
			Service:        value(record, "service.description", "service.id"),
			ResourceID:     value(record, "sku.id", "resource.name"),
			ResourceType:   value(record, "sku.description", "resource.global_name"),
			Region:         value(record, "location.region", "location.location"),
			UsageStart:     start,
			UsageEnd:       end,
			Cost:           amount,
			Currency:       value(record, "currency", "currency_code"),
			ChargeType:     value(record, "cost_type", "credits.type"),
			Tags:           tags,
		})
	}
	return rows, nil
}

func parseGCPLabels(raw string) map[string]string {
	tags := map[string]string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return tags
	}
	// GCP exports label lists as JSON: [{"key":"a","value":"b"}].
	if strings.HasPrefix(raw, "[") {
		var entries []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal([]byte(raw), &entries); err == nil {
			for _, entry := range entries {
				if key := strings.TrimSpace(entry.Key); key != "" {
					tags[key] = strings.TrimSpace(entry.Value)
				}
			}
			return tags
		}
	}
	// Fallback: comma-separated key:value pairs.
	for _, part := range strings.Split(raw, ",") {
		if key, value, ok := strings.Cut(part, ":"); ok {
			if key = strings.TrimSpace(key); key != "" {
				tags[key] = strings.TrimSpace(value)
			}
		}
	}
	return tags
}
