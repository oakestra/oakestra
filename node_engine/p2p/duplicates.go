package p2p

import (
	"go_node_engine/internal/store"
	"go_node_engine/logger"
	"time"
)

// duplicateCheckInterval is how often a node checks the registry for another live
// placement of an instance it hosts.
const duplicateCheckInterval = 15 * time.Second

// Duplicate placements arise when both sides of a network partition reschedule the same
// instance, when an assign succeeded on a host whose reply was lost and the coordinator
// placed it again, or when two nodes scale a service up at the same moment and pick the
// same instance number. Every node applies the same rule to the same registry, so all of
// them agree on the survivor without coordinating: the placement with the higher
// generation wins (it is the more recent scheduling decision), ties go to the lower
// node UUID, and every loser stops its own copy.

// placementWins reports whether placement a (generation, host) beats placement b.
func placementWins(genA int, hostA string, genB int, hostB string) bool {
	if genA != genB {
		return genA > genB
	}
	return hostA < hostB
}

// livePlacement returns the winning live placement of one instance of a job among
// registry entries, ignoring the given node. Other instances of the job are separate
// placements and do not count.
func livePlacement(entries []RegistryEntry, jobName string, instance int, ignore string) (host string, generation int, ok bool) {
	for _, e := range entries {
		if e.JobName != jobName || e.NodeUUID == ignore {
			continue
		}
		for _, inst := range e.Instances {
			if inst.InstanceNumber != instance {
				continue
			}
			if !ok || placementWins(inst.Generation, e.NodeUUID, generation, host) {
				host, generation, ok = e.NodeUUID, inst.Generation, true
			}
		}
	}
	return host, generation, ok
}

// duplicateLoop periodically resolves duplicate placements of the instances this node hosts.
func (c *Controller) duplicateLoop() {
	t := time.NewTicker(duplicateCheckInterval)
	defer t.Stop()
	for range t.C {
		c.resolveDuplicates()
		c.reconcileAddresses()
	}
}

// resolveDuplicates stops every local instance that loses to a live placement of the
// same instance elsewhere, and points this node's custody record at the survivor.
func (c *Controller) resolveDuplicates() {
	entries, err := c.nm.Services()
	if err != nil {
		return
	}
	records, err := store.Load()
	if err != nil {
		return
	}
	for _, rec := range records {
		if rec.DesiredState != store.DesiredRunning {
			continue
		}
		instance := rec.Service.Instance
		host, gen, ok := livePlacement(entries, rec.JobName, instance, c.NodeUUID)
		if !ok || placementWins(rec.Generation, c.NodeUUID, gen, host) {
			continue
		}
		logger.InfoLogger().Printf("p2p: %s.%d also runs on %s (gen %d vs our gen %d) — stopping our copy", rec.JobName, instance, host, gen, rec.Generation)
		if err := c.stopLocal(rec); err != nil {
			logger.ErrorLogger().Printf("p2p: could not stop duplicate %s.%d: %v", rec.JobName, instance, err)
			continue
		}
		for _, cust := range LoadCustody() {
			if cust.Job.JobName == rec.JobName && cust.Job.Service.Instance == instance && cust.HostUUID == c.NodeUUID {
				cust.HostUUID, cust.Generation = host, gen
				_ = SaveCustody(cust)
			}
		}
	}
}
