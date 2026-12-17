package p2p

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go_node_engine/util/iotools"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// CustodyRecord is the SLA copy held by a job's custodians so the job survives its host
// dying. There is one record per instance of a job (Job.Service.Instance), since
// instances are placed, failed over and removed independently. Pending=true parks an
// unschedulable instance for retry.
type CustodyRecord struct {
	Job        DeployableService `json:"job"`
	HostUUID   string            `json:"host_uuid"`  // "" while pending (no host yet)
	Generation int               `json:"generation"` // bumped on every (re)schedule
	Pending    bool              `json:"pending"`
	// Detail says why a pending instance could not be placed at the last attempt.
	Detail string `json:"detail,omitempty"`
}

var custodyMu sync.Mutex

func custodyDir() (string, error) {
	dir, err := iotools.CreateOakestraStateDir()
	if err != nil {
		return "", err
	}
	sub := filepath.Join(dir, "custodian")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		return "", err
	}
	return sub, nil
}

func custodyPath(jobName string, instance int) (string, error) {
	// The name becomes a file name, and a record can come from another member.
	if !validJobName(jobName) {
		return "", fmt.Errorf("invalid job name %q", jobName)
	}
	dir, err := custodyDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("%s.%d.json", jobName, instance)), nil
}

// SaveCustody persists (or updates) the custody record for one instance of a job.
func SaveCustody(rec CustodyRecord) error {
	custodyMu.Lock()
	defer custodyMu.Unlock()
	path, err := custodyPath(rec.Job.JobName, rec.Job.Service.Instance)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// DeleteCustody removes the custody copy of one instance (on undeploy). It goes by
// what the files hold, not by their names: a record written by an earlier version sits
// under another file name, and would otherwise be loaded forever and never removed.
func DeleteCustody(jobName string, instance int) {
	custodyMu.Lock()
	defer custodyMu.Unlock()
	if path, err := custodyPath(jobName, instance); err == nil {
		_ = os.Remove(path)
	}
	dir, err := custodyDir()
	if err != nil {
		return
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec CustodyRecord
		if json.Unmarshal(data, &rec) == nil && rec.Job.JobName == jobName && rec.Job.Service.Instance == instance {
			_ = os.Remove(path)
		}
	}
}

// HoldsCustody reports whether this node holds a custody record of the instance.
func HoldsCustody(jobName string, instance int) bool {
	for _, rec := range LoadCustody() {
		if rec.Job.JobName == jobName && rec.Job.Service.Instance == instance {
			return true
		}
	}
	return false
}

// LoadCustody returns all custody records held by this node.
func LoadCustody() []CustodyRecord {
	custodyMu.Lock()
	defer custodyMu.Unlock()
	dir, err := custodyDir()
	if err != nil {
		return nil
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]CustodyRecord, 0)
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil {
			continue
		}
		var rec CustodyRecord
		if json.Unmarshal(data, &rec) == nil {
			out = append(out, rec)
		}
	}
	return out
}

// hrwScore is the Highest-Random-Weight hash of (job, node) — deterministic on every
// node, so all members agree on a job's custodian order with zero coordination.
func hrwScore(jobName, nodeUUID string) uint64 {
	sum := sha256.Sum256([]byte(jobName + "|" + nodeUUID))
	return binary.BigEndian.Uint64(sum[:8])
}

// HRWOrder ranks node UUIDs for a job, highest score first.
func HRWOrder(jobName string, nodeUUIDs []string) []string {
	ranked := append([]string(nil), nodeUUIDs...)
	sort.Slice(ranked, func(a, b int) bool {
		sa, sb := hrwScore(jobName, ranked[a]), hrwScore(jobName, ranked[b])
		if sa == sb {
			return ranked[a] < ranked[b]
		}
		return sa > sb
	})
	return ranked
}

// Custodians returns the job's custodian set: the host itself plus the top k−1 live
// nodes by HRW (host included by decision — it already stores what it runs).
func Custodians(jobName string, memberUUIDs []string, k int, hostUUID string) []string {
	if k < 1 {
		k = 1
	}
	out := []string{}
	if hostUUID != "" {
		out = append(out, hostUUID)
	}
	for _, uuid := range HRWOrder(jobName, memberUUIDs) {
		if len(out) >= k {
			break
		}
		if uuid == hostUUID {
			continue
		}
		out = append(out, uuid)
	}
	return out
}

// PrimaryLiveCustodian returns the node that owns rescheduling a job after its host died:
// the first node in HRW order that is alive and not the dead host. Because
// HRW is deterministic, every node computes the same answer — exactly one rescheduler.
func PrimaryLiveCustodian(jobName string, liveUUIDs []string, deadUUID string) string {
	for _, uuid := range HRWOrder(jobName, liveUUIDs) {
		if uuid != deadUUID {
			return uuid
		}
	}
	return ""
}

func (r CustodyRecord) String() string {
	state := "hosted@" + r.HostUUID
	if r.Pending {
		state = StatusPending
	}
	return fmt.Sprintf("%s.%d gen=%d %s", r.Job.JobName, r.Job.Service.Instance, r.Generation, state)
}
