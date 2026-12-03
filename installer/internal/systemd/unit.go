package systemd

import (
	"context"
	"fmt"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/command"
)

// UnitLoaded reports whether systemd could load the unit. A missing unit is
// reported separately from a unit that systemd cannot load.
func UnitLoaded(ctx context.Context, unitName string) (bool, error) {
	output, err := command.RunCaptured(ctx, "systemctl", "show", "--property=LoadState", "--value", unitName)
	if command.IsContextError(err) {
		return false, err
	}

	state := strings.TrimSpace(string(output))
	if state == "not-found" {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check %s: %w", unitName, err)
	}
	if state != "loaded" {
		return false, fmt.Errorf("%s has load state %q", unitName, state)
	}
	return true, nil
}

// UnitActive reports whether a unit is running and propagates cancellation.
func UnitActive(ctx context.Context, unitName string) (bool, error) {
	err := command.RunSilent(ctx, "systemctl", "is-active", "--quiet", unitName)
	if command.IsContextError(err) {
		return false, err
	}
	return err == nil, nil
}
