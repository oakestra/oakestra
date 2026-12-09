package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"charm.land/huh/v2"
	"github.com/oakestra/oakestra/installer/internal/compose"
	"github.com/oakestra/oakestra/installer/internal/docker"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/network"
	"github.com/oakestra/oakestra/installer/internal/prompt"
	"github.com/oakestra/oakestra/installer/internal/release"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

type Options struct {
	Version   string
	RootAddr  string
	Overrides []string
}

// Installer holds the logger and confirmation mode for a Root Orchestrator installation.
type Installer struct {
	logger      *slog.Logger
	autoConfirm bool
}

// NewInstaller creates a Root Orchestrator installer.
func NewInstaller(logger *slog.Logger, autoConfirm bool) *Installer {
	return &Installer{logger: logger, autoConfirm: autoConfirm}
}

// Run installs and starts the Root Orchestrator with the given options.
func (i *Installer) Run(ctx context.Context, options Options) (err error) {
	const unitName = "oakestra-root-orc.service"
	const unitPath = systemd.LocalUnitDir + "/" + unitName
	const projectDir = "/etc/docker-compose/oakestra-root-orc"
	const projectName = "root_orchestrator"

	if runtime.GOOS != "linux" {
		return errors.New("orchestrator installation requires Linux")
	}
	if err := systemd.CheckRunning(); err != nil {
		return err
	}

	if err := i.resolveOptions(ctx, &options); err != nil {
		return err
	}

	version := options.Version
	archive, err := compose.DownloadProjectArchive(ctx, i.logger, version, projectName)
	if err != nil {
		return err
	}
	defer archive.Remove(i.logger)

	overrides, err := archive.SelectOverrides(ctx, options.Overrides, i.autoConfirm)
	if err != nil {
		return err
	}

	if !i.autoConfirm {
		confirmed, err := prompt.Confirm(ctx, fmt.Sprintf("Install the Oakestra root orchestrator %s and enable %s?", version, unitName))
		if err != nil || !confirmed {
			return err
		}
	}

	dockerPath, err := docker.Ensure(ctx, i.logger, i.autoConfirm)
	if err != nil || dockerPath == "" {
		return err
	}

	i.logger.InfoContext(ctx, "Installing Oakestra root orchestrator", "version", version, "directory", projectDir)
	if err := os.MkdirAll(systemd.LocalUnitDir, 0o755); err != nil {
		return fmt.Errorf("create installation directory %q: %w", systemd.LocalUnitDir, err)
	}

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	prometheusFiles := compose.ProjectTarTarget(projectName, projectDir, `prometheus/.+`)
	prometheusFiles.Optional = true
	composeFiles, err := archive.StageFiles(ctx, staged, projectDir, overrides, prometheusFiles)
	if err != nil {
		return err
	}

	env := []compose.EnvVar{{Name: "SYSTEM_MANAGER_URL", Value: options.RootAddr}}
	if err := compose.StageEnvironment(ctx, staged, projectDir, projectName, env); err != nil {
		return err
	}
	if err := compose.StageUnit(ctx, staged, unitPath, "Oakestra root orchestrator (Docker Compose)", dockerPath, projectDir, composeFiles); err != nil {
		return err
	}

	if err := systemd.StopUnitIfFileExists(ctx, unitPath); err != nil {
		return err
	}
	if err := staged.Commit(ctx); err != nil {
		return fmt.Errorf("install Compose files and systemd unit: %w", err)
	}

	if err := systemd.Reload(ctx); err != nil {
		return err
	}
	if err := systemd.EnableAndStartUnit(ctx, unitName); err != nil {
		return err
	}

	i.logger.InfoContext(ctx, "Oakestra orchestrator installed", "service", unitName, "version", version)
	return nil
}

func (i *Installer) resolveOptions(ctx context.Context, o *Options) error {
	o.RootAddr = strings.TrimSpace(o.RootAddr)
	o.Version = strings.TrimSpace(o.Version)

	if o.RootAddr == "" && i.autoConfirm {
		return errors.New("--root-addr is required with --yes")
	}
	if o.RootAddr != "" {
		if err := network.ValidateHost(o.RootAddr); err != nil {
			return fmt.Errorf("invalid --root-addr: %w", err)
		}
	}

	if !i.autoConfirm {
		var fields []huh.Field
		if o.Version == "" {
			fields = append(fields, huh.NewInput().
				Title("Oakestra release tag or alias").
				Placeholder(release.Latest).
				Value(&o.Version))
		}

		var defaultAddr string
		if o.RootAddr == "" {
			defaultAddr, _ = network.DefaultIPv4(ctx)
			fields = append(fields, huh.NewInput().
				Title("Advertised Root Orchestrator IPv4 address or hostname").
				Placeholder(defaultAddr).
				Validate(func(value string) error {
					return network.ValidateHost(cmp.Or(strings.TrimSpace(value), defaultAddr))
				}).
				Value(&o.RootAddr))
		}

		if len(fields) > 0 {
			if err := prompt.RunForm(ctx, huh.NewForm(huh.NewGroup(fields...))); err != nil {
				return err
			}
			o.RootAddr = cmp.Or(strings.TrimSpace(o.RootAddr), defaultAddr)
		}
	}

	version, err := release.ResolveVersion(ctx, o.Version)
	if err != nil {
		return fmt.Errorf("resolve Oakestra version: %w", err)
	}
	o.Version = version
	return nil
}
