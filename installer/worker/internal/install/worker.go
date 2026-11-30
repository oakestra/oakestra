package install

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/elevate"
	"github.com/oakestra/oakestra/installer/internal/prompt"
)

type Options struct {
	Version     string
	ClusterAddr string
}

// Installer holds the logger and confirmation mode for a worker installation.
type Installer struct {
	logger      *slog.Logger
	autoConfirm bool
}

// NewInstaller creates a worker installer with the given logger and confirmation mode.
func NewInstaller(logger *slog.Logger, autoConfirm bool) *Installer {
	return &Installer{logger: logger, autoConfirm: autoConfirm}
}

// Run installs the worker components and optionally starts their services.
func (i *Installer) Run(ctx context.Context, options Options) error {
	if err := checkPrerequisites(); err != nil {
		return err
	}
	if !i.autoConfirm && !prompt.PromptAvailable() {
		return errors.New("worker installation needs a terminal for confirmations; pass --yes to install non-interactively")
	}

	if err := elevate.RequireRoot(ctx, i.logger, i.autoConfirm); err != nil {
		return err
	}

	clusterAddr := strings.TrimSpace(options.ClusterAddr)
	if clusterAddr == "" && i.autoConfirm {
		return errors.New("--cluster-addr is required with --yes")
	}

	var address clusterAddress
	if clusterAddr != "" {
		parsed, err := parseClusterAddress(clusterAddr)
		if err != nil {
			return fmt.Errorf("invalid --cluster-addr: %w", err)
		}
		address = parsed
	}

	archives, err := i.selectWorkerArchives(ctx, options.Version)
	if err != nil {
		return err
	}
	if archives == nil {
		i.logger.InfoContext(ctx, "Worker installation declined")
		return nil
	}

	selectedCluster, err := i.resolveCluster(ctx, address)
	if err != nil {
		return err
	}

	if err := i.installRuntime(ctx); err != nil {
		return err
	}
	if err := i.installFirstParty(ctx, *archives); err != nil {
		return err
	}

	if err := i.configureCluster(ctx, selectedCluster); err != nil {
		return err
	}
	if err := i.startWorker(ctx); err != nil {
		return err
	}

	i.logger.InfoContext(ctx, "Oakestra worker installed")
	return nil
}

func (i *Installer) installRuntime(ctx context.Context) error {
	containerdReady, err := i.installContainerd(ctx)
	if err != nil {
		return err
	}
	if !containerdReady {
		i.logger.WarnContext(ctx, "Containerd is unavailable. Install and enable it before using the containerd runtime")
		return nil
	}

	return i.installNvidiaCTK(ctx)
}

func (i *Installer) startWorker(ctx context.Context) error {
	if !i.autoConfirm {
		confirmed, err := prompt.Confirm(ctx, "Start the worker node now?")
		if err != nil || !confirmed {
			return err
		}
	}

	err := startSystemdUnits(ctx)
	if err == nil || command.IsContextError(err) {
		return err
	}
	i.logger.WarnContext(ctx, "Failed to start worker", "err", err)
	return nil
}
