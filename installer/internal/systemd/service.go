package systemd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/oakestra/oakestra/installer/internal/command"
)

const LocalUnitDir = "/usr/local/lib/systemd/system"

// StopUnitIfFileExists stops the unit associated with an installed unit file.
func StopUnitIfFileExists(ctx context.Context, unitPath string) error {
	if _, err := os.Stat(unitPath); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect %s: %w", unitPath, err)
	}

	unitName := filepath.Base(unitPath)
	if err := command.RunForwarded(ctx, "systemctl", "stop", unitName); err != nil {
		return fmt.Errorf("stop %s: %w", unitName, err)
	}
	return nil
}

func Reload(ctx context.Context) error {
	if err := command.RunForwarded(ctx, "systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd units: %w", err)
	}
	return nil
}

func EnableAndStartUnit(ctx context.Context, unitName string) error {
	if err := command.RunForwarded(ctx, "systemctl", "enable", "--now", unitName); err != nil {
		return fmt.Errorf("enable and start %s: %w", unitName, err)
	}
	return nil
}
