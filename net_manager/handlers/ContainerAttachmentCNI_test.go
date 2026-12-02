package handlers

import (
	"NetManager/env"
	"NetManager/model"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/gorilla/mux"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	cniIfName = "eth7"
	cniArgs   = "OakestraServiceName=" + testServiceName + ";OakestraInstanceNumber=2"
)

var (
	cniKey          = model.AttachmentKey{NetworkName: "oakestra", ContainerID: "container-1", IfName: cniIfName}
	cniPortMappings = []model.PortMapping{{HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}
)

func TestOakestraCNI(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "oakestra-cni")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../cmd/oakestra-cni").CombinedOutput(); err != nil {
		t.Fatalf("build plugin: %v\n%s", err, out)
	}

	t.Run("socket", func(t *testing.T) {
		const sandbox = "/run/netns/mock-workload"
		attached := false // Both callbacks run under the handler's lock.
		h := containerAttachmentHandler{
			attach: func(req model.AttachRequest) (model.AttachResult, error) {
				want := model.AttachRequest{Key: cniKey, NetNSPath: sandbox, Service: testService, PortMappings: cniPortMappings}
				if !reflect.DeepEqual(req, want) {
					return model.AttachResult{}, fmt.Errorf("unexpected attach request: %+v", req)
				}
				if attached {
					return model.AttachResult{}, env.ErrAttachmentExists
				}
				attached = true
				return model.AttachResult{
					HostInterface:      model.AttachedInterface{Name: "host-veth", MAC: "02:00:00:00:00:01"},
					ContainerInterface: model.AttachedInterface{Name: req.Key.IfName, MAC: "02:00:00:00:00:02"},
					Addresses: []model.AssignedAddress{
						{Address: netip.MustParsePrefix("10.19.1.2/26"), Gateway: netip.MustParseAddr("10.19.1.1")},
						{Address: netip.MustParsePrefix("fc00::2/120"), Gateway: netip.MustParseAddr("fc00::1")},
					},
					Routes: []model.AttachmentRoute{
						{Destination: netip.MustParsePrefix("0.0.0.0/0"), Gateway: netip.MustParseAddr("10.19.1.1")},
						{Destination: netip.MustParsePrefix("::/0"), Gateway: netip.MustParseAddr("fc00::1")},
					},
				}, nil
			},
			detach: func(req model.DetachRequest) error {
				if req.Key != cniKey {
					return fmt.Errorf("unexpected detach request: %+v", req)
				}
				attached = false
				return nil
			},
			announce: func(string, int, string, string) error { return nil },
			refresh:  func(model.ServiceRef) {},
		}
		conf := serveCNIRequests(t, &h)
		result := mustCNIAdd(t, binary, sandbox, conf)
		if result.Interfaces[0].Name != "host-veth" || result.Interfaces[0].Sandbox != "" || result.Interfaces[1].Mac != "02:00:00:00:00:02" {
			t.Fatalf("unexpected result interfaces: %s, %s", result.Interfaces[0], result.Interfaces[1])
		}
		for i, wan := range []struct{ address, route, gateway string }{
			{"10.19.1.2/26", "0.0.0.0/0", "10.19.1.1"},
			{"fc00::2/120", "::/0", "fc00::1"},
		} {
			ip, route := result.IPs[i], result.Routes[i]
			if ip.Interface == nil || *ip.Interface != 1 || ip.Address.String() != wan.address || ip.Gateway.String() != wan.gateway ||
				route.Dst.String() != wan.route || route.GW.String() != wan.gateway {
				t.Fatalf("unexpected IP/route: %s, %s", ip, route)
			}
		}
		var cniErr types.Error
		out, err := runCNI(t, binary, "ADD", "/proc/self/ns/net", cniArgs, conf)
		if err == nil || json.Unmarshal(out, &cniErr) != nil || cniErr.Code != types.ErrInvalidNetNS {
			t.Fatalf("ADD must reject its own namespace without reaching NetManager: %v: %s", err, out)
		}
		mustCNIDelWithoutNamespace(t, binary, conf)
		mustCNIAdd(t, binary, sandbox, conf)
	})

	// Run this subtest in a disposable network namespace, never against the host firewall:
	// unshare --user --map-root-user --net env OAKESTRA_NETNS_TEST=1 go test ./handlers -run '^TestOakestraCNI$/linux$'
	t.Run("linux", func(t *testing.T) {
		if os.Getenv("OAKESTRA_NETNS_TEST") != "1" {
			t.Skip("requires an isolated Linux network namespace; see test command")
		}
		environment := env.NewCustom("oak-cni-tun", env.Configuration{
			HostBridgeName: "oak-cni-br", HostBridgeIP: "10.19.1.1", HostBridgeMask: "/26",
			HostBridgeIPv6: "fc00::1", HostBridgeIPv6Prefix: "/120", ConnectedInternetInterface: "lo", Mtusize: 1450,
		})
		t.Cleanup(environment.Destroy)
		conf := serveCNIRequests(t, &containerAttachmentHandler{
			attach: environment.Attach,
			detach: environment.Detach,
			// Test the real Linux attachment without requiring a broker or control plane.
			announce: func(string, int, string, string) error { return nil },
			refresh:  func(model.ServiceRef) {},
		})
		ns := newCNITestNamespace(t)
		sandbox := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), ns)
		result := mustCNIAdd(t, binary, sandbox, conf)
		handle, err := netlink.NewHandleAt(ns, unix.NETLINK_ROUTE)
		if err != nil {
			t.Fatal(err)
		}
		link, err := handle.LinkByName(cniIfName)
		handle.Close()
		if err != nil || link.Attrs().HardwareAddr.String() != result.Interfaces[1].Mac {
			t.Fatalf("requested interface %s not configured with the reported MAC: %v", cniIfName, err)
		}
		for _, bin := range []string{"iptables", "ip6tables"} {
			if rules := cniFirewall(t, bin, "-t", "nat", "-S", "OAKESTRA"); !strings.Contains(rules, "--dport 8080") {
				t.Fatalf("%s did not install the CNI port mapping: %s", bin, rules)
			}
		}

		if err := ns.Close(); err != nil {
			t.Fatal(err)
		}
		mustCNIDelWithoutNamespace(t, binary, conf)
		var notFound netlink.LinkNotFoundError
		if _, err := netlink.LinkByName(result.Interfaces[0].Name); !errors.As(err, &notFound) {
			t.Fatalf("expected host veth to be gone, got %v", err)
		}
		for _, bin := range []string{"iptables", "ip6tables"} {
			if rules := cniFirewall(t, bin, "-t", "nat", "-S", "OAKESTRA"); strings.Contains(rules, "-A OAKESTRA") {
				t.Fatalf("%s left stale rules: %s", bin, rules)
			}
		}
	})
}

