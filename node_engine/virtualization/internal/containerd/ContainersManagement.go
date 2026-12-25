package containerd

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"go_node_engine/csi"
	"go_node_engine/logger"
	"go_node_engine/model"
	"go_node_engine/model/gpu"
	"go_node_engine/requests"
	"go_node_engine/util/taskid"
	"go_node_engine/virtualization/internal/logutils"
	virtrt "go_node_engine/virtualization/internal/runtime"
	"iter"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	ctd "github.com/containerd/containerd"
	runcoptions "github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/containers"
	"github.com/containerd/containerd/contrib/nvidia"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/containerd/plugin"
	docker_remote "github.com/containerd/containerd/remotes/docker"
	"github.com/distribution/reference"
	"github.com/opencontainers/runtime-spec/specs-go"
	toml "github.com/pelletier/go-toml/v2"
	"github.com/shirou/gopsutil/docker"
	"github.com/shirou/gopsutil/process"
	"github.com/struCoder/pidusage"
)

func init() {
	virtrt.Register(string(model.CONTAINER_RUNTIME), newContainerdRuntime)
	for additionalName := range findAdditionalRuntimePlugins() {
		virtrt.Register(additionalName, newContainerdRuntime)
	}
}

// ContainerRuntime is the struct that describes the container runtime
type ContainerRuntime struct {
	// containerClient is nil until connect succeeds and does not change after that.
	// connectMu guards it where that may not have happened yet.
	connectMu       sync.Mutex
	containerClient *ctd.Client
	killQueue       map[string]*chan bool
	// Lock specific for the container runtime interactions.
	// Only one interaction at a time as we have no guarantee the runtime will handle more.
	channelLock *sync.RWMutex
	// mountedVolumes tracks CSI-mounted volumes per task (keyed by taskID).
	// Protected by channelLock.
	mountedVolumes map[string][]csi.MountedVolume
	ctx            context.Context
	wg             sync.WaitGroup
}

// NAMESPACE is the namespace of the runtime
const NAMESPACE = "oakestra"

// CGROUPV1_BASE_MEM is the base memory path for cgroup v1
const CGROUPV1_BASE_MEM = "/sys/fs/cgroup/memory/" + NAMESPACE

// CGROUPV2_BASE_MEM is the base memory path for cgroup v2
const CGROUPV2_BASE_MEM = "/sys/fs/cgroup/" + NAMESPACE

// Containerd config path
const CONTAINERD_CONFIG_PATH = "/etc/containerd/config.toml"

// Max container cleanup duration
const CLEANUP_TIMEOUT = 5 * time.Second

const TASK_ID_LABEL = "io.oakestra.taskid"

// containerdSocket is a variable so that tests can point it elsewhere.
var containerdSocket = "/run/containerd/containerd.sock"

// containerdDialTimeout is how long a connection attempt may take. A variable for tests.
var containerdDialTimeout = 10 * time.Second

// startupCleanup removes what an earlier run of the engine left behind.
var startupCleanup sync.Once

// GetContainerdRuntime returns the container runtime client
func newContainerdRuntime(_ virtrt.RuntimeInfo) virtrt.Runtime {
	// The runtime is kept for the life of the engine, so it has to be complete even
	// if containerd cannot be reached yet.
	runtime := &ContainerRuntime{
		channelLock:    &sync.RWMutex{},
		killQueue:      make(map[string]*chan bool),
		mountedVolumes: make(map[string][]csi.MountedVolume),
		ctx:            namespaces.WithNamespace(context.Background(), NAMESPACE),
	}
	if err := runtime.connect(); err != nil {
		logger.ErrorLogger("Unable to start the container engine: %v\n", err)
	}

	return runtime
}

// connect connects to containerd, unless that was done already. containerd may start
// after the engine, so after a failure the next deployment tries again.
func (r *ContainerRuntime) connect() error {
	r.connectMu.Lock()
	defer r.connectMu.Unlock()
	if r.containerClient != nil {
		return nil
	}
	client, err := ctd.New(containerdSocket, ctd.WithTimeout(containerdDialTimeout))
	if err != nil {
		return fmt.Errorf("containerd not reachable: %w", err)
	}
	r.containerClient = client
	// Every sub-runtime is a runtime of its own in the same namespace, created when first
	// used. Only the first one to connect cleans up, or it would remove what the others are
	// running. Do also holds back anyone else until the cleanup is over.
	startupCleanup.Do(r.forceContainerCleanup)

	// Advertise sub-runtimes discovered from the containerd config (e.g. runc).
	found := false
	for name := range findAdditionalRuntimePlugins() {
		model.GetNodeInfo().AddSupportedTechnology(model.RuntimeType(name))
		found = true
	}
	if !found {
		logger.WarnLogger("No additional OCI runtimes found in containerd config %s. This worker will use the default runc runtime.", CONTAINERD_CONFIG_PATH)
	}
	return nil
}

