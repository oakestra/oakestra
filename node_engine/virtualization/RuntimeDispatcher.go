package virtualization

import (
	"slices"
	"sync"
	"time"

	"go_node_engine/model"
	"go_node_engine/util/iotools"

	// make sure all runtimes are initialized
	_ "go_node_engine/virtualization/internal/containerd"
	_ "go_node_engine/virtualization/internal/crosvm"
	_ "go_node_engine/virtualization/internal/unikernel"

	virtrt "go_node_engine/virtualization/internal/runtime"
)

type RuntimeManager struct {
	info         virtrt.RuntimeInfo
	initializers map[string]func() virtrt.Runtime
	// started are the runtimes that have been initialized.
	startedMu sync.Mutex
	started   []virtrt.Runtime
}

func NewRuntimeManager() (*RuntimeManager, error) {
	runtimeDirPath, err := iotools.CreateOakestraRuntimeDir()
	if err != nil {
		return nil, err
	}

	stateDirPath, err := iotools.CreateOakestraStateDir()
	if err != nil {
		return nil, err
	}

	cacheDirPath, err := iotools.CreateOakestraCacheDir()
	if err != nil {
		return nil, err
	}

	info := virtrt.RuntimeInfo{
		RuntimeDirPath: runtimeDirPath,
		StateDirPath:   stateDirPath,
		CacheDirPath:   cacheDirPath,
	}

	manager := &RuntimeManager{info: info}
	onceInitializers := make(map[string]func() virtrt.Runtime)
	for name, initializer := range virtrt.GetInitializers() {
		onceInitializers[name] = sync.OnceValue(func() virtrt.Runtime {
			runtime := initializer(info)
			manager.startedMu.Lock()
			defer manager.startedMu.Unlock()
			manager.started = append(manager.started, runtime)
			return runtime
		})
	}
	manager.initializers = onceInitializers

	return manager, nil
}

// Usage reads what the instances of the runtimes in use have used. It starts no runtime:
// starting one removes the containers it finds.
func (m *RuntimeManager) Usage() []model.Usage {
	m.startedMu.Lock()
	started := slices.Clone(m.started)
	m.startedMu.Unlock()

	var usages []model.Usage
	for _, runtime := range started {
		if monitoring, ok := runtime.(virtrt.UsageMonitoring); ok {
			read := monitoring.Usage()
			now := time.Now()
			for i := range read {
				read[i].At = now
			}
			usages = append(usages, read...)
		}
	}
	return usages
}

func (m *RuntimeManager) GetRuntime(runtime model.RuntimeType) virtrt.RuntimeInterface {
	return m.initializers[string(runtime)]()
}

func (m *RuntimeManager) GetRuntimeMonitoring(runtime model.RuntimeType) virtrt.RuntimeMonitoring {
	return m.initializers[string(runtime)]()
}
