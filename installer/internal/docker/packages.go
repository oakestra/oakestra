package docker

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/enact"
	"github.com/oakestra/oakestra/installer/internal/pkgmanager"
)

const dockerRepository = "https://download.docker.com/linux/"

func (installed installation) missingPackages() []string {
	switch {
	case installed.dockerPath == "":
		return []string{"docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin"}
	case !installed.compose:
		return []string{"docker-compose-plugin"}
	default:
		return nil
	}
}

func installPackages(ctx context.Context, logger *slog.Logger, autoConfirm bool, packages []string, enableEngine bool) (bool, error) {
	steps, err := installSteps(packages, autoConfirm)
	if err != nil {
		return false, err
	}

	if enableEngine {
		steps = append(steps, enact.CommandStep{Command: "systemctl", Args: []string{"enable", "--now", dockerUnit}})
	}

	plan := enact.Plan{Info: "Docker components are missing", Goal: "install Docker prerequisites", Steps: steps}
	return plan.Execute(ctx, logger, autoConfirm)
}

func installSteps(packages []string, autoConfirm bool) ([]enact.Step, error) {
	distribution, err := pkgmanager.Detect()
	if err != nil {
		return nil, err
	}

	switch distribution.OS {
	case pkgmanager.Debian:
		return aptInstallSteps("debian", distribution.Codename, packages, autoConfirm)
	case pkgmanager.Ubuntu:
		return aptInstallSteps("ubuntu", distribution.Codename, packages, autoConfirm)
	case pkgmanager.Fedora:
		return fedoraInstallSteps(packages, autoConfirm), nil
	default:
		return nil, fmt.Errorf("automatic Docker installation is unsupported on this distribution. Install %s manually", strings.Join(packages, ", "))
	}
}