// connected reports whether connect has succeeded.
func (r *ContainerRuntime) connected() bool {
	r.connectMu.Lock()
	defer r.connectMu.Unlock()
	return r.containerClient != nil
}

// findAdditionalRuntimePlugins discovers additional OCI runtimes from the
// default containerd config.
func findAdditionalRuntimePlugins() iter.Seq[string] {
	return findAdditionalRuntimePluginsAt(CONTAINERD_CONFIG_PATH)
}

// findAdditionalRuntimePluginsAt checks the containerd config file for
// additional runtimes and yields them.
// Parses TOML directly: containerd's v2 LoadConfig rejects legacy short-form
// disabled_plugins entries (e.g. "cri") that ship with Docker's containerd.
func findAdditionalRuntimePluginsAt(configPath string) iter.Seq[string] {
	emptyIterator := func(yield func(string) bool) {}
	data, err := os.ReadFile(configPath)
	if err != nil {
		logger.ErrorLogger("Unable to read containerd config file: %v", err)
		return emptyIterator
	}
	var containerdConfig struct {
		Plugins map[string]interface{} `toml:"plugins"`
	}
	if err := toml.Unmarshal(data, &containerdConfig); err != nil {
		logger.ErrorLogger("Unable to parse containerd config file: %v", err)
		return emptyIterator
	}
	for _, ctdPlugin := range containerdConfig.Plugins {
		ctdPluginInner, ok := ctdPlugin.(map[string]interface{})["containerd"].(map[string]interface{})
		if ok {
			runtimes, ok := ctdPluginInner["runtimes"].(map[string]interface{})
			if ok {
				for runtimeName := range runtimes {
					logger.InfoLogger("Adding compatibility custom runtime %s configured in containerd config file %s", runtimeName, configPath)
				}
				return maps.Keys(runtimes)
			}
		}
	}
	logger.WarnLogger("No OCI runtimes found in containerd config %s. This worker will use the default runc runtime.", configPath)
	return emptyIterator
}

// StopContainerdClient stops the container runtime client
func (r *ContainerRuntime) Stop() {
	r.channelLock.Lock()
	taskIDs := make([]string, 0, len(r.killQueue))
	for id := range r.killQueue {
		taskIDs = append(taskIDs, id)
	}
	r.channelLock.Unlock()

	for _, taskId := range taskIDs {
		err := r.Undeploy(taskid.ExtractServiceName(taskId), taskid.ExtractInstanceNumber(taskId))
		if err != nil {
			logger.ErrorLogger("Unable to undeploy %s, error: %v", taskId, err)
		}
	}
	waitDone := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
		logger.InfoLogger("All containers stopped cleanly")
	case <-time.After(CLEANUP_TIMEOUT):
		logger.ErrorLogger("Timed out waiting for containers to stop, forcing cleanup")
		r.forceContainerCleanup()
	}
	// A connection attempt under way, and those queued behind it, are not waited for: there
	// is nothing to close before one succeeded, and the engine has to stop in time.
	if !r.connectMu.TryLock() {
		return
	}
	client := r.containerClient
	r.connectMu.Unlock()
	if client == nil {
		return
	}
	if err := client.Close(); err != nil {
		logger.ErrorLogger("Unable to close containerd client: %v", err)
	}
}

// Deploy deploys a service
func (r *ContainerRuntime) Deploy(service model.Service, statusChangeNotificationHandler func(service model.Service)) error {
	if err := r.connect(); err != nil {
		return err
	}
	image, err := r.resolveImage(service)
	if err != nil {
		return err
	}

	taskId := taskid.Generate(service.Sname, service.Instance)
	startupChannel := make(chan bool)
	errorChannel := make(chan error)
	killChannel := make(chan bool, 1)

	r.channelLock.Lock()
	_, alreadyDeployed := r.killQueue[taskId]
	if !alreadyDeployed {
		r.killQueue[taskId] = &killChannel
	}
	r.channelLock.Unlock()

	if alreadyDeployed {
		return fmt.Errorf("task already deployed")
	}

	// create startup routine which will accompany the container through its lifetime
	r.wg.Add(1)
	go r.containerCreationRoutine(
		r.ctx,
		image,
		service,
		startupChannel,
		errorChannel,
		&killChannel,
		statusChangeNotificationHandler,
	)

	// wait for updates regarding the container creation
	if !<-startupChannel {
		return <-errorChannel
	}

	return nil
}

