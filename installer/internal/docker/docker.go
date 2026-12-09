package docker

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

const dockerUnit = "docker.service"

// Ensure makes the system Docker service and Compose available.
// An empty path with no error means the user declined installation.
func Ensure(ctx context.Context, logger *slog.Logger, autoConfirm bool) (string, error) {
	installed, err := checkInstallation(ctx)
	if err != nil {
		return "", err
	}

	dockerPath := installed.dockerPath
	if packages := installed.missingPackages(); len(packages) > 0 {
		confirmed, err := installPackages(ctx, logger, autoConfirm, packages, dockerPath == "")
		if err != nil || !confirmed {
			return "", err
		}

		dockerPath, err = checkInstalledCompose(ctx)
		if err != nil {
			return "", err
		}
	}

	if err := startEngine(ctx); err != nil {
		return "", err
	}
	return dockerPath, nil
}

func startEngine(ctx context.Context) error {
	active, err := systemd.UnitActive(ctx, dockerUnit)
	if err != nil || active {
		return err
	}

	if err := command.RunForwarded(ctx, "systemctl", "start", dockerUnit); err != nil {
		return fmt.Errorf("start %s: %w", dockerUnit, err)
	}
	return nil
}
