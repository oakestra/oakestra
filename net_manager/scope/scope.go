// Package scope decides which services may talk to each other. Every service
// declares how far it is visible (inbound) and how far it may reach (outbound);
// a connection needs both ends to allow it.
package scope

import (
	"fmt"
	"slices"
)

// Level is how far a visibility rule extends. The levels nest: Shared includes
// App, which includes Service.
type Level string

const (
	// Service covers the services of the same app that share the service namespace.
	Service Level = "service"
	// App covers every service of the same app. It is the default.
	App Level = "app"
	// Shared covers the same app plus the apps listed in the rule.
	Shared Level = "shared"
	// Platform covers every app. It is valid inbound only.
	Platform Level = "platform"
)

// Rule is one direction of a service's visibility.
type Rule struct {
	Level Level `json:"scope,omitempty"`
	// Apps lists the other apps a Shared rule extends to, each as "appname.appns".
	Apps []string `json:"apps,omitempty"`
}

// Visibility is what a service declares: who may reach it and whom it may reach.
type Visibility struct {
	Inbound  Rule `json:"inbound"`
	Outbound Rule `json:"outbound"`
}

// Identity places a service in the naming hierarchy.
type Identity struct {
	AppName          string
	AppNamespace     string
	ServiceNamespace string
}

// App returns the "appname.appns" form used in Shared rules.
func (i Identity) App() string {
	return i.AppName + "." + i.AppNamespace
}

func (r Rule) level() Level {
	if r.Level == "" {
		return App
	}
	return r.Level
}

// Validate rejects rules that cannot be enforced.
func (v Visibility) Validate() error {
	if err := v.Inbound.validate("inbound", true); err != nil {
		return err
	}
	return v.Outbound.validate("outbound", false)
}

func (r Rule) validate(direction string, platformAllowed bool) error {
	switch r.level() {
	case Service, App:
		if len(r.Apps) > 0 {
			return fmt.Errorf("%s scope %q takes no app list", direction, r.level())
		}
	case Shared:
		if len(r.Apps) == 0 {
			return fmt.Errorf("%s scope \"shared\" needs at least one app", direction)
		}
	case Platform:
		if !platformAllowed {
			return fmt.Errorf("scope \"platform\" is valid inbound only")
		}
		if len(r.Apps) > 0 {
			return fmt.Errorf("%s scope \"platform\" takes no app list", direction)
		}
	default:
		return fmt.Errorf("unknown %s scope %q", direction, r.Level)
	}
	return nil
}

// covers reports whether a rule declared by owner extends to other.
func (r Rule) covers(owner, other Identity) bool {
	sameApp := owner.AppName == other.AppName && owner.AppNamespace == other.AppNamespace
	switch r.level() {
	case Service:
		return sameApp && owner.ServiceNamespace == other.ServiceNamespace
	case App:
		return sameApp
	case Shared:
		return sameApp || slices.Contains(r.Apps, other.App())
	case Platform:
		return true
	}
	return false
}

// Allowed reports whether src may open a connection to dst: the caller's
// outbound rule and the callee's inbound rule must both extend to the other
// side. A callee that is visible platform-wide is reachable by any caller whose
// outbound rule goes beyond its own service namespace.
func Allowed(src Identity, srcVis Visibility, dst Identity, dstVis Visibility) bool {
	if !dstVis.Inbound.covers(dst, src) {
		return false
	}
	if dstVis.Inbound.level() == Platform && srcVis.Outbound.level() != Service {
		return true
	}
	return srcVis.Outbound.covers(src, dst)
}
