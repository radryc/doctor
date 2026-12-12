package cost

import (
	"strings"
	"testing"
)

const curCSV = `bill/BillingAccountId,lineItem/UnblendedCost,lineItem/UsageStartDate,lineItem/UsageEndDate,product/ProductName,lineItem/ResourceId,lineItem/UsageType,product/region,lineItem/CurrencyCode,lineItem/LineItemType,resourceTags/user/partition,resourceTags/namespace
123456789012,1.50,2026-01-01T00:00:00Z,2026-01-02T00:00:00Z,Amazon EC2,i-123,BoxUsage,us-east-1,USD,Usage,payments,payments
123456789012,2.25,2026-01-01T00:00:00Z,2026-01-02T00:00:00Z,Amazon S3,bucket-1,TimedStorage,us-east-1,USD,Usage,,
`

func TestParseCURCSV(t *testing.T) {
	rows, err := ParseCURCSV(strings.NewReader(curCSV))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].BillingAccount != "123456789012" || rows[0].Service != "Amazon EC2" || rows[0].Cost != 1.5 {
		t.Fatalf("row0 = %+v", rows[0])
	}
	if rows[0].Tags["partition"] != "payments" || rows[0].Tags["namespace"] != "payments" {
		t.Fatalf("tags = %+v", rows[0].Tags)
	}
	if rows[0].UsageStart.IsZero() || rows[0].UsageEnd.IsZero() {
		t.Fatalf("usage window = %v..%v", rows[0].UsageStart, rows[0].UsageEnd)
	}
	if rows[1].Tags["partition"] != "" {
		t.Fatalf("untagged tags = %+v", rows[1].Tags)
	}
}
