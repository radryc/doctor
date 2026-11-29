package telemetry

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/buildinfo"
	"go.opentelemetry.io/otel/attribute"
	apilog "go.opentelemetry.io/otel/log"
)

func TestNormalizeEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"collector:4317", "collector:4317"},
		{"http://collector:4317", "collector:4317"},
		{"https://collector.example.com:443", "collector.example.com:443"},
		{"  http://collector:4317  ", "collector:4317"},
		{"grpc://collector:4317", "grpc://collector:4317"},
	}
	for _, tt := range tests {
		if got := normalizeEndpoint(tt.in); got != tt.want {
			t.Fatalf("normalizeEndpoint(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSeverityText(t *testing.T) {
	t.Parallel()

	tests := map[apilog.Severity]string{
		apilog.SeverityFatal: "FATAL",
		apilog.SeverityError: "ERROR",
		apilog.SeverityWarn:  "WARN",
		apilog.SeverityInfo:  "INFO",
		apilog.SeverityDebug: "INFO",
	}
	for severity, want := range tests {
		if got := severityText(severity); got != want {
			t.Fatalf("severityText(%v) = %q, want %q", severity, got, want)
		}
	}
}

func TestBuildResourceAttributes(t *testing.T) {
	originalVersion, originalCommit, originalBuild := buildinfo.Version, buildinfo.Commit, buildinfo.BuildTime
	t.Cleanup(func() {
		buildinfo.Version, buildinfo.Commit, buildinfo.BuildTime = originalVersion, originalCommit, originalBuild
	})

	buildinfo.Version = "1.2.3"
	buildinfo.Commit = "abc123"
	buildinfo.BuildTime = "2026-11-29T10:00:00Z"

	attrs := buildResourceAttributes(Config{
		ServiceName: "doctor-test",
		Component:   "doctor",
		InstanceID:  "instance-1",
		Partition:   "part-a",
	})
	assertAttr(t, attrs, "service.name", "doctor-test")
	assertAttr(t, attrs, "guardian.component", "doctor")
	assertAttr(t, attrs, "service.version", "1.2.3")
	assertAttr(t, attrs, "vcs.revision", "abc123")
	assertAttr(t, attrs, "build.date", "2026-11-29T10:00:00Z")
	assertAttr(t, attrs, "service.instance.id", "instance-1")
	assertAttr(t, attrs, "guardian.partition", "part-a")

	// "unknown" revisions are omitted.
	buildinfo.Commit = "unknown"
	attrs = buildResourceAttributes(Config{ServiceName: "doctor-test", Component: "doctor"})
	for _, attr := range attrs {
		if string(attr.Key) == "vcs.revision" {
			t.Fatalf("unknown revision was emitted: %v", attrs)
		}
	}
}

func assertAttr(t *testing.T, attrs []attribute.KeyValue, key, want string) {
	t.Helper()
	for _, attr := range attrs {
		if string(attr.Key) == key {
			if attr.Value.AsString() != want {
				t.Fatalf("attribute %q = %q, want %q", key, attr.Value.AsString(), want)
			}
			return
		}
	}
	t.Fatalf("attribute %q not found in %v", key, attrs)
}

func TestSetupWithoutEndpointIsDisabled(t *testing.T) {
	handle, err := Setup(context.Background(), Config{})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if handle.Enabled() {
		t.Fatal("handle without endpoint should be disabled")
	}
	if err := handle.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	var nilHandle *Handle
	if nilHandle.Enabled() {
		t.Fatal("nil handle should not be enabled")
	}
	if err := nilHandle.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil Shutdown: %v", err)
	}
}

func TestSetupWithEndpointEnablesProviders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	handle, err := Setup(ctx, Config{
		Endpoint:       "http://127.0.0.1:1",
		ServiceName:    "doctor-test",
		Component:      "doctor",
		InstanceID:     "test-1",
		Insecure:       true,
		MetricInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	if !handle.Enabled() {
		t.Fatal("handle with endpoint should be enabled")
	}

	EmitInfo(ctx, "doctor/test", "info")
	EmitWarn(ctx, "doctor/test", "warn")
	EmitError(ctx, "doctor/test", "error")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer shutdownCancel()
	_ = handle.Shutdown(shutdownCtx)
}

func TestEmitWithoutProviderIsSafe(t *testing.T) {
	t.Parallel()

	EmitInfo(context.Background(), "scope", "info")
	EmitWarn(context.Background(), "scope", "warn")
	EmitError(context.Background(), "scope", "error")
}

func TestStdLogWriterBuffersPartialLines(t *testing.T) {
	t.Parallel()

	var got []string
	writer := &stdLogWriter{
		scope: "test",
		emit: func(_ context.Context, scope string, severity apilog.Severity, message string) {
			if scope != "test" {
				t.Fatalf("unexpected scope %q", scope)
			}
			if severity == apilog.SeverityFatal {
				t.Fatalf("unexpected fatal severity for %q", message)
			}
			got = append(got, message)
		},
	}

	if _, err := writer.Write([]byte("partial ")); err != nil {
		t.Fatalf("Write partial: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("emitted before newline: %v", got)
	}
	if _, err := writer.Write([]byte("line\nsecond\n\nthird")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	want := []string{"partial line", "second"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("emitted %v, want %v", got, want)
	}
	if _, err := writer.Write([]byte("\n")); err != nil {
		t.Fatalf("Write final: %v", err)
	}
	want = append(want, "third")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("emitted %v, want %v", got, want)
	}
}

func TestStdLogWriterElidesEmptyLines(t *testing.T) {
	t.Parallel()

	var emitted int
	writer := &stdLogWriter{
		scope: "test",
		emit: func(context.Context, string, apilog.Severity, string) {
			emitted++
		},
	}
	if _, err := writer.Write([]byte("\n \n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if emitted != 0 {
		t.Fatalf("empty lines emitted %d times", emitted)
	}
}

func TestNewStdLogWriterWritesWithoutProvider(t *testing.T) {
	t.Parallel()

	writer := NewStdLogWriter("doctor/test")
	if _, err := writer.Write([]byte("hello\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func TestSeverityForLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		line string
		want apilog.Severity
	}{
		{"panic: boom", apilog.SeverityFatal},
		{"FATAL", apilog.SeverityFatal},
		{"an error occurred", apilog.SeverityError},
		{"request failed", apilog.SeverityError},
		{"warning: slow", apilog.SeverityWarn},
		{"all good", apilog.SeverityInfo},
	}
	for _, tt := range tests {
		if got := severityForLine(tt.line); got != tt.want {
			t.Fatalf("severityForLine(%q) = %v, want %v", tt.line, got, tt.want)
		}
	}
}
