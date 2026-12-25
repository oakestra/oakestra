package containerd

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	containersapi "github.com/containerd/containerd/api/services/containers/v1"
	tasksapi "github.com/containerd/containerd/api/services/tasks/v1"
	ptypes "github.com/containerd/containerd/protobuf/types"
	"google.golang.org/grpc"
	"gotest.tools/v3/assert"

	virtrt "go_node_engine/virtualization/internal/runtime"
)

// fakeContainerd holds containers by ID. No containerd is needed, and none is touched.
type fakeContainerd struct {
	containersapi.UnimplementedContainersServer
	mu         sync.Mutex
	containers map[string]bool
	listed     int
	// if set, List announces itself on listing and waits for release
	listing, release chan struct{}
}

func (f *fakeContainerd) List(context.Context, *containersapi.ListContainersRequest) (*containersapi.ListContainersResponse, error) {
	if f.release != nil {
		f.listing <- struct{}{}
		<-f.release
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed++
	res := &containersapi.ListContainersResponse{}
	for id := range f.containers {
		res.Containers = append(res.Containers, &containersapi.Container{ID: id})
	}
	return res, nil
}

func (f *fakeContainerd) Get(_ context.Context, req *containersapi.GetContainerRequest) (*containersapi.GetContainerResponse, error) {
	return &containersapi.GetContainerResponse{Container: &containersapi.Container{ID: req.ID}}, nil
}

func (f *fakeContainerd) Delete(_ context.Context, req *containersapi.DeleteContainerRequest) (*ptypes.Empty, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.containers, req.ID)
	return &ptypes.Empty{}, nil
}

func (f *fakeContainerd) add(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[id] = true
}

func (f *fakeContainerd) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[id]
}

// serveFakeContainerd serves f on socket until the test ends.
func serveFakeContainerd(t *testing.T, f *fakeContainerd, socket string) {
	listener, err := net.Listen("unix", socket)
	assert.NilError(t, err)
	server := grpc.NewServer()
	containersapi.RegisterContainersServer(server, f)
	tasksapi.RegisterTasksServer(server, &tasksapi.UnimplementedTasksServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
}

// useFakeContainerd serves f on a socket of its own, as for an engine that just started.
func useFakeContainerd(t *testing.T, f *fakeContainerd) {
	// not t.TempDir: with the test's name in it, the path can be too long for a socket
	dir, err := os.MkdirTemp("", "ctd")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "c.sock")
	serveFakeContainerd(t, f, socket)

	previous := containerdSocket
	containerdSocket = socket
	startupCleanup = sync.Once{}
	t.Cleanup(func() { containerdSocket = previous })
}

func TestOnlyTheFirstRuntimeRemovesContainers(t *testing.T) {
	f := &fakeContainerd{containers: map[string]bool{}}
	useFakeContainerd(t, f)

	f.add("leftover")
	newContainerdRuntime(virtrt.RuntimeInfo{}) // the engine starts
	assert.Assert(t, !f.has("leftover"), "the container of an earlier run is still there")

	f.add("web")
	newContainerdRuntime(virtrt.RuntimeInfo{}) // the first use of a sub-runtime
	assert.Assert(t, f.has("web"), "a further runtime removed a running container")
}

func TestRuntimesCreatedTogetherCleanUpOnce(t *testing.T) {
	f := &fakeContainerd{
		containers: map[string]bool{},
		listing:    make(chan struct{}, 2),
		release:    make(chan struct{}),
	}
	useFakeContainerd(t, f)

	ready := make(chan struct{}, 2)
	create := func() {
		newContainerdRuntime(virtrt.RuntimeInfo{})
		ready <- struct{}{}
	}
	go create()
	<-f.listing // the cleanup is under way
	go create()

	// neither may be usable before the cleanup is over, or it could remove what they deploy
	select {
	case <-ready:
		t.Error("a runtime was ready while containers were still being removed")
	case <-time.After(500 * time.Millisecond):
	}
	close(f.release)
	<-ready
	<-ready
	assert.Equal(t, f.listed, 1)
}
