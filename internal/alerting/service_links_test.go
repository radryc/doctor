package alerting

import (
	"net/url"
	"strings"
	"testing"
)

func TestWithExploreLinks(t *testing.T) {
	service := &Service{UIBaseURL: "http://localhost:18080/"}
	alert := Alert{
		Tenant:    "default",
		Partition: "doctor",
		Labels: map[string]string{
			"service":         "doctor.query.query",
			"guardian_intent": "query",
			"guardian_asset":  "query",
		},
		Annotations: map[string]string{"doctor.logs_url": "https://example.com/custom"},
	}
	annotations := service.withExploreLinks(alert)

	if got := annotations["doctor.logs_url"]; got != "https://example.com/custom" {
		t.Fatalf("source annotation overwritten: %q", got)
	}
	for _, key := range []string{"doctor.traces_url", "doctor.metrics_url"} {
		raw := annotations[key]
		if !strings.HasPrefix(raw, "http://localhost:18080/#/") {
			t.Fatalf("%s = %q", key, raw)
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Fragment
		if !strings.Contains(query, "partition=doctor") || !strings.Contains(query, "tenant=default") {
			t.Fatalf("%s fragment = %q", key, query)
		}
	}
	if !strings.Contains(annotations["doctor.traces_url"], "service=doctor.query.query") {
		t.Fatalf("traces service filter missing: %q", annotations["doctor.traces_url"])
	}
	if !strings.Contains(annotations["doctor.metrics_url"], "intent=query") ||
		!strings.Contains(annotations["doctor.metrics_url"], "asset=query") {
		t.Fatalf("metrics scope missing: %q", annotations["doctor.metrics_url"])
	}
}

func TestWithExploreLinksSkipsWithoutPartitionOrBase(t *testing.T) {
	alert := Alert{Tenant: "default", Labels: map[string]string{}}
	if got := (&Service{UIBaseURL: "http://localhost:18080"}).withExploreLinks(alert); got != nil {
		t.Fatalf("annotations = %#v, want nil", got)
	}
	alert.Partition = "doctor"
	if got := (&Service{}).withExploreLinks(alert); got != nil {
		t.Fatalf("annotations = %#v, want nil", got)
	}
}
