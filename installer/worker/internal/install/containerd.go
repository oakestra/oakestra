package install

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/enact"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/progress"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

const containerdUnit = "containerd.service"

//go:embed cni-default.conflist
var cniDefaultConfig string

//go:embed crictl-default.yaml
var crictlDefaultConfig string

func (i *Installer) installContainerd(ctx context.Context) (bool, error) {
	installed, err := systemd.UnitLoaded(ctx, containerdUnit)
	if err != nil {
		return false, err
	}

	if installed {
		active, err := systemd.UnitActive(ctx, containerdUnit)
		if err != nil {
			return false, err
		}
		if active {
			i.logger.InfoContext(ctx, "Existing containerd installation is already running.")
			return true, nil
		}

		plan := enact.Plan{
			Info: "Existing containerd installation is not running",
			Goal: "start and enable it",
			Steps: []enact.Step{
				enact.CommandStep{Command: "systemctl", Args: []string{"enable", "--now", containerdUnit}},
			},
		}
		return plan.Execute(ctx, i.logger, i.autoConfirm)
	}

	tempDir, err := iotools.CreateLargeTempDir("containerd-install")
	if err != nil {
		return false, err
	}
	defer iotools.RemoveAllOrWarn(i.logger, tempDir)

	plan := enact.Plan{
		Info:  "No existing installation of containerd detected",
		Goal:  "download and install containerd stack",
		Steps: containerdInstallSteps(tempDir),
	}
	return plan.Execute(ctx, i.logger, i.autoConfirm)
}

func containerdInstallSteps(tempDir string) []enact.Step {
	return []enact.Step{
		enact.FuncStep{
			Name: "Download and install runc to /usr/local/sbin/",
			Fn:   installRunc,
		},
		enact.FuncStep{
			Name: "Install CNI plugins and crictl with their configuration, then install the containerd binaries",
			Fn: func(ctx context.Context) error {
				return installRuntimeArchives(ctx, tempDir)
			},
		},
		enact.FuncStep{
			Name: "Generate /etc/containerd/config.toml and install the containerd service",
			Fn:   installContainerdService,
		},
		enact.CommandStep{
			Command: "systemctl",
			Args:    []string{"daemon-reload"},
		},
		enact.CommandStep{
			Command: "systemctl",
			Args:    []string{"enable", "--now", containerdUnit},
		},
	}
}

func installRunc(ctx context.Context) error {
	const runcPath = "/usr/local/sbin/runc"
	if err := os.MkdirAll(filepath.Dir(runcPath), 0o755); err != nil {
		return err
	}

	url := fmt.Sprintf("https://github.com/opencontainers/runc/releases/download/v1.5.0/runc.%s", runtime.GOARCH)
	return download.GetFile(ctx, url, runcPath, 0o755, progress.Track(filepath.Base(runcPath)))
}

func installContainerdService(ctx context.Context) error {
	const configPath = "/etc/containerd/config.toml"
	const unitPath = systemd.LocalUnitDir + "/" + containerdUnit

	for _, dir := range []string{filepath.Dir(unitPath), filepath.Dir(configPath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	config, err := command.RunCaptured(ctx, "/usr/local/bin/containerd", "config", "default")
	if err != nil {
		return fmt.Errorf("failed to generate default containerd config: %w", err)
	}
	if err := iotools.WriteFileAtomic(ctx, configPath, 0o644, bytes.NewReader(config)); err != nil {
		return err
	}

	const unitURL = "https://raw.githubusercontent.com/containerd/containerd/refs/tags/v2.3.2/containerd.service"
	return download.GetFile(ctx, unitURL, unitPath, 0o644, progress.Track(filepath.Base(unitPath)))
}

func installRuntimeArchives(ctx context.Context, tempDir string) (err error) {
	const (
		binDir           = "/usr/local/bin"
		cniBinDir        = "/opt/cni/bin"
		cniConfigPath    = "/etc/cni/net.d/10-containerd-net.conflist"
		crictlConfigPath = "/etc/crictl.yaml"
	)

	for _, dir := range []string{binDir, cniBinDir, filepath.Dir(cniConfigPath), filepath.Dir(crictlConfigPath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create runtime directory %q: %w", dir, err)
		}
	}

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	topLevelFiles := regexp.MustCompile(`^([^/]+)$`)
	cniURL := fmt.Sprintf("https://github.com/containernetworking/plugins/releases/download/v1.9.1/cni-plugins-linux-%s-v1.9.1.tgz", runtime.GOARCH)
	if err := downloadAndStageRuntimeArchive(ctx, staged, cniURL, filepath.Join(tempDir, "cni-plugins.tgz"), cniBinDir, topLevelFiles); err != nil {
		return err
	}
	if err := staged.Prepare(ctx, cniConfigPath, 0o644, strings.NewReader(cniDefaultConfig)); err != nil {
		return err
	}

	crictlURL := fmt.Sprintf("https://github.com/kubernetes-sigs/cri-tools/releases/download/v1.36.0/crictl-v1.36.0-linux-%s.tar.gz", runtime.GOARCH)
	if err := downloadAndStageRuntimeArchive(ctx, staged, crictlURL, filepath.Join(tempDir, "crictl.tar.gz"), binDir, topLevelFiles); err != nil {
		return err
	}
	if err := staged.Prepare(ctx, crictlConfigPath, 0o644, strings.NewReader(crictlDefaultConfig)); err != nil {
		return err
	}

	containerdURL := fmt.Sprintf("https://github.com/containerd/containerd/releases/download/v2.3.2/containerd-2.3.2-linux-%s.tar.gz", runtime.GOARCH)
	if err := downloadAndStageRuntimeArchive(ctx, staged, containerdURL, filepath.Join(tempDir, "containerd.tar.gz"),
		binDir, regexp.MustCompile(`^bin/([^/]+)$`),
	); err != nil {
		return err
	}

	return staged.Commit(ctx)
}

func downloadAndStageRuntimeArchive(ctx context.Context, staged *iotools.StagedFiles, url, archivePath, dstDir string, tarNameRegex *regexp.Regexp) error {
	if err := download.GetFile(ctx, url, archivePath, 0o644, progress.Track(filepath.Base(archivePath))); err != nil {
		return err
	}

	return staged.StageTarGzip(ctx, archivePath, iotools.RegexpTarTarget{
		TarNameRegex:    tarNameRegex,
		DstPathTemplate: filepath.Join(dstDir, "$1"),
		DstPerm:         0o755,
	})
}
