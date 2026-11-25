package handlers

import (
	"NetManager/env"
	"NetManager/logger"
	"NetManager/model"
	"NetManager/mqtt"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
)

type ContainerDeployTask struct {
	Pid            int    `json:"pid"`
	ServiceName    string `json:"serviceName"`
	Instancenumber int    `json:"instanceNumber"`
	PortMappings   string `json:"portMappings"`
	Runtime        string
	PublicAddr     string
	PublicPort     string
	Env            *env.Environment
	Writer         *http.ResponseWriter
	Finish         chan TaskReady
}

type TaskReady struct {
	IP   net.IP
	IPv6 net.IP
	Err  error
}

type deployTaskQueue struct {
	newTask chan *ContainerDeployTask
}

type DeployTaskQueue interface {
	NewTask(request *ContainerDeployTask)
}

var (
	once      sync.Once
	taskQueue deployTaskQueue
)

func NewDeployTaskQueue() DeployTaskQueue {
	once.Do(func() {
		taskQueue = deployTaskQueue{
			newTask: make(chan *ContainerDeployTask, 50),
		}
		go taskQueue.taskExecutor()
	})
	return &taskQueue
}

func (t *deployTaskQueue) NewTask(request *ContainerDeployTask) {
	t.newTask <- request
}

func (t *deployTaskQueue) taskExecutor() {
	for task := range t.newTask {
		// deploy the network stack in the container
		addr, addrv6, err := deploymentHandler(task)
		if err != nil {
			logger.ErrorLogger().Println("[ERROR]: ", err)
		}
		task.Finish <- TaskReady{
			IP:   addr,
			IPv6: addrv6,
			Err:  err,
		}
		// asynchronously update proxy tables
		updateInternalProxyDataStructures(task.Env, task.ServiceName, task.Instancenumber)
	}
}

func deploymentHandler(requestStruct *ContainerDeployTask) (net.IP, net.IP, error) {
	if err := validateDeploymentName(requestStruct.ServiceName); err != nil {
		return nil, nil, err
	}

	var addr, addrv6 net.IP
	var err error
	switch requestStruct.Runtime {
	case env.CONTAINER_RUNTIME:
		addr, addrv6, err = requestStruct.Env.AttachLegacy(
			requestStruct.Pid, requestStruct.ServiceName,
			requestStruct.Instancenumber, requestStruct.PortMappings,
		)
	case env.UNIKERNEL_RUNTIME:
		addr, addrv6, err = env.GetUnikernelNetDeployment().DeployNetwork(
			requestStruct.Pid, requestStruct.ServiceName,
			requestStruct.Instancenumber, requestStruct.PortMappings,
		)
	default:
		return nil, nil, fmt.Errorf("unknown networking runtime %q", requestStruct.Runtime)
	}
	if err != nil {
		return nil, nil, err
	}

	err = announceDeployment(requestStruct.ServiceName, requestStruct.Instancenumber, addr.String(), addrv6.String(), false)
	if err != nil {
		if requestStruct.Runtime == env.CONTAINER_RUNTIME {
			err = errors.Join(err, requestStruct.Env.DetachLegacy(requestStruct.ServiceName, requestStruct.Instancenumber))
		}
		return nil, nil, err
	}

	return addr, addrv6, nil
}

// validateDeploymentName checks that the service name has four dot-separated
// components.
func validateDeploymentName(name string) error {
	if parts := strings.Split(name, "."); len(parts) != 4 {
		return fmt.Errorf("invalid app name: %s", parts)
	}
	return nil
}

// announceDeployment publishes the instance's addresses and the worker's
// public endpoint over MQTT. If requireAck is true, a publish error or missing
// broker acknowledgement is returned to the caller.
func announceDeployment(name string, instance int, ipv4, ipv6 string, requireAck bool) error {
	return mqtt.NotifyDeploymentStatus(name, "DEPLOYED", instance, ipv4, ipv6,
		model.NetConfig.NodePublicAddress, model.NetConfig.NodePublicPort, requireAck)
}

// updateInternalProxyDataStructures refreshes the local service table and
// registers interest if the worker isn't already tracking the service.
func updateInternalProxyDataStructures(environment *env.Environment, name string, instance int) {
	if !mqtt.MqttIsInterestRegistered(name) {
		environment.RefreshServiceTable(name)
		mqtt.MqttRegisterInterest(name, environment, instance)
	}
}
