package delivery

import "github.com/radryc/doctor/internal/netguard"

func testLoopbackRuntime() Runtime {
	return Runtime{URLPolicy: &netguard.Policy{AllowLoopback: true}}
}
