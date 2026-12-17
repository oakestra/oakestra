package p2p

import (
	"errors"
	"go_node_engine/internal/store"
	"go_node_engine/model"
	"sync"
	"testing"
)

// statusOf returns the advertised status of the one instance of scalingJob.
func statusOf(nm *registryNetManager) (status, detail string) {
	if inst := nm.instances(scalingJob); len(inst) == 1 {
		return inst[0].Status, inst[0].StatusDetail
	}
	return "", ""
}

// Preparing an instance can take many minutes (a model download). The create answers at
// once, the instance is listed as CREATING meanwhile, and RUNNING once it was started.
func TestCreateAnswersBeforeTheInstanceRuns(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.runInline = false
	release := make(chan struct{})
	c.DeployFn = func(model.Service) error { <-release; return nil }

	created := c.DeploySLA([]byte(scalingSLA), false)
	if len(created) != 1 || created[0].Status != ResultScheduled {
		t.Fatalf("create: %+v", created)
	}
	if status, detail := statusOf(nm); status != StatusCreating || detail == "" {
		t.Fatalf("while it is prepared: status %q, detail %q; want CREATING with a detail", status, detail)
	}
	if !c.hostsInstance(scalingJob, 0) {
		t.Fatal("no deployment record while the instance is prepared: a restart would lose it")
	}

	close(release)
	waitFor(t, "RUNNING", func() bool { s, _ := statusOf(nm); return s == StatusRunning })
	if _, detail := statusOf(nm); detail != "" {
		t.Errorf("a running instance still carries the detail %q", detail)
	}
}

// An instance that cannot be started stays listed on its node as FAILED, with the reason.
func TestAnInstanceThatCannotStartIsListedAsFailed(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.DeployFn = func(model.Service) error { return errors.New("NodePublishVolume: pull model failed") }

	if created := c.DeploySLA([]byte(scalingSLA), false); created[0].Status != ResultScheduled {
		t.Fatalf("create: %+v", created)
	}
	status, detail := statusOf(nm)
	if status != StatusFailed || detail != "NodePublishVolume: pull model failed" {
		t.Fatalf("status %q, detail %q; want FAILED with the runtime's reason", status, detail)
	}
	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatalf("removing the failed instance: %v", err)
	}
	if records, _ := store.Load(); len(records) != 0 {
		t.Errorf("deployment record left behind: %+v", records)
	}
}

// A client whose create was cut off asks again. The service is neither placed a second
// time nor refused.
func TestCreatingAnExistingServiceLeavesItAlone(t *testing.T) {
	c, nm, deployed := newSingleNodeMesh(t)
	rrIP := c.DeploySLA([]byte(scalingSLA), false)[0].RRIP

	again := c.DeploySLA([]byte(scalingSLA), false)
	if len(again) != 1 || again[0].Status != ResultExists || again[0].RRIP != rrIP {
		t.Fatalf("second create: %+v; want EXISTS with the service's address %s", again, rrIP)
	}
	if len(*deployed) != 1 || len(nm.instances(scalingJob)) != 1 {
		t.Errorf("%d start(s), %d instance(s); want the one from the first create", len(*deployed), len(nm.instances(scalingJob)))
	}
}

// Undeploying an instance that is still being prepared finds nothing to stop. Whatever
// is started afterwards must be stopped then, and nothing may stay behind.
func TestUndeployWhileAnInstanceIsBeingCreated(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	c.runInline = false
	release := make(chan struct{})
	c.DeployFn = func(model.Service) error { <-release; return nil }
	var mu sync.Mutex
	started, stopped := false, 0
	c.UndeployFn = func(string, int) error {
		mu.Lock()
		defer mu.Unlock()
		if !started {
			return model.ErrInstanceNotRunning
		}
		stopped++
		return nil
	}

	c.DeploySLA([]byte(scalingSLA), false)
	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	started = true
	mu.Unlock()
	close(release)

	waitFor(t, "the late container to be stopped", func() bool { mu.Lock(); defer mu.Unlock(); return stopped == 1 })
	waitFor(t, "the record to be gone", func() bool { return !c.hostsInstance(scalingJob, 0) })
	if left := nm.instances(scalingJob); len(left) != 0 {
		t.Errorf("registry still advertises %+v", left)
	}
}
