package ruler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// PromInstant returns the unwrapped Prometheus "data" object. Consumers must
// read data["result"], otherwise every real query looks empty.
func TestPromInstantUnwrapsPrometheusData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[{"metric":{"service":"doctor.query.query"},"value":[1712345678,"2"]}]}}`))
	}))
	defer server.Close()

	q := NewHTTPQuerier(server.URL, "", server.Client())
	data, partial, err := q.PromInstant(context.Background(), "up", time.Unix(1712345678, 0))
	if err != nil {
		t.Fatalf("PromInstant: %v", err)
	}
	if partial {
		t.Fatalf("partial = true, want false")
	}
	result, ok := data["result"].([]any)
	if !ok || len(result) != 1 {
		t.Fatalf("result = %#v, want one sample", data["result"])
	}
}
