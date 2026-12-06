package delivery

import "testing"

func TestNormalizeSeverity(t *testing.T) {
	cases := map[string]string{
		"":            SeverityWarning,
		"critical":    SeverityCritical,
		"CRITICAL":    SeverityCritical,
		"fatal":       SeverityCritical,
		"page":        SeverityCritical,
		"warning":     SeverityWarning,
		"warn":        SeverityWarning,
		"major":       SeverityWarning,
		"info":        SeverityInfo,
		"debug":       SeverityInfo,
		"unspecified": "unspecified",
	}
	for raw, want := range cases {
		if got := NormalizeSeverity(raw); got != want {
			t.Errorf("NormalizeSeverity(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestReceiverAcceptsSeverity(t *testing.T) {
	cases := []struct {
		name       string
		severities []string
		severity   string
		want       bool
	}{
		{"empty accepts all", nil, "critical", true},
		{"critical only", []string{"critical"}, "fatal", true},
		{"critical only rejects warning", []string{"critical"}, "warning", false},
		{"non-critical accepts warning", []string{"non-critical"}, "warning", true},
		{"non-critical accepts info", []string{"non-critical"}, "debug", true},
		{"non-critical rejects critical", []string{"non-critical"}, "critical", false},
		{"warning only", []string{"warn"}, "warning", true},
		{"warning only rejects info", []string{"warning"}, "info", false},
		{"all wildcard", []string{"all"}, "critical", true},
	}
	for _, tc := range cases {
		receiver := Receiver{Severities: tc.severities}
		if got := receiver.AcceptsSeverity(tc.severity); got != tc.want {
			t.Errorf("%s: AcceptsSeverity(%q) = %t, want %t", tc.name, tc.severity, got, tc.want)
		}
	}
}
