package p2p

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"
)

// What a service was deployed with is part of its custody records, which only its
// custodians hold. A node asked to describe the network's services therefore asks the
// other members for what they hold, and merges the answers: every node ends up with
// the same description, whichever node took the deployment.

// serviceDetail is what the custody records of one service say about it.
type serviceDetail struct {
	JobName   string          `json:"job_name"`
	Spec      json.RawMessage `json:"sla,omitempty"`
	AppDesc   string          `json:"application_desc,omitempty"`
	CreatedAt int64           `json:"created_at,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	RRIP      string          `json:"rr_ip,omitempty"`
	RREpoch   int             `json:"rr_epoch,omitempty"`
	// Addon is set when the service is part of an addon.
	Addon *AddonInfo `json:"addon,omitempty"`
	// Pending lists the instances parked because no node could take them, with the
	// reason given at the most recent attempt (the one with the highest generation).
	Pending       []int  `json:"pending,omitempty"`
	PendingDetail string `json:"pending_detail,omitempty"`
	PendingGen    int    `json:"pending_generation,omitempty"`
	// Placements says where each instance was last placed, by instance number. A node
	// running an earlier version does not send it.
	Placements map[int]placement `json:"placements,omitempty"`
}

// placement is the host one custody record names for its instance.
type placement struct {
	Host       string `json:"host,omitempty"` // "" while pending
	Generation int    `json:"generation,omitempty"`
}

const (
	// detailsMaxAge is how long a merged view is reused. A dashboard asks for
	// applications and services in one go; they are answered from one round of
	// questions to the other members.
	detailsMaxAge = 2 * time.Second
	// detailsTimeout bounds how long a member may take to answer. What a slow member
	// holds is left out of this answer.
	detailsTimeout = 3 * time.Second
)

type detailsCache struct {
	mu      sync.Mutex
	view    map[string]serviceDetail
	fetched time.Time
	// partial records that a member did not answer while this view was built, so
	// a service absent from it may still be running somewhere.
	partial bool
}

func (d *detailsCache) invalidate() {
	d.mu.Lock()
	d.view = nil
	d.mu.Unlock()
}

// merge folds what another custody record or another node says about the same service
// into d. The result does not depend on the order the pieces arrive in.
func (d serviceDetail) merge(o serviceDetail) serviceDetail {
	if len(d.Spec) == 0 {
		d.Spec = o.Spec
	}
	if d.AppDesc == "" {
		d.AppDesc = o.AppDesc
	}
	if d.CreatedBy == "" {
		d.CreatedBy = o.CreatedBy
	}
	if d.Addon == nil {
		d.Addon = o.Addon
	}
	if d.CreatedAt == 0 || (o.CreatedAt != 0 && o.CreatedAt < d.CreatedAt) {
		d.CreatedAt = o.CreatedAt
	}
	// the address with the higher epoch is the current one
	if d.RRIP == "" || (o.RRIP != "" && (o.RREpoch > d.RREpoch || (o.RREpoch == d.RREpoch && o.RRIP < d.RRIP))) {
		d.RRIP, d.RREpoch = o.RRIP, o.RREpoch
	}
	for _, instance := range o.Pending {
		if !slices.Contains(d.Pending, instance) {
			d.Pending = append(d.Pending, instance)
		}
	}
	sort.Ints(d.Pending)
	newer := o.PendingGen > d.PendingGen || (o.PendingGen == d.PendingGen && o.PendingDetail > d.PendingDetail)
	if o.PendingDetail != "" && (d.PendingDetail == "" || newer) {
		d.PendingDetail, d.PendingGen = o.PendingDetail, o.PendingGen
	}
	// custody records can lag behind: the placement with the higher generation counts
	if len(o.Placements) > 0 {
		placements := maps.Clone(d.Placements)
		if placements == nil {
			placements = map[int]placement{}
		}
		for instance, p := range o.Placements {
			known, ok := placements[instance]
			if !ok || p.Generation > known.Generation || (p.Generation == known.Generation && p.Host > known.Host) {
				placements[instance] = p
			}
		}
		d.Placements = placements
	}
	return d
}

// localDetails describes the services this node holds custody records for.
func localDetails() map[string]serviceDetail {
	out := map[string]serviceDetail{}
	for _, rec := range LoadCustody() {
		d := serviceDetail{
			JobName: rec.Job.JobName, Spec: rec.Job.Spec, AppDesc: rec.Job.AppDesc,
			CreatedAt: rec.Job.CreatedAt, CreatedBy: rec.Job.CreatedBy,
			RRIP: rec.Job.RRIP, RREpoch: rec.Job.RREpoch, Addon: rec.Job.Addon,
			Placements: map[int]placement{rec.Job.Service.Instance: {rec.HostUUID, rec.Generation}},
		}
		if rec.Pending {
			d.Pending = []int{rec.Job.Service.Instance}
			d.PendingDetail, d.PendingGen = rec.Detail, rec.Generation
		}
		if known, ok := out[d.JobName]; ok {
			d = known.merge(d)
		}
		out[d.JobName] = d
	}
	return out
}

// detailsHandler answers another member with what this node's custody records say.
func (c *Controller) detailsHandler(w http.ResponseWriter, _ *http.Request) {
	local := localDetails()
	out := make([]serviceDetail, 0, len(local))
	for _, d := range local {
		out = append(out, d)
	}
	writeJSON(w, out)
}

// serviceDetails returns what the network's custody records say about each service, by
// job name: this node's records merged with those of every member that answers in
// time. Do not modify the returned map.
func (c *Controller) serviceDetails() map[string]serviceDetail {
	view, _ := c.serviceDetailsView(false)
	return view
}

// serviceDetailsView returns the merged view and whether every member answered while
// it was built. A view built without some of them is no proof that a service is gone,
// which is what a caller deciding on absence needs to know. With fresh set, the view
// is built again even when the cached one is still young: a service deployed a moment
// ago is worth one round of questions before a request is turned down for naming a
// service nobody reported. Do not modify the returned map.
func (c *Controller) serviceDetailsView(fresh bool) (map[string]serviceDetail, bool) {
	c.details.mu.Lock()
	if c.details.view != nil && !fresh && time.Since(c.details.fetched) < detailsMaxAge {
		view, partial := c.details.view, c.details.partial
		c.details.mu.Unlock()
		return view, !partial
	}
	c.details.mu.Unlock()

	view := localDetails()
	members, _ := c.nm.Members()
	ctx, cancel := context.WithTimeout(context.Background(), detailsTimeout)
	defer cancel()
	type answer struct {
		held    []serviceDetail
		replied bool
	}
	answers := make(chan answer, len(members))
	asked := 0
	for _, m := range members {
		if m.UUID == c.NodeUUID {
			continue
		}
		asked++
		go func(m MemberInfo) {
			var a answer
			defer func() { answers <- a }()
			url := fmt.Sprintf("%s://%s:%d/ctrl/details", c.scheme, m.IP(), c.ControlPort)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				return
			}
			resp, err := c.peers.Do(req)
			if err != nil {
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&a.held) != nil {
				return
			}
			a.replied = true
		}(m)
	}
	partial := false
	for ; asked > 0; asked-- {
		a := <-answers
		if !a.replied {
			partial = true
		}
		for _, d := range a.held {
			if known, ok := view[d.JobName]; ok {
				d = known.merge(d)
			}
			view[d.JobName] = d
		}
	}

	c.details.mu.Lock()
	c.details.view, c.details.fetched, c.details.partial = view, time.Now(), partial
	c.details.mu.Unlock()
	return view, !partial
}

// portalUserKey is the request context key of the portal user a relayed request
// comes from.
type portalUserKey struct{}

// callerOf says who a request to the API comes from, and whether they may change what
// runs. A request that was neither relayed by a portal nor made by an addon comes from
// the CLI on a member node, which may do everything.
func callerOf(r *http.Request) (name string, mayWrite bool) {
	if addon, isAddon := r.Context().Value(addonCallerKey{}).(string); isAddon {
		return addonCreatorPrefix + addon, true
	}
	user, relayed := r.Context().Value(portalUserKey{}).(PortalUser)
	if !relayed {
		return CreatedByCLI, true
	}
	return user.Name, authorize(user, http.MethodPost) == nil
}

// mayDeploy reports why the caller may not deploy an SLA. A privileged container, and
// one that mounts a directory of its host, has the run of the node it lands on: a
// portal user needs the Admin role to ask for either. The CLI on a member node may,
// since whoever runs it is root there already.
func mayDeploy(r *http.Request, sla []byte) error {
	user, relayed := r.Context().Value(portalUserKey{}).(PortalUser)
	if !relayed || slices.Contains(user.Roles, RoleAdmin) {
		return nil
	}
	services, err := ExpandSLA(sla)
	if err != nil {
		return nil // refused for what it is when it is deployed
	}
	for _, s := range services {
		if s.Service.Privileged {
			return fmt.Errorf("%s asks for a privileged container, which needs the %s role", s.JobName, RoleAdmin)
		}
		for _, v := range s.Service.Volumes {
			if v.CSIDriver == HostpathCSIDriver {
				return fmt.Errorf("%s mounts a directory of its host, which needs the %s role", s.JobName, RoleAdmin)
			}
		}
	}
	return nil
}

// shownSLA returns the SLA entry a service is shown with: what was submitted, with the
// address the service actually got, and without its environment for a caller who may
// only read (environment variables are where credentials end up).
func shownSLA(spec json.RawMessage, rrIP string, withEnvironment bool) json.RawMessage {
	var entry map[string]json.RawMessage
	if len(spec) == 0 || json.Unmarshal(spec, &entry) != nil {
		return nil
	}
	if !withEnvironment {
		delete(entry, "environment")
	}
	addresses := map[string]json.RawMessage{}
	_ = json.Unmarshal(entry["addresses"], &addresses)
	if rrIP != "" {
		addresses["rr_ip"], _ = json.Marshal(rrIP)
	}
	entry["addresses"], _ = json.Marshal(addresses)
	out, err := json.Marshal(entry)
	if err != nil {
		return nil
	}
	return out
}
