package access

import (
	"strings"

	"github.com/radryc/monofs/pkg/authz"
	"github.com/radryc/monofs/pkg/authz/policy"
)

// TelemetryKind classifies an API read for authorization.
type TelemetryKind string

const (
	TelemetryLogs    TelemetryKind = "logs"
	TelemetryTraces  TelemetryKind = "traces"
	TelemetryMetrics TelemetryKind = "metrics"
	TelemetryGeneral TelemetryKind = "general"
)

// DefaultAdminGroups are IdP groups that confer global operator/admin access.
var DefaultAdminGroups = []string{
	"doctor-admin", "doctor-admins",
	"admin", "admins",
	"strata-admin", "strata-admins",
	"sentinel-admin", "sentinel-admins",
}

// DefaultOperatorGroups are IdP groups that may perform privileged operational
// mutations (alerting, rules, dashboards, etc.).
var DefaultOperatorGroups = []string{
	"doctor-operator", "doctor-operators",
	"doctor-maintainer", "doctor-maintainers",
}

// OperationalOptions configures the fail-closed operational authorizer.
type OperationalOptions struct {
	Gate              *PolicyGate
	AdminGroups       []string
	OperatorGroups    []string
	AllowUnrestricted bool
}

// OperationalAuthorizer enforces per-user/role authorization on Doctor's
// operational API and telemetry reads. It is fail-closed: when no access
// policy is loaded and the caller is not in a configured admin/operator group,
// privileged operations and telemetry reads are denied. AllowUnrestricted is
// an explicit development-only opt-in.
type OperationalAuthorizer struct {
	gate              *PolicyGate
	adminGroups       []string
	operatorGroups    []string
	allowUnrestricted bool
}

// NewOperationalAuthorizer builds an authorizer. Nil group lists fall back to
// the built-in defaults.
func NewOperationalAuthorizer(opts OperationalOptions) *OperationalAuthorizer {
	adminGroups := opts.AdminGroups
	if adminGroups == nil {
		adminGroups = DefaultAdminGroups
	}
	operatorGroups := opts.OperatorGroups
	if operatorGroups == nil {
		operatorGroups = DefaultOperatorGroups
	}
	return &OperationalAuthorizer{
		gate:              opts.Gate,
		adminGroups:       append([]string(nil), adminGroups...),
		operatorGroups:    append([]string(nil), operatorGroups...),
		allowUnrestricted: opts.AllowUnrestricted,
	}
}

// Unrestricted reports whether the explicit development opt-in is enabled.
func (a *OperationalAuthorizer) Unrestricted() bool {
	return a != nil && a.allowUnrestricted
}

// IsAdmin reports whether id has global admin rights via a configured group,
// break-glass identity, or the loaded policy.
func (a *OperationalAuthorizer) IsAdmin(id authz.Identity) bool {
	if a == nil || id.IsAnonymous() {
		return false
	}
	if id.ClientID == "break-glass-admin" || id.Subject == "break-glass-admin" {
		return true
	}
	if id.HasGroup("break-glass-admin") {
		return true
	}
	if a.gate != nil && a.gate.IsAdmin(id) {
		return true
	}
	for _, group := range a.adminGroups {
		if id.HasGroup(group) {
			return true
		}
	}
	return false
}

// IsOperator reports whether id is in an admin or operator group.
func (a *OperationalAuthorizer) IsOperator(id authz.Identity) bool {
	if a == nil || id.IsAnonymous() {
		return false
	}
	if a.IsAdmin(id) {
		return true
	}
	for _, group := range a.operatorGroups {
		if id.HasGroup(group) {
			return true
		}
	}
	return false
}

// PolicyLoaded reports whether a compiled access policy is available.
func (a *OperationalAuthorizer) PolicyLoaded() bool {
	return a != nil && a.gate != nil && a.gate.CurrentPolicy() != nil
}