// resolveImage returns the image the service runs with. A floating tag is
// fetched again on every deployment, so that redeploying picks up what the
// registry holds now instead of the copy pulled the first time. Any other
// reference names a fixed image, so a copy already on the node is used as
// it is. A node that cannot reach the registry still deploys with what it
// has, rather than refusing to start a service it could run.
func (r *ContainerRuntime) resolveImage(service model.Service) (ctd.Image, error) {
	cached, cachedErr := r.cachedImage(service.Image)
	if cachedErr == nil && !floatingTag(service.Image) {
		return cached, nil
	}
	if cachedErr != nil {
		logger.InfoLogger("Image %s not on the node, pulling it", service.Image)
	}

	image, err := r.pullImage(service)
	switch {
	case err == nil:
		return image, nil
	case cachedErr == nil:
		logger.ErrorLogger("Unable to refresh %s: %v. Deploying the copy already on the node.", service.Image, err)
		return cached, nil
	default:
		return nil, err
	}
}

// cachedImage returns the image stored under ref on this node.
func (r *ContainerRuntime) cachedImage(ref string) (ctd.Image, error) {
	sysimg, err := r.containerClient.ImageService().Get(r.ctx, ref)
	if err != nil {
		return nil, err
	}
	return ctd.NewImage(r.containerClient, sysimg), nil
}

// pullImage fetches the service's image from its registry. The reference is
// passed on as the SLA gave it, since that is what the image is stored under.
func (r *ContainerRuntime) pullImage(service model.Service) (ctd.Image, error) {
	remoteOpt := []ctd.RemoteOpt{ctd.WithPullUnpack}
	if service.Platform != "" {
		remoteOpt = append(remoteOpt, ctd.WithPlatform(service.Platform))
	}
	image, err := r.containerClient.Pull(r.ctx, service.Image, remoteOpt...)
	if err == nil {
		return image, nil
	}
	// avoid crashing for HTTP based registries in local infrastructures
	if !strings.Contains(err.Error(), "http: server gave HTTP response to HTTPS client") {
		return nil, err
	}
	alwaysPlainHTTP := func(string) (bool, error) {
		return true, nil
	}
	ropts := []docker_remote.RegistryOpt{
		docker_remote.WithPlainHTTP(alwaysPlainHTTP),
	}
	resolver := docker_remote.NewResolver(docker_remote.ResolverOptions{
		Hosts: docker_remote.ConfigureDefaultRegistries(ropts...),
	})
	plainHTTP := make([]ctd.RemoteOpt, 0, len(remoteOpt)+1)
	plainHTTP = append(plainHTTP, remoteOpt...)
	plainHTTP = append(plainHTTP, ctd.WithResolver(resolver))
	return r.containerClient.Pull(r.ctx, service.Image, plainHTTP...)
}

// floatingTag reports whether ref names a tag that can point at a new image
// later: :latest, or no tag at all, which containerd reads as :latest. A
// digest, or any other tag, is taken to name one image for good.
func floatingTag(ref string) bool {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		// containerd parses the reference the same way and will report it.
		return false
	}
	tagged, ok := named.(reference.Tagged)
	return ok && tagged.Tag() == "latest"
}

// Undeploy undeploys a service
func (r *ContainerRuntime) Undeploy(service string, instance int) error {
	taskId := taskid.Generate(service, instance)
	r.channelLock.RLock()
	ch, found := r.killQueue[taskId]
	r.channelLock.RUnlock()
	if found && ch != nil {
		*ch <- true
		return nil
	}
	logger.ErrorLogger("Unable to undeploy service %s instance %d: not found", service, instance)
	return model.ErrInstanceNotRunning
}

