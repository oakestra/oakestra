package model

import "fmt"

// Visibility scopes. They nest: shared includes app, which includes service.
const (
	// ScopeService covers the services of the same app that share the service namespace.
	ScopeService = "service"
	// ScopeApp covers every service of the same app. It is the default.
	ScopeApp = "app"
	// ScopeShared covers the same app plus the apps listed in the rule.
	ScopeShared = "shared"
	// ScopePlatform covers every app. It is valid inbound only.
	ScopePlatform = "platform"
)

// VisibilityRule is one direction of a service's visibility.
type VisibilityRule struct {
	Scope string `json:"scope,omitempty"`
	// Apps lists the other apps a shared rule extends to, each as "appname.appns".
	Apps []string `json:"apps,omitempty"`
}

// Visibility is who may reach a service (inbound) and whom it may reach
// (outbound). The NetManager enforces it; the zero value means the service's
// own app, both ways.
type Visibility struct {
	Inbound  VisibilityRule `json:"inbound"`
	Outbound VisibilityRule `json:"outbound"`
}

// Validate rejects a visibility the NetManager could not enforce.
func (v Visibility) Validate() error {
	if err := v.Inbound.validate("inbound", true); err != nil {
		return err
	}
	return v.Outbound.validate("outbound", false)
}

func (r VisibilityRule) validate(direction string, platformAllowed bool) error {
	switch r.Scope {
	case "", ScopeService, ScopeApp:
	case ScopeShared:
		if len(r.Apps) == 0 {
			return fmt.Errorf("%s scope \"shared\" needs at least one app", direction)
		}
		return nil
	case ScopePlatform:
		if !platformAllowed {
			return fmt.Errorf("scope \"platform\" is valid inbound only")
		}
	default:
		return fmt.Errorf("unknown %s scope %q", direction, r.Scope)
	}
	if len(r.Apps) > 0 {
		return fmt.Errorf("%s scope %q takes no app list", direction, r.Scope)
	}
	return nil
}
