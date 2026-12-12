package access

import "github.com/prometheus/client_golang/prometheus"

// Metrics ACL counters. The metrics boundary is dark by default, so the
// would-deny counter is the primary signal during the observe rollout.
var (
	metricsACLWouldDeny = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "doctor_metrics_acl_would_deny_total",
		Help: "Metric queries that would be denied by the metrics ACL in observe mode.",
	}, []string{"partition"})
	metricsACLDenied = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "doctor_metrics_acl_denied_total",
		Help: "Metric queries denied by the metrics ACL in enforce mode.",
	}, []string{"partition"})
)

func init() {
	prometheus.MustRegister(metricsACLWouldDeny, metricsACLDenied)
}