func (r *ContainerRuntime) containerCreationRoutine(
	ctx context.Context,
	image ctd.Image,
	service model.Service,
	startup chan bool,
	errorchan chan error,
	killChannel *chan bool,
	statusChangeNotificationHandler func(service model.Service),
) {

	defer r.wg.Done()

	taskId := taskid.Generate(service.Sname, service.Instance)
	hostname := fmt.Sprintf("instance-%d", service.Instance)
	service.StatusDetail = "Container is starting up"

	revert := func(err error) {
		service.StatusDetail = fmt.Sprintf("Container failed to start: %v", err)
		startup <- false
		errorchan <- err
		r.channelLock.Lock()
		defer r.channelLock.Unlock()
		delete(r.killQueue, taskId)
	}

	// Container options
	containerOpts := []ctd.NewContainerOpts{}
	// -- if custom runtime selected, add it to the container
	if service.Runtime != string(model.CONTAINER_RUNTIME) {
		if strings.Contains("io.containerd", service.Runtime) {
			containerOpts = append(containerOpts, ctd.WithRuntime(service.Runtime, &runcoptions.Options{}))
		} else {
			path, err := exec.LookPath(service.Runtime)
			logger.InfoLogger("Using custom runtime %s", path)
			if err != nil {
				logger.ErrorLogger("ERROR: unable to find runtime %s, %v", service.Runtime, err)
			}
			containerOpts = append(containerOpts, ctd.WithRuntime(plugin.RuntimeRuncV2, &runcoptions.Options{BinaryName: path}))
		}
	}
	// -- add custom snapshotter
	containerOpts = append(containerOpts, ctd.WithNewSnapshot(fmt.Sprintf("%s-snapshotter", taskId), image))
	// -- add image
	containerOpts = append(containerOpts, ctd.WithImage(image))

	// ---- Custom container general oci specs
	specOpts := []oci.SpecOpts{
		oci.WithImageConfig(image),
		oci.WithHostHostsFile,
		oci.WithHostname(hostname),
		oci.WithEnv(append([]string{fmt.Sprintf("HOSTNAME=%s", hostname)}, service.Env...)),
	}
	if service.Privileged {
		specOpts = append(specOpts, oci.WithDevices("/dev/fuse", "/dev/fuse", "rwm"))
	}
	// ---- add user defined commands
	if len(service.Commands) > 0 {
		specOpts = append(specOpts, oci.WithProcessArgs(service.Commands...))
	}
	// ---- add GPU if needed
	if service.Vgpus > 0 {
		gpuDevices, err := selectBestGPUs(service.Vgpus)
		if err != nil {
			logger.ErrorLogger("Failed to select GPUs: %v", err)
			// Fallback to GPU 0 if selection fails
			specOpts = append(specOpts, nvidia.WithGPUs(nvidia.WithDevices(0), nvidia.WithAllCapabilities))
			logger.InfoLogger("NVIDIA - Adding GPU 0 (fallback)")
		} else {
			specOpts = append(specOpts, nvidia.WithGPUs(nvidia.WithDevices(gpuDevices...), nvidia.WithAllCapabilities))
			logger.InfoLogger("NVIDIA - Adding GPU(s): %v", gpuDevices)
		}
	}
	// ---- mount CSI volumes (stage + publish) and add bind mounts to OCI spec
	var mountedVolumes []csi.MountedVolume
	if len(service.Volumes) > 0 {
		var mountErr error
		mountedVolumes, mountErr = csi.MountVolumes(service)
		if mountErr != nil {
			// Partial mounts are cleaned up before aborting.
			csi.UnmountVolumes(mountedVolumes)
			revert(mountErr)
			return
		}
		specOpts = append(specOpts, withCSIVolumeMounts(mountedVolumes))
		// Store mounted volumes so they can be cleaned up when the container stops.
		r.channelLock.Lock()
		r.mountedVolumes[taskId] = mountedVolumes
		r.channelLock.Unlock()
		// Nobody else gives these volumes back: the node engine published
		// them, so every way out of this routine has to unpublish them. The
		// paths that stop a running container do it themselves, before the
		// status goes out, so that a redeployment on this node cannot have
		// its fresh mount pulled out from under it; this is for the ones
		// that fail on the way up.
		defer r.unmountVolumes(taskId)
	}
	// ---- an addon's containers get the directory of the addon's API socket
	if service.Addon != "" {
		specOpts = append(specOpts, oci.WithMounts([]specs.Mount{{
			Destination: model.AddonSocketMount,
			Type:        "bind",
			Source:      model.AddonSocketHostDir(service.Addon),
			Options:     []string{"rbind", "rw"},
		}}))
	}
	// ---- add resolve file with default google dns
	resolvconfFile, err := getResolveConfFile()
	if err != nil {
		revert(err)
		return
	}
	specOpts = append(specOpts, withCustomResolvConf(resolvconfFile))

	// -- add oci SpecOpts to containerOpts
	containerOpts = append(containerOpts, ctd.WithNewSpec(specOpts...))

	containerOpts = append(containerOpts, ctd.WithAdditionalContainerLabels(map[string]string{TASK_ID_LABEL: taskId}))

	// Create the container
	container, err := r.containerClient.NewContainer(
		ctx,
		convertTaskIdToContainerId(taskId),
		containerOpts...,
	)
	if err != nil {
		revert(err)
		return
	}

	//	start task with /tmp/taskid default log directory
	file, err := os.OpenFile(fmt.Sprintf("%s/%s", model.GetNodeInfo().LogDirectory, taskId), os.O_RDWR|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		revert(err)
		return
	}
	//defer file.Close()
	defer func() {
		if err := file.Close(); err != nil {
			logger.ErrorLogger("Unable to close log file: %v", err)
		}
	}()

	task, err := container.NewTask(ctx, cio.NewCreator(cio.WithStreams(nil, file, file)))

	if err != nil {
		logger.ErrorLogger("ERROR: containerd task creation failure: %v", err)
		_ = container.Delete(ctx)
		revert(err)
		return
	}
	defer func(ctx context.Context, task ctd.Task) {
		_ = killTask(ctx, task, container)
	}(ctx, task)

	// get wait channel
	exitStatusC, err := task.Wait(ctx)
	if err != nil {
		logger.ErrorLogger("ERROR: containerd task wait failure: %v", err)
		revert(err)
		return
	}

	// if Overlay mode is active then attach network to the task
	if model.GetNodeInfo().Overlay {
		taskpid := int(task.Pid())
		// In the network attachment code path below, we don't need to implement any special handling
		// for the container ID, even though it's different from taskId, because of convertTaskIdToContainerId.
		// That is, because the network attachment is pid-based (via taskpid param).
		err = requests.AttachNetworkToTask(taskpid, service.Sname, service.Instance, service.Ports)
		if err != nil {
			logger.ErrorLogger("Unable to attach network interface to the task: %v", err)
			revert(err)
			return
		}
	}

	// execute the image's task
	if err := task.Start(ctx); err != nil {
		logger.ErrorLogger("ERROR: containerd task start failure: %v", err)
		revert(err)
		return
	}

	// adv startup finished
	startup <- true

	// wait for manual task kill or task finish
	var exitStatus ctd.ExitStatus
	select {
	case exitStatus = <-exitStatusC:
		// natural exit, fall through to cleanup below
	case <-*killChannel:
		// kill requested
		service.Status = model.SERVICE_DEAD
		service.StatusDetail = "Container was stopped"
		if model.GetNodeInfo().Overlay {
			_ = requests.DetachNetworkFromTask(service.Sname, service.Instance)
		}
		r.channelLock.Lock()
		delete(r.killQueue, taskId)
		r.channelLock.Unlock()
		_ = r.removeContainer(container)
		r.unmountVolumes(taskId)
		statusChangeNotificationHandler(service)
		return
	}

	if exitStatus.ExitCode() == 0 && service.OneShot {
		service.Status = model.SERVICE_COMPLETED
	} else {
		service.Status = model.SERVICE_DEAD
	}
	// replaces the startup text, which no longer says anything about the container
	service.StatusDetail = fmt.Sprintf("Container exited with code %d", exitStatus.ExitCode())
	if err := exitStatus.Error(); err != nil {
		service.StatusDetail += ": " + err.Error()
	}

	//detaching network
	if model.GetNodeInfo().Overlay {
		_ = requests.DetachNetworkFromTask(service.Sname, service.Instance)
	}

	r.channelLock.Lock()
	delete(r.killQueue, taskId)
	r.channelLock.Unlock()
	_ = r.removeContainer(container)

	r.unmountVolumes(taskId)
	statusChangeNotificationHandler(service)
}

