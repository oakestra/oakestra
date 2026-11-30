package cluster

import (
	"context"
	"log/slog"

	"github.com/oakestra/oakestra/installer/cluster/internal/install"
)

type Options = install.Options

// Install installs and starts the Cluster Orchestrator on the current machine.
func Install(ctx context.Context, logger *slog.Logger, options Options, autoConfirm bool) error {
	return install.NewInstaller(logger, autoConfirm).Run(ctx, options)
}
