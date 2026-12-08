package p2p

import "go_node_engine/model"

// Statuses of an instance, as its host advertises them and the node API reports them.
// They are the deployment statuses of the root orchestrator, so a client reads the same
// names in both modes (libraries/oakestra-utils, types/statuses.py, DeploymentStatus).
//
// CREATED and UNDEPLOYED of that list do not appear: an instance goes from CREATING
// straight to RUNNING, and one that was undeployed is no longer listed.
const (
	// StatusCreating: a node accepted the instance and is preparing it (pulling the
	// image, publishing volumes, creating the container). Nothing runs yet.
	StatusCreating = model.SERVICE_CREATING
	// StatusRunning: the container was started.
	StatusRunning = model.SERVICE_RUNNING
	// StatusFailed: the instance could not be started, or the runtime reported it failed.
	StatusFailed = model.SERVICE_FAILED
	// StatusDead: the container exited and the service is not a one-shot, or it is one
	// and exited with an error.
	StatusDead = model.SERVICE_DEAD
	// StatusCompleted: the container of a one-shot service exited successfully.
	StatusCompleted = model.SERVICE_COMPLETED
)

// StatusPending is the status of a service no node can take right now. It is a status
// of the service, not of an instance: a parked service has no instance. The root
// orchestrator has several negative scheduling statuses for this; a p2p network has one,
// and the reason is in the status detail.
const StatusPending = "PENDING"

// Outcomes of placing one instance, in DeployResult.Status.
const (
	// ResultScheduled: a node accepted the instance and is creating it.
	ResultScheduled = "SCHEDULED"
	// ResultPending: no node can take it right now; it is parked and retried.
	ResultPending = StatusPending
	// ResultExists: the service exists already and was left as it is.
	ResultExists = "EXISTS"
	// ResultError: the request could not be carried out.
	ResultError = "ERROR"
)

// creatingDetail is what an instance reports while its host prepares it.
const creatingDetail = "Pulling the image and preparing volumes"
