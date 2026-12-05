package compose

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"

	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/progress"
)

var oakestraImage = regexp.MustCompile(`(?m)(ghcr\.io/oakestra/[a-zA-Z0-9/_.-]+):latest(["']?[ \t]*(?:#[^\r\n]*)?\r?$)`)

// ProjectTarTarget matches a relative path pattern inside repoDir and preserves the matched path under projectDir.
func ProjectTarTarget(repoDir, projectDir, pathPattern string) iotools.RegexpTarTarget {
	archivePrefix := `^[^/]+/` + regexp.QuoteMeta(repoDir) + "/"
	return iotools.RegexpTarTarget{
		TarNameRegex:    regexp.MustCompile(archivePrefix + "(" + pathPattern + ")$"),
		DstPathTemplate: filepath.Join(projectDir, "${1}"),
		DstPerm:         0o644,
		MakeDstParents:  true,
		DstParentsPerm:  0o755,
	}
}

// StageProjectFiles prepares the Compose files and supporting configuration from an Oakestra release.
// The first matching target owns each archive file, with standard targets evaluated before extras.
func StageProjectFiles(ctx context.Context, logger *slog.Logger, staged *iotools.StagedFiles, version, repoDir, projectDir string, extraTarTargets ...iotools.TarTarget) error {
	tempDir, err := iotools.CreateLargeTempDir("compose")
	if err != nil {
		return err
	}
	defer iotools.RemoveAllOrWarn(logger, tempDir)

	archivePath := filepath.Join(tempDir, "oakestra.tar.gz")
	archiveURL := "https://github.com/oakestra/oakestra/archive/refs/tags/" + version + ".tar.gz"
	if err := download.GetFile(ctx, archiveURL, archivePath, 0o644, progress.Track(filepath.Base(archivePath))); err != nil {
		return fmt.Errorf("download Oakestra release %s: %w", version, err)
	}

	targets := []iotools.TarTarget{
		ProjectTarTarget(repoDir, projectDir, `docker-compose\.yml`),
		ProjectTarTarget(repoDir, projectDir, `config/(?:alerts/|dashboards/)?[a-zA-Z0-9_-]+\.(?:yml|yaml|alloy|json)`),
	}
	targets = append(targets, extraTarTargets...)

	if err := staged.StageTarGzip(ctx, archivePath, targets...); err != nil {
		return err
	}

	overrideURL := "https://raw.githubusercontent.com/oakestra/oakestra/refs/tags/" + version + "/" + repoDir + "/override-images-only.yml"
	override, err := download.GetBytes(ctx, overrideURL)
	if err != nil {
		return fmt.Errorf("download Compose image override for %s: %w", repoDir, err)
	}

	pinned := oakestraImage.ReplaceAll(override, []byte("${1}:"+version+"${2}"))
	overridePath := filepath.Join(projectDir, "docker-compose.override.yml")
	return staged.Prepare(ctx, overridePath, 0o644, bytes.NewReader(pinned))
}
