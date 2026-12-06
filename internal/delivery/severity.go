package delivery

import "strings"

// Canonical severity buckets used by receiver filters.
const (
	SeverityCritical = "critical"
	SeverityWarning  = "warning"
	SeverityInfo     = "info"
)

// NormalizeSeverity maps the severity spellings used by Doctor's sources,
// Alertmanager, CloudWatch, GCP and incidents onto three buckets. An empty
// severity is treated as a warning, matching Sentinel's default.
func NormalizeSeverity(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "fatal", "page", "paging", "emergency", "alert":
		return SeverityCritical
	case "warning", "warn", "major":
		return SeverityWarning
	case "info", "informational", "notice", "debug", "low":
		return SeverityInfo
	case "":
		return SeverityWarning
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// IsCriticalSeverity reports whether a severity belongs to the critical bucket.
func IsCriticalSeverity(raw string) bool {
	return NormalizeSeverity(raw) == SeverityCritical
}

// AcceptsSeverity reports whether a receiver is allowed to deliver a message
// with the given severity. An empty filter accepts everything.
func (r Receiver) AcceptsSeverity(raw string) bool {
	if len(r.Severities) == 0 {
		return true
	}
	severity := NormalizeSeverity(raw)
	for _, candidate := range r.Severities {
		switch strings.ToLower(strings.TrimSpace(candidate)) {
		case "", "all", "*":
			return true
		case "non-critical", "noncritical":
			if severity != SeverityCritical {
				return true
			}
		default:
			if NormalizeSeverity(candidate) == severity {
				return true
			}
		}
	}
	return false
}
