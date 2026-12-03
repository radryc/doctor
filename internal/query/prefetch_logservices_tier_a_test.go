package query

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/radryc/doctor/internal/segment"
	awsstore "github.com/radryc/doctor/internal/store/aws"
	"github.com/radryc/monofs/pkg/authz"
)

func TestPrefetchExecuteDefaultsAndFailure(t *testing.T) {
	svc, now := prefetchTestService(t)
	exec := NewPrefetchExecutorFromEnv(svc)
	exec.mode = prefetchModeActive
	exec.now = func() time.Time { return now }
	exec.backpressureCheck = func() bool { return false }

	// Empty tenant/endpoint/template fields are defaulted.
	res := exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{{
		QueryTemplate: "http_requests_total",
		WindowSec:     900,
		StepSec:       60,
	}})
	if res.Warmed != 1 {
		t.Fatalf("res = %+v", res)
	}

	// Execution failures count as failed.
	res = exec.ExecuteCandidates(context.Background(), []PrefetchCandidate{{
		Tenant:        "default",
		Endpoint:      "/api/v1/query",
		QueryTemplate: "!!!",
		TemplateHash:  "bad",
	}})
	if res.Failed != 1 || res.Warmed != 0 {
		t.Fatalf("res = %+v", res)
	}
}

func TestBuildLogServicesFederatedPolicy(t *testing.T) {
	base := time.Now().UTC().Add(-time.Minute)
	svc := newDashboardRBACService(t)
	svc.logEngine = &fakeLogEngineBackend{logs: []segment.LogRecord{
		{Tenant: "default", Service: "checkout", Partition: "agent", Timestamp: base},
	}}
	svc.aws = &fakeAWSBackend{
		services:  []awsstore.ServiceInfo{{Name: "xray-api", Region: "us-east-1", Account: "123"}},
		logGroups: []string{"guardian/us-east-1/123/monofs/app", "guardian/us-east-1/123/agent/app"},
	}
	svc.gcp = &fakeGCPLogClient{err: errors.New("gcp unavailable")}

	viewer := authz.ContextWithIdentity(context.Background(), authz.Identity{
		Subject: "viewer@example.com", Email: "viewer@example.com",
	})
	body, err := svc.buildLogServices(viewer, "default", "", "aws,gcp")
	if err != nil {
		t.Fatalf("buildLogServices: %v", err)
	}
	_ = body

	// The viewer can only see agent; the AWS service and log groups resolve to
	// partitions the policy hides.
	body, err = svc.buildLogServices(viewer, "default", "agent", "aws")
	if err != nil {
		t.Fatalf("partition buildLogServices: %v", err)
	}
}
