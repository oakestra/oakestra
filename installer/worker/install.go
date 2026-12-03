package worker

import (
	"context"
	"log/slog"

	"github.com/oakestra/oakestra/installer/worker/internal/install"
)

type Options = install.Options

// Install installs an Oakestra worker on the current machine.
func Install(ctx context.Context, logger *slog.Logger, options Options, autoConfirm bool) error {
	return install.NewInstaller(logger, autoConfirm).Run(ctx, options)
}