// unmountVolumes unpublishes and unstages the CSI volumes of taskId, after
// its container has been removed. Calling it again does nothing, so the
// paths that stop a container can order it against the status notification
// and still be covered by the deferred call.
func (r *ContainerRuntime) unmountVolumes(taskId string) {
	r.channelLock.Lock()
	mv, hasMounts := r.mountedVolumes[taskId]
	delete(r.mountedVolumes, taskId)
	r.channelLock.Unlock()
	if hasMounts {
		csi.UnmountVolumes(mv)
	}
}

func getTotalCpuUsageByPid(pid int32) (float64, error) {
	totCpu := 0.0
	procs, err := process.NewProcess(pid)
	if err != nil {
		logger.ErrorLogger("ERROR: %v", err)
		return 0, err
	}

	children, err := procs.Children()
	if err != nil {
		return 0, err
	}

	for _, child := range children {
		cpuUsage, err := child.CPUPercent()
		if err != nil {
			logger.ErrorLogger("ERROR: %v", err)
			return 0, err
		}
		totCpu += cpuUsage
	}
	return totCpu / float64(model.GetNodeInfo().CpuCores), nil
}

func (r *ContainerRuntime) ResourceMonitoring(every time.Duration, notifyHandler func(res []model.Resources)) {
	//start container monitoring service
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for range ticker.C {
		// a deployment may still connect
		if !r.connected() {
			continue
		}
		deployedContainers, err := r.containerClient.Containers(r.ctx)
		if err != nil {
			logger.ErrorLogger("Unable to fetch running containers: %v", err)
		}

		resourceList := make([]model.Resources, 0)

		for _, container := range deployedContainers {
			task, err := container.Task(r.ctx, nil)
			if err != nil {
				logger.ErrorLogger("Unable to fetch container task: %v", err)

				info, err := container.Info(r.ctx)
				if err != nil {
					logger.ErrorLogger("Unable to fetch container info: %v", err)
					continue
				}

				// if container created less than 10 seconds ago, then skip removal
				if time.Since(info.CreatedAt) < 10*time.Second {
					logger.InfoLogger("Skipping container %s, it is still starting up", container.ID())
					continue
				}

				_ = r.removeContainer(container)
				continue
			}

			cpuUsage, err := getTotalCpuUsageByPid(int32(task.Pid()))
			if err != nil {
				sysInfo, err := pidusage.GetStat(int(task.Pid()))
				if err != nil {
					logger.ErrorLogger("Unable to fetch task info: %v", err)
					continue
				}
				cpuUsage = sysInfo.CPU / float64(model.GetNodeInfo().CpuCores)
			}

			memUsage, err := r.getContainerMemoryUsage(container.ID(), int(task.Pid()))
			if err != nil {
				logger.ErrorLogger("Unable to fetch container Memory: %v", err)
				memUsage = 0
			}

			containerMetadata, err := container.Info(r.ctx)
			if err != nil {
				logger.ErrorLogger("Unable to fetch container metadata: %v", err)
				continue
			}

			taskId, ok := containerMetadata.Labels[TASK_ID_LABEL]
			if !ok {
				logger.WarnLogger("Unable to fetch task id for container %s", container.ID())
				continue
			}

			currentsnapshotter := r.containerClient.SnapshotService(containerMetadata.Snapshotter)
			usage, err := currentsnapshotter.Usage(r.ctx, containerMetadata.SnapshotKey)
			if err != nil {
				logger.ErrorLogger("Unable to fetch task disk usage: %v", err)
			}

			resourceList = append(resourceList, model.Resources{
				Cpu:      fmt.Sprintf("%f", cpuUsage),
				Memory:   fmt.Sprintf("%f", memUsage),
				Disk:     fmt.Sprintf("%d", usage.Size),
				Sname:    taskid.ExtractServiceName(taskId),
				Runtime:  string(model.CONTAINER_RUNTIME),
				Logs:     logutils.GetLogs(taskId),
				Instance: taskid.ExtractInstanceNumber(taskId),
				Status:   r.taskStatus(task),
			})
		}
		resourceList = append(resourceList, model.InstantiatingResources(model.CONTAINER_RUNTIME)...)
		//NOTIFY WITH THE CURRENT CONTAINERS STATUS
		notifyHandler(resourceList)
	}
}

