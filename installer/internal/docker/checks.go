package docker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

type installation struct {
	dockerPath string
	compose    bool
}

func checkInstallation(ctx context.Context) (installation, error) {
	unitLoaded, err := systemd.UnitLoaded(ctx, dockerUnit)
	if err != nil {
		return installation{}, err
	}

	dockerPath, err := exec.LookPath("docker")
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return installation{}, fmt.Errorf("locate Docker CLI: %w", err)
	}

	switch {
	case dockerPath == "" && !unitLoaded:
		return installation{}, nil
	case dockerPath == "":
		return installation{}, fmt.Errorf("Docker CLI is missing from PATH for the existing %s unit", dockerUnit)
	case !unitLoaded:
		return installation{}, fmt.Errorf("found Docker CLI at %q without a local %s unit", dockerPath, dockerUnit)
	}

	err = command.RunSilent(ctx, dockerPath, "compose", "version")
	if command.IsContextError(err) {
		return installation{}, err
	}
	return installation{dockerPath: dockerPath, compose: err == nil}, nil
}

func checkInstalledCompose(ctx context.Context) (string, error) {
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		return "", fmt.Errorf("find Docker CLI after installation: %w", err)
	}

	if err := command.RunForwarded(ctx, dockerPath, "compose", "version"); err != nil {
		return "", fmt.Errorf("check Docker Compose after installation: %w", err)
	}
	return dockerPath, nil
}
