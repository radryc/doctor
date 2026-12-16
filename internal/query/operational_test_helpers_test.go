package query

import "github.com/radryc/doctor/internal/access"

// allowOperationalForTest disables the fail-closed operational auth gate for
// legacy handler tests that exercise unrelated behavior without an identity.
func allowOperationalForTest(svc *Service) *Service {
	svc.SetOperationalAuthorizer(access.NewOperationalAuthorizer(access.OperationalOptions{AllowUnrestricted: true}))
	return svc
}
