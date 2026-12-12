package access

import "testing"

var benchAllowedPartitions = []string{"diva-shared", "divb-shared", "payments", "checkout"}

var benchQueries = []string{
	"up",
	"sum(rate(http_requests_total[5m])) by (service)",
	`histogram_quantile(0.95, sum by (le) (rate(http_server_request_duration_bucket{service="api"}[5m])))`,
	`sum(rate(http_requests_total{service=~"api.*",status_code=~"5.."}[5m])) / sum(rate(http_requests_total[5m]))`,
}

func BenchmarkRewritePromQLPartitions(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, q := range benchQueries {
			if _, err := RewritePromQLPartitions(q, benchAllowedPartitions); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkRewriteMetricSelectorPartitions(b *testing.B) {
	selector := `{service="api",instance=~".*"}`
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := RewriteMetricSelectorPartitions(selector, benchAllowedPartitions); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPartitionRegex(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = partitionRegex(benchAllowedPartitions)
	}
}
