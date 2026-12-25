package containerd

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gotest.tools/v3/assert"

	"go_node_engine/model"
	virtrt "go_node_engine/virtualization/internal/runtime"
)

// useUnreachableContainerd points the runtime at a socket nobody listens on.
func useUnreachableContainerd(t *testing.T) string {
	dir, err := os.MkdirTemp("", "ctd")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "c.sock")

	previous, previousTimeout := containerdSocket, containerdDialTimeout
	containerdSocket, containerdDialTimeout = socket, 500*time.Millisecond
	startupCleanup = sync.Once{}
	t.Cleanup(func() { containerdSocket, containerdDialTimeout = previous, previousTimeout })
	return socket
}

func TestUnreachableContainerdFailsTheDeploymentWithTheCause(t *testing.T) {
	socket := useUnreachableContainerd(t)
	r := newContainerdRuntime(virtrt.RuntimeInfo{})

	err := r.Deploy(model.Service{Sname: "web", Image: "localhost:1/web:v1"}, func(model.Service) {})
	assert.ErrorContains(t, err, "containerd not reachable")
	assert.ErrorContains(t, err, socket)
}

func TestUnreachableRuntimeCanBeUsedWithoutPanic(t *testing.T) {
	socket := useUnreachableContainerd(t)
	r := newContainerdRuntime(virtrt.RuntimeInfo{})

	err := r.Undeploy("web", 0)
	assert.Assert(t, errors.Is(err, model.ErrInstanceNotRunning), "got %v", err)

	var mayReport atomic.Bool
	ended := monitorOnce(r, func() {
		if !mayReport.Load() {
			t.Error("resources reported without a connection")
		}
	})
	time.Sleep(100 * time.Millisecond)

	r.Stop()

	// connect after all, which lets the monitoring report and end
	mayReport.Store(true)
	serveFakeContainerd(t, &fakeContainerd{containers: map[string]bool{}}, socket)
	assert.NilError(t, r.(*ContainerRuntime).connect())
	<-ended
}

// A stop must not wait for connection attempts: systemd kills an engine that takes too long.
func TestStopDoesNotWaitForAConnectionAttempt(t *testing.T) {
	useUnreachableContainerd(t)
	r := newContainerdRuntime(virtrt.RuntimeInfo{})
	containerdDialTimeout = 2 * time.Second

	failed := make(chan error)
	go func() {
		failed <- r.Deploy(model.Service{Sname: "web", Image: "localhost:1/web:v1"}, func(model.Service) {})
	}()
	time.Sleep(200 * time.Millisecond) // the deployment is connecting

	start := time.Now()
	r.Stop()
	assert.Assert(t, time.Since(start) < time.Second, "stop took %v", time.Since(start))
	assert.ErrorContains(t, <-failed, "containerd not reachable")
}

// monitorOnce monitors r until it first reports, runs onReport then and closes the
// returned channel, so that the monitoring does not outlive the test.
func monitorOnce(r virtrt.Runtime, onReport func()) <-chan struct{} {
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		r.ResourceMonitoring(10*time.Millisecond, func([]model.Resources) {
			onReport()
			goruntime.Goexit()
		})
	}()
	return ended
}

// containerd often starts a moment after the engine when a machine boots.
func TestALaterDeploymentConnects(t *testing.T) {
	socket := useUnreachableContainerd(t)
	r := newContainerdRuntime(virtrt.RuntimeInfo{})

	reported := monitorOnce(r, func() {})

	time.Sleep(100 * time.Millisecond) // some monitoring rounds without containerd
	f := &fakeContainerd{containers: map[string]bool{}}
	serveFakeContainerd(t, f, socket)
	f.add("leftover")

	// the fake has no images, so a deployment fails after connecting
	deploy := func() {
		err := r.Deploy(model.Service{Sname: "web", Image: "localhost:1/web:v1"}, func(model.Service) {})
		assert.Assert(t, err != nil)
		assert.Assert(t, !strings.Contains(err.Error(), "containerd not reachable"), "got %v", err)
	}
	deploy()
	assert.Assert(t, !f.has("leftover"), "the container of an earlier run is still there")

	select {
	case <-reported:
	case <-time.After(5 * time.Second):
		t.Error("no resources reported after connecting")
	}

	f.add("web")
	deploy()
	newContainerdRuntime(virtrt.RuntimeInfo{}) // the first use of a sub-runtime
	assert.Assert(t, f.has("web"), "a running container was removed")
	r.Stop()
}
