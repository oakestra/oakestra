package docker

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/enact"
	"github.com/oakestra/oakestra/installer/internal/progress"
)

func fedoraInstallSteps(packages []string, autoConfirm bool) []enact.Step {
	return []enact.Step{
		enact.FuncStep{Name: "Configure the official Docker RPM repository if needed", Fn: configureFedora},
		enact.CommandStep{Command: "dnf", Args: append([]string{"install", "-y"}, packages...), Interactive: !autoConfirm},
	}
}

func configureFedora(ctx context.Context) error {
	const repoPath = "/etc/yum.repos.d/docker-ce.repo"

	if _, err := os.Stat(repoPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		return err
	}
	return download.GetFile(ctx, dockerRepository+"fedora/docker-ce.repo", repoPath, 0o644, progress.Track(filepath.Base(repoPath)))
}