// taskStatus maps the containerd ProcessStatus of a running task onto the Oakestra
// service statuses. Paused/Pausing have no Oakestra equivalent: a workload managed by
// Oakestra can only end up there if someone paused it manually, so it is reported as a
// failure rather than being silently treated as healthy.
func (r *ContainerRuntime) taskStatus(task ctd.Task) string {
	status, err := task.Status(r.ctx)
	if err != nil {
		logger.ErrorLogger("Unable to fetch task status: %v", err)
		return model.SERVICE_UNKNOWN
	}

	switch status.Status {
	case ctd.Running:
		return model.SERVICE_RUNNING
	case ctd.Created:
		return model.SERVICE_CREATED
	case ctd.Stopped:
		// The exit watcher in startContainer() emits the authoritative terminal status
		if status.ExitStatus != 0 {
			return model.SERVICE_FAILED
		}
		return model.SERVICE_DEAD
	case ctd.Paused, ctd.Pausing:
		logger.WarnLogger("Task %s is %s, reporting it as failed", task.ID(), status.Status)
		return model.SERVICE_FAILED
	default:
		logger.WarnLogger("Unrecognized containerd task status %q for task %s", status.Status, task.ID())
		return model.SERVICE_UNKNOWN
	}
}

func (r *ContainerRuntime) forceContainerCleanup() {
	deployedContainers, err := r.containerClient.Containers(r.ctx)
	if err != nil {
		logger.ErrorLogger("Unable to fetch running containers: %v", err)
	}
	for _, container := range deployedContainers {
		_ = r.removeContainer(container)
	}
}

