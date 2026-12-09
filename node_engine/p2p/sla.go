// Package p2p implements the NodeEngine side of peer-to-peer mode: SLA expansion,
// the distributed bid scheduler, IP allocation from the node's claimed
// block, SLA custodianship + failover, and the node control
// API.
package p2p

import (
	"encoding/json"
	"errors"
	"fmt"
	"go_node_engine/model"
)

// SLA mirrors the deployment descriptor accepted by the root system manager, so the
// exact same file works with `oak app create` against a root orchestrator or a p2p
// worker.
type SLA struct {
	SlaVersion   string           `json:"sla_version"`
	Applications []SLAApplication `json:"applications"`
}

type SLAApplication struct {
	Name      string `json:"application_name"`
	Namespace string `json:"application_namespace"`
	Desc      string `json:"application_desc"`
	// Microservices are kept as submitted, so a service can later be shown with
	// exactly what it was deployed with, keys unknown to this node included.
	Microservices []json.RawMessage `json:"microservices"`
}

type SLAMicroservice struct {
	Name           string       `json:"microservice_name"`
	Namespace      string       `json:"microservice_namespace"`
	Virtualization string       `json:"virtualization"`
	Code           string       `json:"code"`
	Cmd            []string     `json:"cmd"`
	Environment    []string     `json:"environment"`
	Port           string       `json:"port"`
	Memory         int          `json:"memory"`
	Vcpus          int          `json:"vcpus"`
	Vgpus          int          `json:"vgpus"`
	Storage        int          `json:"storage"`
	OneShot        bool         `json:"one_shot"`
	Privileged     bool         `json:"privileged"`
	Addresses      SLAAddresses `json:"addresses"`
	// Visibility scopes who may reach the service and whom it may reach;
	// omitted, both default to the service's own app.
	Visibility  model.Visibility `json:"visibility"`
	Constraints []SLAConstraint  `json:"constraints"`
	// Volumes are CSI-backed volumes; hosts must advertise each volume's csi_driver.
	Volumes []model.VolumeRequest `json:"volumes"`
	// RestartPolicy controls failover behaviour: "reschedule" (default) moves
	// the service to another node when its host dies; "none" opts out (one-shot jobs
	// default to none — they should not re-run on failover).
	RestartPolicy string `json:"p2p_restart_policy"`
}

// Restart policies.
const (
	RestartReschedule = "reschedule"
	RestartNone       = "none"
)

// SLAConstraint is a placement constraint. Only "direct" with a node is acted on: it
// pins the service to that member. Other types are accepted and have no effect.
type SLAConstraint struct {
	Type    string `json:"type"`
	Cluster string `json:"cluster"`
	Node    string `json:"node"`
}

// ConstraintDirect is the constraint type that names the node a service must run on.
const ConstraintDirect = "direct"

// pinnedNode returns the node the constraints pin a service to, or "" for none.
func pinnedNode(constraints []SLAConstraint) (string, error) {
	node := ""
	for _, constraint := range constraints {
		if constraint.Type != ConstraintDirect {
			continue
		}
		if constraint.Cluster != "" && constraint.Cluster != P2PClusterID {
			return "", fmt.Errorf("direct constraint names cluster %q, but a p2p network is the one cluster %q", constraint.Cluster, P2PClusterID)
		}
		if constraint.Node == "" {
			continue
		}
		if node != "" && node != constraint.Node {
			return "", fmt.Errorf("direct constraints name two nodes, %s and %s", node, constraint.Node)
		}
		node = constraint.Node
	}
	return node, nil
}

type SLAAddresses struct {
	RRIP string `json:"rr_ip"`
}

