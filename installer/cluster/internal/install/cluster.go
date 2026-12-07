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
	Version     string
	RootAddr    string
	ClusterAddr string
	Name        string
	Location    string
	Overrides   []string
}

// Installer holds the logger and confirmation mode for a Cluster Orchestrator installation.
type Installer struct {
	logger      *slog.Logger
	autoConfirm bool
}

// NewInstaller creates a Cluster Orchestrator installer.
func NewInstaller(logger *slog.Logger, autoConfirm bool) *Installer {
	return &Installer{logger: logger, autoConfirm: autoConfirm}
}

// Run installs and starts the Cluster Orchestrator with the given options.
func (i *Installer) Run(ctx context.Context, options Options) (err error) {
	const unitName = "oakestra-cluster-orc.service"
	const unitPath = systemd.LocalUnitDir + "/" + unitName
	const projectDir = "/etc/docker-compose/oakestra-cluster-orc"
	const projectName = "cluster_orchestrator"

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
		confirmed, err := prompt.Confirm(ctx, fmt.Sprintf("Install the Oakestra cluster orchestrator %s and enable %s?", version, unitName))
		if err != nil || !confirmed {
			return err
		}
	}

	dockerPath, err := docker.Ensure(ctx, i.logger, i.autoConfirm)
	if err != nil || dockerPath == "" {
		return err
	}

	i.logger.InfoContext(ctx, "Installing Oakestra cluster orchestrator", "version", version, "directory", projectDir)
	if err := os.MkdirAll(systemd.LocalUnitDir, 0o755); err != nil {
		return fmt.Errorf("create installation directory %q: %w", systemd.LocalUnitDir, err)
	}

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	prometheusFiles := compose.ProjectTarTarget(projectName, projectDir, `prometheus/.+`)
	prometheusFiles.Optional = true
	composeFiles, err := archive.StageFiles(ctx, staged, projectDir, overrides,
		compose.ProjectTarTarget(projectName, projectDir, `mosquitto/mosquitto\.conf`),
		compose.ProjectTarTarget(projectName, projectDir, `prometheus/prometheus\.yml`),
		prometheusFiles,
	)
	if err != nil {
		return err
	}

	env := []compose.EnvVar{
		{Name: "SYSTEM_MANAGER_URL", Value: options.RootAddr},
		{Name: "CLUSTER_ADDRESS", Value: options.ClusterAddr},
		{Name: "CLUSTER_NAME", Value: options.Name},
		{Name: "CLUSTER_LOCATION", Value: options.Location},
	}
	if err := compose.StageEnvironment(ctx, staged, projectDir, projectName, env); err != nil {
		return err
	}
	if err := compose.StageUnit(ctx, staged, unitPath, "Oakestra cluster orchestrator (Docker Compose)", dockerPath, projectDir, composeFiles); err != nil {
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
	o.Version = strings.TrimSpace(o.Version)
	o.RootAddr = strings.TrimSpace(o.RootAddr)
	o.ClusterAddr = strings.TrimSpace(o.ClusterAddr)
	o.Name = strings.TrimSpace(o.Name)
	o.Location = strings.TrimSpace(o.Location)

	if i.autoConfirm {
		switch {
		case o.RootAddr == "":
			return errors.New("--root-addr is required with --yes")
		case o.ClusterAddr == "":
			return errors.New("--cluster-addr is required with --yes")
		case o.Name == "":
			return errors.New("--name is required with --yes")
		case o.Location == "":
			return errors.New("--location is required with --yes")
		}
	}

	if o.RootAddr != "" {
		if err := network.ValidateHost(o.RootAddr); err != nil {
			return fmt.Errorf("invalid --root-addr: %w", err)
		}
	}
	if o.ClusterAddr != "" {
		if err := network.ValidateHost(o.ClusterAddr); err != nil {
			return fmt.Errorf("invalid --cluster-addr: %w", err)
		}
	}

	if o.Name != "" {
		if err := validateClusterText(o.Name); err != nil {
			return fmt.Errorf("invalid --name: %w", err)
		}
	}
	if o.Location != "" {
		if err := validateClusterText(o.Location); err != nil {
			return fmt.Errorf("invalid --location: %w", err)
		}
	}

	if !i.autoConfirm {
		if err := o.promptMissing(ctx); err != nil {
			return err
		}
	}

	version, err := release.ResolveVersion(ctx, o.Version)
	if err != nil {
		return fmt.Errorf("resolve Oakestra version: %w", err)
	}
	o.Version = version
	return nil
}

func (o *Options) promptMissing(ctx context.Context) error {
	var fields []huh.Field
	if o.Version == "" {
		fields = append(fields, huh.NewInput().
			Title("Oakestra release tag or alias").
			Placeholder(release.Latest).
			Value(&o.Version))
	}

	if o.RootAddr == "" {
		fields = append(fields, huh.NewInput().
			Title("Root Orchestrator IPv4 address or hostname").
			Validate(func(value string) error { return network.ValidateHost(strings.TrimSpace(value)) }).
			Value(&o.RootAddr))
	}

	var defaultAddr string
	if o.ClusterAddr == "" {
		defaultAddr, _ = network.DefaultIPv4(ctx)
		fields = append(fields, huh.NewInput().
			Title("Advertised Cluster Orchestrator IPv4 address or hostname").
			Placeholder(defaultAddr).
			Validate(func(value string) error {
				return network.ValidateHost(cmp.Or(strings.TrimSpace(value), defaultAddr))
			}).
			Value(&o.ClusterAddr))
	}

	if o.Name == "" {
		fields = append(fields, huh.NewInput().
			Title("Cluster name").
			Validate(validateClusterText).
			Value(&o.Name))
	}
	if o.Location == "" {
		fields = append(fields, huh.NewInput().
			Title("Cluster location name or latitude,longitude,radius").
			Validate(validateClusterText).
			Value(&o.Location))
	}

	if len(fields) == 0 {
		return nil
	}
	if err := prompt.RunForm(ctx, huh.NewForm(huh.NewGroup(fields...))); err != nil {
		return err
	}

	o.RootAddr = strings.TrimSpace(o.RootAddr)
	o.ClusterAddr = cmp.Or(strings.TrimSpace(o.ClusterAddr), defaultAddr)
	o.Name = strings.TrimSpace(o.Name)
	o.Location = strings.TrimSpace(o.Location)
	return nil
}

func validateClusterText(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return errors.New("a value is required")
	}

	if strings.ContainsAny(value, "\r\n\x00") {
		return errors.New("the value must fit on one line")
	}
	return nil
}
