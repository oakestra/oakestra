package install

import (
	"context"
	"fmt"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

const (
	workerUnitDir      = "/etc/systemd/system"
	nodeEngineUnit     = "nodeengine.service"
	netManagerUnit     = "netmanager.service"
	nodeEngineUnitPath = workerUnitDir + "/" + nodeEngineUnit
	netManagerUnitPath = workerUnitDir + "/" + netManagerUnit
)

func stopSystemdUnits(ctx context.Context) error {
	for _, unitPath := range []string{nodeEngineUnitPath, netManagerUnitPath} {
		if err := systemd.StopUnitIfFileExists(ctx, unitPath); err != nil {
			return err
		}
	}
	return nil
}

func startSystemdUnits(ctx context.Context) error {
	if err := command.RunSilent(ctx, "systemctl", "start", nodeEngineUnit); err != nil {
		return fmt.Errorf("failed to start nodeengine systemd service: %w", err)
	}
	if err := command.RunSilent(ctx, "systemctl", "start", netManagerUnit); err != nil {
		return fmt.Errorf("failed to start netmanager systemd service: %w", err)
	}
	return nil
}
