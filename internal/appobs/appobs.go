// Package appobs implements application-observability primitives: exception
// fingerprinting, the error-issue model, and profile metadata for Doctor's
// profiling/RUM/error-tracking work.
package appobs

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"
)

// Frame is one stack frame.
type Frame struct {
	Function string `json:"function,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
}

// Status is an error-issue lifecycle state.
type Status string

const (
	StatusOpen     Status = "open"
	StatusResolved Status = "resolved"
	StatusIgnored  Status = "ignored"
)

// Issue is a grouped exception.
type Issue struct {
	ID          string     `json:"id"`
	Tenant      string     `json:"tenant"`
	Partition   string     `json:"partition,omitempty"`
	Service     string     `json:"service,omitempty"`
	Type        string     `json:"type"`
	Fingerprint string     `json:"fingerprint"`
	FirstSeen   time.Time  `json:"firstSeen"`
	LastSeen    time.Time  `json:"lastSeen"`
	Count       int64      `json:"count"`
	Status      Status     `json:"status"`
	Owner       string     `json:"owner,omitempty"`
	Assignee    string     `json:"assignee,omitempty"`
	Release     string     `json:"release,omitempty"`
	ResolvedAt  *time.Time `json:"resolvedAt,omitempty"`
	Regression  bool       `json:"regression,omitempty"`
}

// Fingerprint hashes the exception type and the first frames. Line numbers are
// ignored so a code shift does not split an issue, and paths are reduced to
// their basename so absolute/relative spellings agree.
func Fingerprint(exceptionType string, frames []Frame) string {
	var builder strings.Builder
	builder.WriteString(strings.TrimSpace(exceptionType))
	builder.WriteByte('\n')
	limit := len(frames)
	if limit > 8 {
		limit = 8
	}
	for i := 0; i < limit; i++ {
		builder.WriteString(normalizeFile(frames[i].File))
		builder.WriteByte(':')
		builder.WriteString(strings.TrimSpace(frames[i].Function))
		builder.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return hex.EncodeToString(sum[:16])
}

func normalizeFile(path string) string {
	return filepath.Base(strings.TrimSpace(path))
}

// NewIssue creates a grouped issue for an exception event.
func NewIssue(tenant, partition, service, exceptionType string, frames []Frame, at time.Time) Issue {
	fp := Fingerprint(exceptionType, frames)
	return Issue{
		ID: "err_" + fp, Tenant: tenant, Partition: partition, Service: service,
		Type: strings.TrimSpace(exceptionType), Fingerprint: fp,
		FirstSeen: at, LastSeen: at, Count: 1, Status: StatusOpen,
	}
}

// Observe records another occurrence. An occurrence after a resolve reopens
// the issue and marks it as a regression.
func (i *Issue) Observe(at time.Time) {
	i.Count++
	if at.After(i.LastSeen) {
		i.LastSeen = at
	}
	if i.Status == StatusResolved && i.ResolvedAt != nil && at.After(*i.ResolvedAt) {
		i.Status = StatusOpen
		i.Regression = true
		i.ResolvedAt = nil
	}
}

// Resolve marks the issue resolved at t.
func (i *Issue) Resolve(at time.Time) {
	i.Status = StatusResolved
	i.ResolvedAt = &at
}

// Ignore marks the issue ignored.
func (i *Issue) Ignore() {
	i.Status = StatusIgnored
	i.ResolvedAt = nil
}

// ProfileMeta identifies a profile sample.
type ProfileMeta struct {
	Service   string    `json:"service"`
	Version   string    `json:"version,omitempty"`
	Pod       string    `json:"pod,omitempty"`
	Type      string    `json:"type"` // cpu|heap|goroutine|block|mutex
	ChunkPath string    `json:"chunkPath,omitempty"`
	At        time.Time `json:"at"`
	Retention string    `json:"retention,omitempty"`
}

// Validate checks profile metadata.
func (m ProfileMeta) Validate() error {
	if strings.TrimSpace(m.Service) == "" {
		return errString("appobs: profile service is required")
	}
	switch strings.TrimSpace(m.Type) {
	case "cpu", "heap", "goroutine", "block", "mutex":
	default:
		return errString("appobs: invalid profile type " + m.Type)
	}
	return nil
}

type errString string

func (e errString) Error() string { return string(e) }