func serveCNIRequests(t *testing.T, h *containerAttachmentHandler) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "cni.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	router := mux.NewRouter()
	h.register(router)
	server := &http.Server{Handler: router}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return fmt.Sprintf(`{"cniVersion":"1.0.0","name":"oakestra","type":"oakestra-cni","socketPath":%q,"runtimeConfig":{"portMappings":[{"hostPort":8080,"containerPort":80,"protocol":"tcp"}]}}`, socket)
}

func runCNI(t *testing.T, binary, command, ns, args, conf string) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary)
	cmd.Env = append(os.Environ(), "CNI_COMMAND="+command, "CNI_PATH="+filepath.Dir(binary),
		"CNI_CONTAINERID="+cniKey.ContainerID, "CNI_IFNAME="+cniKey.IfName, "CNI_NETNS="+ns, "CNI_ARGS="+args)
	cmd.Stdin = strings.NewReader(conf)
	return cmd.Output()
}

func mustCNIAdd(t *testing.T, binary, sandbox, conf string) *current.Result {
	t.Helper()
	out, err := runCNI(t, binary, "ADD", sandbox, cniArgs, conf)
	if err != nil {
		t.Fatalf("ADD: %v: %s", err, out)
	}
	var result current.Result
	if err := json.Unmarshal(out, &result); err != nil || result.CNIVersion != "1.0.0" || len(result.Interfaces) != 2 ||
		result.Interfaces[1].Name != cniIfName || result.Interfaces[1].Sandbox != sandbox || len(result.IPs) != 2 || len(result.Routes) != 2 {
		t.Fatalf("unexpected CNI result: %s, %v", out, err)
	}
	return &result
}

func mustCNIDelWithoutNamespace(t *testing.T, binary, conf string) {
	t.Helper()
	for _, sandbox := range []string{"", "/run/netns/oakestra-test-does-not-exist"} {
		if out, err := runCNI(t, binary, "DEL", sandbox, "", conf); err != nil || len(out) != 0 {
			t.Fatalf("DEL without a live namespace: %v: %s", err, out)
		}
	}
}

func newCNITestNamespace(t *testing.T) netns.NsHandle {
	t.Helper()
	runtime.LockOSThread()
	original, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	defer func() {
		if err := original.Close(); err != nil {
			t.Errorf("close original network namespace: %v", err)
		}
	}()
	ns, err := netns.New()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}
	if err := netns.Set(original); err != nil {
		_ = ns.Close()
		t.Fatal(err) // Don't return this thread to the scheduler in the wrong namespace.
	}
	runtime.UnlockOSThread()
	t.Cleanup(func() {
		if ns.IsOpen() {
			_ = ns.Close()
		}
	})
	return ns
}

func cniFirewall(t *testing.T, bin string, args ...string) string {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", bin, args, err, out)
	}
	return string(out)
}
