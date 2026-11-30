package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/enact"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/pkgmanager"
	"github.com/oakestra/oakestra/installer/internal/progress"
)

func (i *Installer) installNvidiaCTK(ctx context.Context) error {
	// nvidia-smi for standard GPUs, tegrastats for Jetson GPUs
	if _, err := exec.LookPath("nvidia-smi"); err != nil {
		if _, err := exec.LookPath("tegrastats"); err != nil {
			i.logger.InfoContext(ctx, "No NVIDIA GPU detected, skipping NVIDIA Container Toolkit installation.")
			return nil
		}
	}

	if _, err := exec.LookPath("nvidia-ctk"); err == nil {
		plan := enact.Plan{
			Info:  "Detected existing installation of NVIDIA Container Toolkit",
			Goal:  "configure it",
			Steps: nvidiaCTKConfigureSteps(),
		}

		_, err := plan.Execute(ctx, i.logger, i.autoConfirm)
		return err
	}

	distribution, err := pkgmanager.Detect()
	if err != nil {
		i.logger.WarnContext(ctx, "Could not identify the distribution for NVIDIA Container Toolkit installation", "err", err)
		return nil
	}
	return i.installNvidiaCTKPackages(ctx, distribution.OS)
}

func (i *Installer) installNvidiaCTKPackages(ctx context.Context, osID pkgmanager.OS) error {
	var steps []enact.Step
	switch osID {
	case pkgmanager.Debian, pkgmanager.Ubuntu:
		ready, err := i.ensureGPG(ctx)
		if err != nil || !ready {
			return err
		}

		steps = []enact.Step{
			enact.FuncStep{
				Name: "Configure NVIDIA APT repository and signing key",
				Fn:   configureNvidiaAPT,
			},
			enact.CommandStep{Command: "apt-get", Args: []string{"update"}},
			enact.CommandStep{Command: "apt-get", Args: []string{"install", "-y", "nvidia-container-toolkit"}},
		}
	case pkgmanager.Fedora, pkgmanager.CentOS, pkgmanager.RHEL:
		steps = []enact.Step{
			enact.FuncStep{
				Name: "Download NVIDIA Toolkit repository",
				Fn:   configureNvidiaRPM,
			},
			enact.CommandStep{Command: "dnf", Args: []string{"install", "-y", "nvidia-container-toolkit"}},
		}
	default:
		i.logger.InfoContext(ctx, "Automatic installation of NVIDIA Container Toolkit not supported for the current OS, skipping.")
		return nil
	}

	plan := enact.Plan{
		Info:  "No existing installation of NVIDIA Container Toolkit was detected",
		Goal:  "install it",
		Steps: append(steps, nvidiaCTKConfigureSteps()...),
	}

	_, err := plan.Execute(ctx, i.logger, i.autoConfirm)
	return err
}

func (i *Installer) ensureGPG(ctx context.Context) (bool, error) {
	if _, err := exec.LookPath("gpg"); err == nil {
		return true, nil
	}

	plan := enact.Plan{
		Info: "Missing gpg command",
		Goal: "install it",
		Steps: []enact.Step{
			enact.CommandStep{
				Command: "apt-get",
				Args:    []string{"update"},
			},
			enact.CommandStep{
				Command: "apt-get",
				Args:    []string{"install", "-y", "gnupg"},
			},
		},
	}

	return plan.Execute(ctx, i.logger, i.autoConfirm)
}

func nvidiaCTKConfigureSteps() []enact.Step {
	return []enact.Step{
		enact.CommandStep{
			Command: "nvidia-ctk",
			Args:    []string{"runtime", "configure", "--runtime=containerd"},
		},
		enact.CommandStep{
			Command: "nvidia-ctk",
			Args:    []string{"cdi", "generate", "--output=/etc/cdi/nvidia.yaml"},
		},
		enact.CommandStep{
			Command: "systemctl",
			Args:    []string{"restart", "containerd"},
		},
	}
}

func configureNvidiaRPM(ctx context.Context) error {
	const repoPath = "/etc/yum.repos.d/nvidia-container-toolkit.repo"
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		return err
	}

	return download.GetFile(ctx,
		"https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo",
		repoPath,
		0o644,
		progress.Track(filepath.Base(repoPath)),
	)
}

func configureNvidiaAPT(ctx context.Context) (err error) {
	const keyringPath = "/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg"
	const repoListPath = "/etc/apt/sources.list.d/nvidia-container-toolkit.list"

	for _, dir := range []string{filepath.Dir(keyringPath), filepath.Dir(repoListPath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	publicKey, err := download.GetBytes(ctx, "https://nvidia.github.io/libnvidia-container/gpgkey")
	if err != nil {
		return err
	}

	keyring, err := command.RunCapturedWithInput(ctx, bytes.NewReader(publicKey), "gpg", "--batch", "--dearmor", "--output", "-")
	if err != nil {
		return fmt.Errorf("dearmor NVIDIA repository key: %w", err)
	}

	content, err := download.GetText(ctx, "https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list")
	if err != nil {
		return err
	}
	content = strings.ReplaceAll(content, "deb https://", "deb [signed-by="+keyringPath+"] https://")

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	if err := staged.Prepare(ctx, keyringPath, 0o644, bytes.NewReader(keyring)); err != nil {
		return err
	}
	if err := staged.Prepare(ctx, repoListPath, 0o644, strings.NewReader(content+"\n")); err != nil {
		return err
	}
	return staged.Commit(ctx)
}
