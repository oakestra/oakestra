package runtime

import (
	"go_node_engine/internal/containercni"
	"go_node_engine/model"
	"time"
)

type RuntimeInfo struct {
	RuntimeDirPath string
	StateDirPath   string
	CacheDirPath   string
	ContainerCNI   *containercni.Plugin // nil keeps legacy container networking
}

type Runtime interface {
	RuntimeInterface
	RuntimeMonitoring
}

type RuntimeInterface interface {
	Deploy(service model.Service, statusChangeNotificationHandler func(service model.Service)) error
	Undeploy(sname string, instance int) error
	Stop()
}

type RuntimeMonitoring interface {
	ResourceMonitoring(every time.Duration, notifyHandler func(res []model.Resources))
}