func (r *ContainerRuntime) removeContainer(container ctd.Container) error {
	if container == nil {
		logger.WarnLogger("Container is nil, nothing to remove")
		return nil
	}

	logger.InfoLogger("Cleaning up container: %s", container.ID())
	containerMetadata, err := container.Info(r.ctx)
	if err != nil {
		logger.ErrorLogger("Unable to fetch container metadata: %v", err)
	}

	//kill task
	task, err := container.Task(r.ctx, nil)
	if err == nil {
		err := killTask(r.ctx, task, container)
		if err != nil {
			logger.ErrorLogger("Unable to kill task: %v", err)
		}
	}

	//remove snapshotter
	if containerMetadata.Snapshotter != "" {
		currentsnapshotter := r.containerClient.SnapshotService(containerMetadata.Snapshotter)
		if currentsnapshotter != nil {
			err = currentsnapshotter.Remove(r.ctx, containerMetadata.SnapshotKey)
			if err != nil {
				logger.WarnLogger("Unable to remove snapshotter %s: %v", containerMetadata.Snapshotter, err)
			}
			err = currentsnapshotter.Close()
			if err != nil {
				logger.WarnLogger("Unable to close snapshotter %s: %v", containerMetadata.Snapshotter, err)
			}
		}
	}

	// remove container
	err = container.Delete(r.ctx)
	if err != nil {
		logger.ErrorLogger("Unable to delete container: %v", err)
		return err
	}

	return nil
}

func (r *ContainerRuntime) getContainerMemoryUsage(containerID string, pid int) (float64, error) {
	//trying fetching memory using CGROUP_V1 path
	mem, err := docker.CgroupMem(containerID, CGROUPV1_BASE_MEM)
	if err != nil {
		//trying fetching memory using CGROUP_V2 path
		mem, err = docker.CgroupMem(containerID, CGROUPV2_BASE_MEM)
		if err != nil {
			//unable to get memory usage from CGROUPS, likely disabled. Defaulting to PID memory consumption
			sysInfo, err := pidusage.GetStat(pid)
			if err != nil {
				return 0, err
			}
			return sysInfo.Memory, nil
		}
	}
	if model.GetNodeInfo().MemoryMB == 0 {
		return 100, nil
	}
	return float64(mem.MemUsageInBytes) / float64(model.GetNodeInfo().MemoryMB*1024*1024), nil
}

func withCustomResolvConf(src string) func(context.Context, oci.Client, *containers.Container, *oci.Spec) error {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		s.Mounts = append(s.Mounts, specs.Mount{
			Destination: "/etc/resolv.conf",
			Type:        "bind",
			Source:      src,
			Options:     []string{"rbind", "ro"},
		})
		return nil
	}
}

// withCSIVolumeMounts returns an OCI SpecOpt that bind-mounts each CSI-published
// volume into the container at the path specified by MountedVolume.MountPath.
// If MountPath is empty the volume is mounted at /mnt/csi/<volumeID>.
func withCSIVolumeMounts(mounts []csi.MountedVolume) func(context.Context, oci.Client, *containers.Container, *oci.Spec) error {
	return func(_ context.Context, _ oci.Client, _ *containers.Container, s *oci.Spec) error {
		for _, mv := range mounts {
			dest := mv.MountPath
			if dest == "" {
				dest = "/mnt/csi/" + mv.VolumeID
			}
			s.Mounts = append(s.Mounts, specs.Mount{
				Destination: dest,
				Type:        "bind",
				Source:      mv.TargetPath,
				Options:     []string{"rbind", "rw"},
			})
			logger.InfoLogger("CSI volume %s bind-mounted %s -> %s", mv.VolumeID, mv.TargetPath, dest)
		}
		return nil
	}
}

func getResolveConfFile() (string, error) {
	//check if /run/systemd/resolve/resolv.conf exists and use that
	if _, err := os.Stat("/run/systemd/resolve/resolv.conf"); err == nil {
		logger.InfoLogger("Using systemd-resolved resolv.conf")
		return "/run/systemd/resolve/resolv.conf", nil
	}

	file, err := os.CreateTemp("/tmp", "oakestra-resolv-conf")
	if err != nil {
		logger.ErrorLogger("Unable to create temp resolv file: %v", err)
		return "", err
	}
	defer func() {
		if err := file.Close(); err != nil {
			logger.ErrorLogger("Unable to close temp resolv file: %v", err)
		}
	}()
	_, err = file.WriteString("nameserver 8.8.8.8\n")
	if err != nil {
		logger.ErrorLogger("Unable to write temp resolv file: %v", err)
		return "", err
	}
	_ = file.Chmod(0444)
	return file.Name(), err
}

