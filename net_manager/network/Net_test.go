package network

import (
	"net"
	"slices"
	"strconv"
	"testing"

	"gotest.tools/assert"
)

// A published port is opened with a rule that matches the port and nothing else, so
// the chain has to start with one RETURN per overlay range: without them the rule
// also takes traffic addressed to a Service IP or an instance that happens to use
// the same port, and the port is lost to every service of the node.
func TestOverlayDestinationsGuardPublishedPorts(t *testing.T) {
	v4, v6 := &mockiptable{}, &mockiptable{}
	realV4, realV6 := iptable, ip6table
	iptable, ip6table = v4, v6
	t.Cleanup(func() {
		iptable, ip6table = realV4, realV6
		overlayDestinations.v4, overlayDestinations.v6 = nil, nil
	})
	overlayDestinations.v4, overlayDestinations.v6 = nil, nil

	GuardOverlayDestinations([]string{"10.30.0.0/16", "10.20.0.0/14"}, []string{"fc00::/7"})
	// a range already registered is not a second guard, and "" is not a range
	GuardOverlayDestinations([]string{"10.30.0.0/16", ""}, nil)

	if len(overlayDestinations.v4) != 2 || len(overlayDestinations.v6) != 1 {
		t.Fatalf("registered %v / %v", overlayDestinations.v4, overlayDestinations.v6)
	}
	guarded := func(mock *mockiptable, cidr string) bool {
		// position 1: ManageContainerPorts appends, so a guard behind its rules
		// would be read too late to keep them off the overlay
		want := []string{"nat", chain, "1", "-d", cidr, "-j", "RETURN"}
		return slices.ContainsFunc(mock.Inserted, func(got []string) bool { return slices.Equal(got, want) })
	}
	for _, cidr := range []string{"10.30.0.0/16", "10.20.0.0/14"} {
		if !guarded(v4, cidr) {
			t.Errorf("%s is not guarded: %v", cidr, v4.Inserted)
		}
	}
	if !guarded(v6, "fc00::/7") {
		t.Errorf("fc00::/7 is not guarded: %v", v6.Inserted)
	}
	if guarded(v4, "") {
		t.Error("the empty range was guarded")
	}
}

func TestPortMappingEmpty(t *testing.T) {
	mock := &mockiptable{}
	iptable = mock
	// empty string
	err := ManageContainerPorts(net.ParseIP("0.0.0.0"), "", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, len(mock.CalledWith), 0)
}

func TestPortMappingUdp(t *testing.T) {
	mock := &mockiptable{}
	iptable = mock
	// udp 80
	err := ManageContainerPorts(net.ParseIP("0.0.0.0"), "80:80/udp", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range []string{"nat", chain, "-p", "udp", "--dport", "80", "-j", "DNAT", "--to-destination", "0.0.0.0:80"} {
		assert.Equal(t, arg, mock.CalledWith[i])
	}
	// udp 80 and 90
	err = ManageContainerPorts(net.ParseIP("0.0.0.0"), "80:80/udp;90:100/udp", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range []string{"nat", chain, "-p", "udp", "--dport", "90", "-j", "DNAT", "--to-destination", "0.0.0.0:100"} {
		assert.Equal(t, arg, mock.CalledWith[i])
	}
}

func TestPortMappingTcp(t *testing.T) {
	mock := &mockiptable{}
	iptable = mock
	// tcp 80
	err := ManageContainerPorts(net.ParseIP("0.0.0.0"), "80", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range []string{"nat", chain, "-p", "tcp", "--dport", "80", "-j", "DNAT", "--to-destination", "0.0.0.0:80"} {
		assert.Equal(t, arg, mock.CalledWith[i])
	}
	// tcp 80:80
	err = ManageContainerPorts(net.ParseIP("0.0.0.0"), "80:80", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range []string{"nat", chain, "-p", "tcp", "--dport", "80", "-j", "DNAT", "--to-destination", "0.0.0.0:80"} {
		assert.Equal(t, arg, mock.CalledWith[i])
	}
	// tcp 80 and 90
	err = ManageContainerPorts(net.ParseIP("0.0.0.0"), "80:80/tcp;90:100/tcp", OpenPorts)
	if err != nil {
		t.Fatal(err)
	}
	for i, arg := range []string{"nat", chain, "-p", "tcp", "--dport", "90", "-j", "DNAT", "--to-destination", "0.0.0.0:100"} {
		assert.Equal(t, arg, mock.CalledWith[i])
	}
}

func TestPortMappingInvalid(t *testing.T) {
	mock := &mockiptable{}
	iptable = mock

	err := ManageContainerPorts(net.ParseIP("0.0.0.0"), "80:80-80", OpenPorts)
	if err == nil {
		t.Fatal("80:80-80 must be invalid")
	}

	err = ManageContainerPorts(net.ParseIP("0.0.0.0"), " ", OpenPorts)
	if err == nil {
		t.Fatal("space must be invalid")
	}

	err = ManageContainerPorts(net.ParseIP("0.0.0.0"), "hello", OpenPorts)
	if err == nil {
		t.Fatal("hello must be invalid")
	}
}

func TestIncIP_simple(t *testing.T) {
	ip1 := []byte{0, 0, 0, 2}

	inc := NextIPv4(ip1, 1)
	want := []byte{0, 0, 0, 3}

	if !inc.Equal(want) {
		t.Fatal("Problem in NextIP function.")
	}
}

type mockiptable struct {
	CalledWith []string
	Inserted   [][]string
}

func (t *mockiptable) Append(s string, s2 string, s3 ...string) error {
	t.CalledWith = append([]string{s, s2}, s3...)
	return nil
}

func (t *mockiptable) AppendUnique(s string, s2 string, s3 ...string) error {
	// TODO implement me
	panic("implement me")
}

func (t *mockiptable) InsertUnique(s string, s2 string, pos int, s3 ...string) error {
	t.Inserted = append(t.Inserted, append([]string{s, s2, strconv.Itoa(pos)}, s3...))
	return nil
}

func (t *mockiptable) Delete(s string, s2 string, s3 ...string) error {
	// TODO implement me
	panic("implement me")
}

func (t *mockiptable) DeleteChain(s string, s2 string) error {
	// TODO implement me
	panic("implement me")
}

func (t *mockiptable) AddChain(s string, s2 string) error {
	// TODO implement me
	panic("implement me")
}
