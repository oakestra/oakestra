package env

import (
	"NetManager/resolver"
	"net"
	"testing"
)

func TestContainerDetachRetriesCleanup(t *testing.T) {
	const name = "tenant.app.group.service"
	const key = name + ".1"
	assignment := service{
		sname:       name,
		ip:          net.ParseIP("10.19.1.2"),
		ipv6:        net.ParseIP("fc00::2"),
		portmapping: "invalid-port",
	}
	env := &Environment{deployedServices: map[string]service{key: assignment}}
	env.resolver = resolver.New(env)
	if err := env.DetachContainer(name, 1); err == nil {
		t.Fatal("expected a port cleanup error")
	}
	if !env.IsServiceDeployed(name) || len(env.addrCache)+len(env.addrCachev6) != 0 {
		t.Fatal("failed teardown forgot the assignment or released its addresses")
	}
	handler := ContainerDeyplomentHandler{env: env}
	if _, _, err := handler.DeployNetwork(0, name, 1, ""); err == nil {
		t.Fatal("deploy overwrote a record that still needs cleanup")
	}

	// Simulate the port cleanup becoming possible on the next attempt.
	assignment.portmapping = ""
	env.deployedServices[key] = assignment
	for range 2 {
		if err := env.DetachContainer(name, 1); err != nil {
			t.Fatal(err)
		}
	}
	if env.IsServiceDeployed(name) || len(env.addrCache) != 1 || len(env.addrCachev6) != 1 {
		t.Fatal("retry did not remove the assignment and release each address exactly once")
	}
}