// DeployableService is one schedulable unit expanded from an SLA microservice.
type DeployableService struct {
	JobName       string        `json:"job_name"`       // app.appns.svc.svcns
	RRIP          string        `json:"rr_ip"`          // stable ServiceIP; from SLA or allocated
	RestartPolicy string        `json:"restart_policy"` // "reschedule" | "none"
	Service       model.Service `json:"service"`
	// Node is the UUID of the member the service is pinned to by a direct constraint.
	// A pinned service runs there or nowhere: it is never placed on another node.
	Node string `json:"node,omitempty"`
	// CreatedAt is when the service was created, in unix seconds. Of two services
	// that end up holding the same address, the one created first keeps it.
	CreatedAt int64 `json:"created_at,omitempty"`
	// RREpoch counts how often the service was given a new address. Wherever two
	// values of RRIP are seen for one service, the higher epoch is the current one.
	RREpoch int `json:"rr_epoch,omitempty"`
	// Spec is the microservice entry of the SLA the service was deployed with, as
	// submitted. AppDesc is the description of its application, and CreatedBy who
	// deployed it: a portal user, or CreatedByCLI.
	Spec      json.RawMessage `json:"sla,omitempty"`
	AppDesc   string          `json:"application_desc,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	// Addon is set on the services of an installed addon; see addons.go.
	Addon *AddonInfo `json:"addon,omitempty"`
}

// CreatedByCLI is who a service deployed on a node itself, not through a portal, was
// created by.
const CreatedByCLI = "cli"

// ShouldReschedule reports whether the job may be moved on host death.
func (d DeployableService) ShouldReschedule() bool {
	if d.RestartPolicy == RestartNone {
		return false
	}
	// One-shot jobs default to none: they must not silently re-run elsewhere.
	if d.RestartPolicy == "" && d.Service.OneShot {
		return false
	}
	return true
}

// runtimeFor maps SLA virtualization names onto NodeEngine runtime identifiers.
func runtimeFor(virt string) string {
	switch virt {
	case "container", "docker", "":
		return "docker"
	default:
		return virt // unikernel, crosvm, custom OCI runtimes pass through
	}
}

// ExpandSLA parses a deployment descriptor and expands every microservice into a
// DeployableService (job naming + per-service scheduling unit).
func ExpandSLA(data []byte) ([]DeployableService, error) {
	var sla SLA
	if err := json.Unmarshal(data, &sla); err != nil {
		return nil, fmt.Errorf("invalid SLA: %w", err)
	}
	if len(sla.Applications) == 0 {
		return nil, errors.New("SLA contains no applications")
	}
	out := make([]DeployableService, 0)
	for _, app := range sla.Applications {
		if app.Name == "" || app.Namespace == "" {
			return nil, errors.New("application_name and application_namespace are required")
		}
		for _, raw := range app.Microservices {
			var ms SLAMicroservice
			if err := json.Unmarshal(raw, &ms); err != nil {
				return nil, fmt.Errorf("invalid SLA: microservice of %s.%s: %w", app.Name, app.Namespace, err)
			}
			if ms.Name == "" || ms.Namespace == "" {
				return nil, errors.New("microservice_name and microservice_namespace are required")
			}
			for _, name := range []string{app.Name, app.Namespace, ms.Name, ms.Namespace} {
				if !nameSegment.MatchString(name) {
					return nil, fmt.Errorf("invalid name %q: application and microservice names and namespaces may only hold letters, digits, '_' and '-'", name)
				}
			}
			jobName := fmt.Sprintf("%s.%s.%s.%s", app.Name, app.Namespace, ms.Name, ms.Namespace)
			if err := ms.Visibility.Validate(); err != nil {
				return nil, fmt.Errorf("%s: visibility: %w", jobName, err)
			}
			node, err := pinnedNode(ms.Constraints)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", jobName, err)
			}
			out = append(out, DeployableService{
				JobName:       jobName,
				Node:          node,
				RRIP:          ms.Addresses.RRIP,
				RestartPolicy: ms.RestartPolicy,
				Spec:          raw,
				AppDesc:       app.Desc,
				Service: model.Service{
					JobID:      jobName,
					Sname:      jobName,
					Instance:   0,
					Image:      ms.Code,
					Commands:   ms.Cmd,
					Env:        ms.Environment,
					Ports:      ms.Port,
					Runtime:    runtimeFor(ms.Virtualization),
					Vcpus:      ms.Vcpus,
					Vgpus:      ms.Vgpus,
					Memory:     ms.Memory,
					Storage:    ms.Storage,
					OneShot:    ms.OneShot,
					Visibility: ms.Visibility,
					Privileged: ms.Privileged,
					Volumes:    ms.Volumes,
				},
			})
		}
	}
	return out, nil
}
