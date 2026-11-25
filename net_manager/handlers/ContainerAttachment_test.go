package handlers

import (
	"NetManager/env"
	"NetManager/model"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

const testServiceName = "tenant.app.group.service"
const testKeyJSON = `{"networkName":"oakestra","containerID":"container-1","ifName":"eth0"}`
const testAttachJSON = `{"key":` + testKeyJSON + `,"netnsPath":"/run/netns/workload","service":{"name":"` + testServiceName + `","instanceNumber":2}}`
const testDetachJSON = `{"key":` + testKeyJSON + `}`

var testKey = model.AttachmentKey{NetworkName: "oakestra", ContainerID: "container-1", IfName: "eth0"}
var testService = model.ServiceRef{Name: testServiceName, InstanceNumber: 2}

func serveAttachmentRequest(router *mux.Router, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return w
}

func TestContainerAttachmentAPI(t *testing.T) {
	var calls []string
	want := model.AttachResult{
		HostInterface:      model.AttachedInterface{Name: "host-veth", MAC: "02:00:00:00:00:01"},
		ContainerInterface: model.AttachedInterface{Name: "eth0", MAC: "02:00:00:00:00:02"},
		Addresses: []model.AssignedAddress{
			{Address: netip.MustParsePrefix("fc00::2/120"), Gateway: netip.MustParseAddr("fc00::1")},
			{Address: netip.MustParsePrefix("10.19.1.2/26"), Gateway: netip.MustParseAddr("10.19.1.1")},
		},
		Routes: []model.AttachmentRoute{
			{Destination: netip.MustParsePrefix("::/0"), Gateway: netip.MustParseAddr("fc00::1")},
			{Destination: netip.MustParsePrefix("0.0.0.0/0"), Gateway: netip.MustParseAddr("10.19.1.1")},
		},
	}
	h := containerAttachmentHandler{
		attach: func(req model.AttachRequest) (model.AttachResult, error) {
			calls = append(calls, "attach")
			if req.Key != testKey || req.Service != testService || req.NetNSPath != "/run/netns/workload" {
				t.Fatalf("unexpected attach request: %+v", req)
			}
			return want, nil
		},
		announce: func(name string, instance int, ipv4, ipv6 string) error {
			calls = append(calls, "announce")
			if name != testService.Name || instance != testService.InstanceNumber || ipv4 != "10.19.1.2" || ipv6 != "fc00::2" {
				t.Fatalf("unexpected deployment announcement: %s.%d %s %s", name, instance, ipv4, ipv6)
			}
			return nil
		},
		refresh: func(service model.ServiceRef) {
			calls = append(calls, "refresh")
			if service != testService {
				t.Fatalf("unexpected refresh: %+v", service)
			}
		},
	}
	router := mux.NewRouter()
	h.register(router)
	w := serveAttachmentRequest(router, "/container/attach", testAttachJSON)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected attach response: %d %s", w.Code, w.Body)
	}
	var got model.AttachResult
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected attach result: %+v, %v", got, err)
	}
	if !slices.Equal(calls, []string{"attach", "announce", "refresh"}) {
		t.Fatalf("unexpected operations: %v", calls)
	}
}

func TestContainerAttachmentRejectsBadRequests(t *testing.T) {
	// Any attempt to attach or detach here would call an unset dependency.
	h := containerAttachmentHandler{}
	router := mux.NewRouter()
	h.register(router)
	for _, tc := range []struct{ path, body string }{
		{"/container/attach", `{"key":`},
		{"/container/attach", testAttachJSON + ` {}`},
		{"/container/attach", strings.Replace(testAttachJSON, testServiceName, "unqualified", 1)},
		{"/container/attach", strings.Replace(testAttachJSON, "/run/netns/workload", "relative", 1)},
		{"/container/attach", strings.Replace(testAttachJSON, `"instanceNumber":2`, `"instanceNumber":-1`, 1)},
		{"/container/attach", strings.TrimSuffix(testAttachJSON, "}") + `,"portMappings":[{"hostPort":-1,"containerPort":80,"protocol":"tcp"}]}`},
		{"/container/detach", `{"key":{}}`},
		{"/container/detach", `{"key":` + testKeyJSON + `,"pid":1}`},
		{"/container/detach", strings.Replace(testDetachJSON, `"oakestra"`, `"oakestra-legacy"`, 1)},
		{"/container/detach", strings.Repeat(" ", maxAttachmentRequestBytes) + testDetachJSON},
	} {
		w := serveAttachmentRequest(router, tc.path, tc.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s returned %d, want 400", tc.path, w.Code)
		}
	}
}

func TestContainerAttachmentDoesNotAnnounceOrDetachWhenSetupFails(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{fmt.Errorf("wrapped: %w", env.ErrAttachmentExists), http.StatusConflict},
		{errors.New("veth setup failed"), http.StatusInternalServerError},
	} {
		h := containerAttachmentHandler{
			attach: func(model.AttachRequest) (model.AttachResult, error) {
				return model.AttachResult{}, tc.err
			},
		}
		router := mux.NewRouter()
		h.register(router)
		if w := serveAttachmentRequest(router, "/container/attach", testAttachJSON); w.Code != tc.status {
			t.Errorf("%v returned %d, want %d", tc.err, w.Code, tc.status)
		}
	}
}

func TestContainerAttachmentRollsBackFailedAnnouncement(t *testing.T) {
	var calls []string
	h := containerAttachmentHandler{
		attach: func(model.AttachRequest) (model.AttachResult, error) {
			calls = append(calls, "attach")
			return model.AttachResult{}, nil
		},
		announce: func(string, int, string, string) error {
			calls = append(calls, "announce")
			return errors.New("broker unavailable")
		},
		detach: func(req model.DetachRequest) error {
			calls = append(calls, "detach")
			if req.Key != testKey {
				t.Fatalf("unexpected rollback key: %+v", req.Key)
			}
			if len(calls) == 3 {
				return errors.New("cleanup failed")
			}
			return nil
		},
	}
	router := mux.NewRouter()
	h.register(router)
	w := serveAttachmentRequest(router, "/container/attach", testAttachJSON)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "broker unavailable") || !strings.Contains(w.Body.String(), "rollback: cleanup failed") {
		t.Fatalf("unexpected attach response: %d %s", w.Code, w.Body)
	}
	if w := serveAttachmentRequest(router, "/container/detach", testDetachJSON); w.Code != http.StatusNoContent {
		t.Fatalf("cleanup retry failed: %d %s", w.Code, w.Body)
	}
	if !slices.Equal(calls, []string{"attach", "announce", "detach", "detach"}) {
		t.Fatalf("unexpected operations: %v", calls)
	}
}