func killTask(ctx context.Context, task ctd.Task, container ctd.Container) error {
	//removing the task
	p, err := task.LoadProcess(ctx, task.ID(), nil)
	if err != nil {
		logger.ErrorLogger("ERROR deleting the task, LoadProcess: %v", err)
		return err
	}
	_, err = p.Delete(ctx, ctd.WithProcessKill)
	if err != nil {
		logger.ErrorLogger("ERROR deleting the task, Delete: %v", err)
		return err
	}
	_, _ = task.Delete(ctx)
	_ = container.Delete(ctx)

	logger.ErrorLogger("Task %s terminated", task.ID())
	return nil
}

const containerIdMaxLen = 76

var (
	containerIdHashEncoding = base32.NewEncoding(
		"abcdefghijklmnopqrstuvwxyz234567",
	).WithPadding(base32.NoPadding)

	invalidContainerIdChars = regexp.MustCompile(`[^a-zA-Z0-9._-]`)
	containerIdSeparators   = regexp.MustCompile(`[._-]+`)
)

// convertTaskIdToContainerId converts taskId into a valid containerd identifier.
// See // See https://github.com/containerd/containerd/blob/v1.7.28/identifiers/validate.go.
// The generated identifier:
//   - is at most 76 characters long;
//   - contains only ASCII letters, digits, dots, underscores, and hyphens;
//   - starts and ends with an ASCII letter or digit;
//   - contains no consecutive separators;
//   - uses lowercase characters in its readable prefix; and
//   - includes a 100-bit base32-encoded prefix of the SHA-256 hash of the
//     original task ID to make collisions unlikely.
//
// Invalid characters are removed and runs of separators are normalized to a
// single dot. If no readable prefix remains, the hash alone is returned.
func convertTaskIdToContainerId(taskId string) string {
	hashBytes := sha256.Sum256([]byte(taskId))
	// At this point hashString is 52 characters long which is too long to be useful, so we truncate it.
	// This should still make collisions very unlikely.
	hashString := containerIdHashEncoding.EncodeToString(hashBytes[:])[:20]

	safeTaskId := strings.ToLower(
		invalidContainerIdChars.ReplaceAllString(taskId, ""),
	)
	safeTaskId = containerIdSeparators.ReplaceAllString(safeTaskId, ".")
	safeTaskId = strings.Trim(safeTaskId, "._-")

	maxPrefixLen := containerIdMaxLen - len(hashString) - 1
	if len(safeTaskId) > maxPrefixLen {
		safeTaskId = safeTaskId[:maxPrefixLen]
	}

	// Truncation may leave a separator at the end of the readable prefix.
	safeTaskId = strings.TrimRight(safeTaskId, "._-")

	// This ensures the container id doesn't end up being '.<hash>' which would be an illegal start with a separator.
	if safeTaskId == "" {
		return hashString
	}

	return safeTaskId + "." + hashString
}

// selectBestGPUs selects up to 'requested' GPUs based on available memory.
// Returns GPU indices sorted by most available memory first. It reads the same
// nvidia-smi snapshot the node reports as gpu_vram_free, so the GPUs picked here
// are the ones the scheduler's VRAM check counted on.
func selectBestGPUs(requested int) ([]int, error) {
	gpus, err := gpu.QueryAll()
	if err != nil {
		return nil, fmt.Errorf("failed to query GPUs: %w", err)
	}
	if len(gpus) == 0 {
		return nil, fmt.Errorf("no GPUs available")
	}

	numGPUs := requested
	if numGPUs > len(gpus) {
		logger.WarnLogger("Requested %d GPUs but only %d available, using %d", requested, len(gpus), len(gpus))
		numGPUs = len(gpus)
	}

	for _, g := range gpus {
		logger.InfoLogger("GPU %d: %.0f MiB free / %.0f MiB total", g.Index, g.MemFree, g.MemTotal)
	}

	sort.SliceStable(gpus, func(i, j int) bool { return gpus[i].MemFree > gpus[j].MemFree })

	selected := make([]int, 0, numGPUs)
	for _, g := range gpus[:numGPUs] {
		selected = append(selected, g.Index)
	}
	return selected, nil
}
