package p2p

import (
	"go_node_engine/internal/store"
	"go_node_engine/model"
	"strings"
	"testing"
)

// restarted returns the controller of the same node after its daemon started again:
// what was persisted is there, what was held in memory is not. The returned slice
// collects what it starts.
func restarted(c *Controller) (*Controller, *[]model.Service) {
	started := &[]model.Service{}
	return &Controller{
		NodeUUID:  c.NodeUUID,
		ipam:      c.ipam,
		peers:     c.peers,
		scheme:    c.scheme,
		nm:        c.nm,
		runInline: true,
		statuses:  map[instanceKey]instanceStatus{},
		DeployFn: func(svc model.Service) error {
			*started = append(*started, svc)
			return nil
		},
		UndeployFn: func(string, int) error { return model.ErrInstanceNotRunning },
	}, started
}

func TestRestartDoesNotRunAFinishedJobAgain(t *testing.T) {
	c, nm, _ := newSingleNodeMesh(t)
	oneShot := strings.Replace(scalingSLA, `"vcpus":1`, `"vcpus":1,"one_shot":true`, 1)
	c.DeploySLA([]byte(oneShot), false)
	records, _ := store.Load()
	job := records[0].Service
	job.Status, job.StatusDetail = model.SERVICE_COMPLETED, "Container exited with code 0"
	c.ReportStatus(job)

	// twice: what one restart keeps, the next one still has to know
	for restart := 1; restart <= 2; restart++ {
		var started *[]model.Service
		c, started = restarted(c)
		c.ReconcileP2P()
		if len(*started) != 0 {
			t.Fatalf("restart %d ran the finished job again", restart)
		}
		listed := nm.instances(scalingJob)
		if len(listed) != 1 || listed[0].Status != StatusCompleted || listed[0].StatusDetail != job.StatusDetail {
			t.Fatalf("restart %d: listed as %+v", restart, listed)
		}
	}

	if err := c.Undeploy(scalingJob, 0); err != nil {
		t.Fatalf("removing the finished job: %v", err)
	}
	if records, _ := store.Load(); len(records) != 0 {
		t.Errorf("deployment record left behind: %+v", records)
	}
}

// Only a job that finished stays stopped: one that was cut off by the restart, and a
// service that exited, are started again.
func TestRestartStartsWhatHasNotFinished(t *testing.T) {
	for name, status := range map[string]string{
		"still running": "",
		"failed":        model.SERVICE_DEAD,
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := newSingleNodeMesh(t)
			c.DeploySLA([]byte(scalingSLA), false)
			records, _ := store.Load()
			job := records[0].Service
			job.Status = status
			c.ReportStatus(job)

			after, started := restarted(c)
			after.ReconcileP2P()
			if len(*started) != 1 {
				t.Errorf("started %d times", len(*started))
			}
		})
	}
}
