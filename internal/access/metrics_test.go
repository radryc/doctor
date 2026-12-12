package access

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

const metricsPolicyYAML = `
version: 1
defaults:
  partitions: deny
  metrics: deny
users:
  viewer@example.com:
    partitions: [part-a]
    metrics: [part-a]
  nom@example.com:
    partitions: [part-a]
  admin@example.com:
    partitions: ["*"]
    metrics: ["*"]
    role: admin
`

func newMetricsGate(t *testing.T, metricsEnforce bool) *PolicyGate {
	t.Helper()
	file, err := policy.ParseFile([]byte(metricsPolicyYAML))
	if err != nil {
		t.Fatalf("parse policy: %v", err)
	}
	bundle, _, err := policy.Compile(file, nil, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("compile policy: %v", err)
	}
	data, err := policy.MarshalBundle(*bundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	gate := NewPolicyGate(PolicyOptions{
		File:           path,
		Enforce:        false,
		MetricsEnforce: metricsEnforce,
		Logger:         log.New(io.Discard, "", 0),
	})
	if gate == nil {
		t.Fatal("expected a gate")
	}
	if err := gate.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return gate
}

func TestMetricsObserveLogsWouldDeny(t *testing.T) {
	gate := newMetricsGate(t, false)
	granted := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	nope := authz.Identity{Subject: "nom", Email: "nom@example.com"}

	if allowed, wouldDeny := gate.MetricsAllowed(granted, "part-a"); !allowed || wouldDeny {
		t.Fatalf("granted: got allowed=%v wouldDeny=%v, want true/false", allowed, wouldDeny)
	}
	if allowed, wouldDeny := gate.MetricsAllowed(nope, "part-a"); !allowed || !wouldDeny {
		t.Fatalf("observe: got allowed=%v wouldDeny=%v, want true/true", allowed, wouldDeny)
	}
	if _, restricted := gate.VisibleMetricsPartitions(nope); restricted {
		t.Fatal("observe mode must not restrict metrics")
	}
}

func TestMetricsEnforce(t *testing.T) {
	gate := newMetricsGate(t, true)
	granted := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	nope := authz.Identity{Subject: "nom", Email: "nom@example.com"}

	if allowed, wouldDeny := gate.MetricsAllowed(granted, "part-a"); !allowed || wouldDeny {
		t.Fatalf("granted: got allowed=%v wouldDeny=%v", allowed, wouldDeny)
	}
	if allowed, wouldDeny := gate.MetricsAllowed(nope, "part-a"); allowed || !wouldDeny {
		t.Fatalf("enforce: got allowed=%v wouldDeny=%v, want false/true", allowed, wouldDeny)
	}

	names, restricted := gate.VisibleMetricsPartitions(granted)
	if !restricted || len(names) != 1 || names[0] != "part-a" {
		t.Fatalf("visible: got %v restricted=%v", names, restricted)
	}

	admin := authz.Identity{Subject: "admin", Email: "admin@example.com"}
	if _, restricted := gate.VisibleMetricsPartitions(admin); restricted {
		t.Fatal("admin must be unrestricted")
	}
}

func TestMetricsEnforceFailsClosedWithoutPolicy(t *testing.T) {
	gate := NewPolicyGate(PolicyOptions{
		File:           filepath.Join(t.TempDir(), "missing.json"),
		MetricsEnforce: true,
		Logger:         log.New(io.Discard, "", 0),
	})
	if gate == nil {
		t.Fatal("expected a gate")
	}
	id := authz.Identity{Subject: "viewer", Email: "viewer@example.com"}
	if allowed, wouldDeny := gate.MetricsAllowed(id, "part-a"); allowed || !wouldDeny {
		t.Fatalf("missing policy: got allowed=%v wouldDeny=%v, want false/true", allowed, wouldDeny)
	}
}
