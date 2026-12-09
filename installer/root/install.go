package root

import (
	"context"
	"log/slog"

	"github.com/oakestra/oakestra/installer/root/internal/install"
)

type Options = install.Options

// Install installs and starts the Root Orchestrator on the current machine.
func Install(ctx context.Context, logger *slog.Logger, options Options, autoConfirm bool) error {
	return install.NewInstaller(logger, autoConfirm).Run(ctx, options)
}
