package runtime

import (
	"go_node_engine/model"
	"time"
)

type RuntimeInfo struct {
	RuntimeDirPath string
	StateDirPath   string
	CacheDirPath   string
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

// UsageMonitoring is a runtime that can read what its instances use without changing
// anything, which p2p mode asks for on its own cycle.
type UsageMonitoring interface {
	Usage() []model.Usage
}

type RuntimeMonitoring interface {
	ResourceMonitoring(every time.Duration, notifyHandler func(res []model.Resources))
}