// CanOperate reports whether id may mutate operational configuration for the
// partition. An empty partition denotes a global/tenant-wide operation and
// requires a global admin or operator grant.
func (a *OperationalAuthorizer) CanOperate(id authz.Identity, partition string) bool {
	if a == nil {
		return false
	}
	if a.allowUnrestricted {
		return true
	}
	if id.IsAnonymous() {
		return false
	}
	if a.IsOperator(id) {
		return true
	}
	if !a.PolicyLoaded() {
		return false
	}
	p := a.gate.CurrentPolicy()
	partition = strings.TrimSpace(partition)
	if partition == "" {
		return p.Role(id, "*").Allows(authz.ActionModify)
	}
	return p.Role(id, partition).Allows(authz.ActionModify)
}

// CanOperateAny reports whether id may mutate partition-scoped objects where
// the target partition is only known after parsing the request body. The
// handler must still enforce the exact partition grant.
func (a *OperationalAuthorizer) CanOperateAny(id authz.Identity) bool {
	if a == nil {
		return false
	}
	if a.allowUnrestricted {
		return true
	}
	if id.IsAnonymous() {
		return false
	}
	if a.IsOperator(id) {
		return true
	}
	if !a.PolicyLoaded() {
		return false
	}
	p := a.gate.CurrentPolicy()
	if p.Role(id, "*").Allows(authz.ActionModify) {
		return true
	}
	for _, g := range p.Bundle().Grants {
		if !grantMatchesForOperational(g, id) {
			continue
		}
		if !authz.Role(g.Role).Allows(authz.ActionModify) {
			continue
		}
		if len(g.Partitions) > 0 {
			return true
		}
	}
	return false
}

// CanReadTelemetry reports whether id may read telemetry of the given kind.
// Without a loaded and enforced access policy only admins (or the explicit
// unrestricted development opt-in) may read telemetry.
func (a *OperationalAuthorizer) CanReadTelemetry(id authz.Identity, kind TelemetryKind) bool {
	if a == nil {
		return false
	}
	if a.allowUnrestricted {
		return true
	}
	if id.IsAnonymous() {
		return false
	}
	if a.IsAdmin(id) {
		return true
	}
	if !a.PolicyLoaded() {
		return false
	}
	if a.gate == nil {
		return false
	}
	switch kind {
	case TelemetryLogs:
		if !a.gate.Enforced() {
			return false
		}
		visible, restricted := a.gate.VisiblePartitions(id, policy.SignalLogs)
		return !restricted || len(visible) > 0
	case TelemetryTraces:
		if !a.gate.Enforced() {
			return false
		}
		visible, restricted := a.gate.VisiblePartitions(id, policy.SignalTraces)
		return !restricted || len(visible) > 0
	case TelemetryMetrics:
		if !a.gate.MetricsEnforced() {
			return false
		}
		visible, restricted := a.gate.VisibleMetricsPartitions(id)
		return !restricted || len(visible) > 0
	default:
		if !a.gate.Enforced() {
			return false
		}
		visible, restricted := a.gate.AccessiblePartitions(id)
		return !restricted || len(visible) > 0
	}
}

// CanReadAudit reports whether id may read the audit trail.
func (a *OperationalAuthorizer) CanReadAudit(id authz.Identity) bool {
	if a == nil {
		return false
	}
	if a.allowUnrestricted {
		return true
	}
	if id.IsAnonymous() {
		return false
	}
	if a.IsAdmin(id) {
		return true
	}
	if id.HasGroup("audit") {
		return true
	}
	if !a.PolicyLoaded() {
		return false
	}
	return a.gate.CurrentPolicy().CanReadAudit(id)
}

// grantMatchesForOperational mirrors the common subject/email/client/group
// matchers used by compiled policy bundles.
func grantMatchesForOperational(g policy.Grant, id authz.Identity) bool {
	if id.IsAnonymous() {
		return false
	}
	if g.User != "" {
		return strings.EqualFold(g.User, id.Subject) || (id.Email != "" && strings.EqualFold(g.User, id.Email))
	}
	if g.Client != "" {
		return strings.EqualFold(g.Client, id.ClientID)
	}
	if g.Group != "" {
		return id.HasGroup(g.Group)
	}
	return false
}
