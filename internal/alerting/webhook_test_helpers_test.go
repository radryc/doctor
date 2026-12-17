package alerting

import "github.com/radryc/doctor/internal/netguard"

func allowLoopbackDeliveryPolicy() *netguard.Policy {
	return &netguard.Policy{AllowLoopback: true}
}
