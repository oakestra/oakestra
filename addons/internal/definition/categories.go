package definition

import (
	"slices"
	"strings"
)

// CategoryInfo describes one catalog category. Name is what definitions carry, Label and
// Description are for people. The marketplace serves the list, so clients don't keep their own.
type CategoryInfo struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description"`
}

// CategoryOther is where the marketplace files addons without a category or with one this
// version doesn't know.
const CategoryOther = "other"

// categories is in display order. Adding one is cheap, since older marketplaces still accept
// it (see Addon.Category). Renaming or removing one makes published definitions fail
// `addonctl validate`, so they need updating in the same change.
var categories = []CategoryInfo{
	{"observability", "Observability", "Metrics, logs, traces, dashboards and alerting"},
	{"networking", "Networking", "Overlays, proxies, DNS, ingress and tunnels"},
	{"storage", "Storage", "Volumes, object storage, backups and replication"},
	{"data", "Data & messaging", "Databases, message brokers, streaming and data pipelines"},
	{"security", "Security", "Authentication, secrets, scanning and policy enforcement"},
	{"scheduling", "Scheduling & placement", "Custom schedulers, placement policies and autoscaling"},
	{"ai", "AI & machine learning", "Inference, model serving and federated learning"},
	{"iot", "IoT & devices", "Device gateways, protocol bridges and sensor integrations"},
	{"developer-tools", "Developer tools", "CI/CD, testing, debugging and deployment helpers"},
	{"management", "Management", "Admin UIs, automation and extra pages for operating Oakestra"},
	{CategoryOther, "Other", "Anything that does not fit another category"},
}

// Categories returns the known categories in display order.
func Categories() []CategoryInfo {
	return slices.Clone(categories)
}

// IsKnownCategory reports whether name is one of Categories.
func IsKnownCategory(name string) bool {
	return slices.ContainsFunc(categories, func(c CategoryInfo) bool { return c.Name == name })
}

// ListedCategory is the category the marketplace files an addon under: its own if known,
// CategoryOther otherwise.
func ListedCategory(category string) string {
	if IsKnownCategory(category) {
		return category
	}
	return CategoryOther
}

// CheckCategory is the authoring-time check that Validate leaves out on purpose (see
// Addon.Category): it rejects a category that isn't one of Categories. Validate already
// reports malformed categories, so this only reports well-formed unknown ones; run both.
func CheckCategory(a *Addon) Errors {
	if a.Category == "" || IsKnownCategory(a.Category) || categoryProblem(a.Category) != "" {
		return nil
	}
	names := make([]string, len(categories))
	for i, c := range categories {
		names[i] = c.Name
	}
	var errs Errors
	return errs.add("category", "%q is not a known category, use one of: %s", a.Category, strings.Join(names, ", "))
}
