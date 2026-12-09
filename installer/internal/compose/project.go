package compose

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"

	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/progress"
)

var oakestraImage = regexp.MustCompile(`(?m)(ghcr\.io/oakestra/[a-zA-Z0-9/_.-]+):latest(["']?[ \t]*(?:#[^\r\n]*)?\r?$)`)

const (
	baseComposeFile     = "docker-compose.yml"
	releaseImagesFile   = "override-images-only.yml"
	pinnedImagesFile    = "docker-compose.override.yml"
	overrideNamePattern = `override-[a-zA-Z0-9_-]+\.ya?ml`
)

type ProjectArchive struct {
	path    string
	version string
	repoDir string
}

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

// DownloadProjectArchive downloads the tagged project and extracts its overrides for selection.
func DownloadProjectArchive(ctx context.Context, logger *slog.Logger, version, repoDir string) (_ *ProjectArchive, err error) {
	tempDir, err := iotools.CreateLargeTempDir("compose")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			iotools.RemoveAllOrWarn(logger, tempDir)
		}
	}()

	// TODO: Publish a Compose release archive instead of downloading the source archive for the tag.
	archivePath := filepath.Join(tempDir, "oakestra.tar.gz")
	archiveURL := "https://github.com/oakestra/oakestra/archive/refs/tags/" + version + ".tar.gz"
	if err := download.GetFile(ctx, archiveURL, archivePath, 0o644, progress.Track(filepath.Base(archivePath))); err != nil {
		return nil, fmt.Errorf("download Oakestra release %s: %w", version, err)
	}

	// TODO: Give the release archive an overrides subdirectory for the Compose overrides.
	imagesFile := ProjectTarTarget(repoDir, tempDir, regexp.QuoteMeta(releaseImagesFile))
	overrideFiles := ProjectTarTarget(repoDir, tempDir, overrideNamePattern)
	overrideFiles.Optional = true
	if err := iotools.ExtractTarGzip(ctx, archivePath, imagesFile, overrideFiles); err != nil {
		return nil, err
	}

	return &ProjectArchive{path: archivePath, version: version, repoDir: repoDir}, nil
}

func (a *ProjectArchive) Remove(logger *slog.Logger) {
	iotools.RemoveAllOrWarn(logger, filepath.Dir(a.path))
}

// StageFiles prepares the Compose files and returns their filenames in merge order.
// The first matching tar target owns each file, with standard targets evaluated before extras.
func (a *ProjectArchive) StageFiles(ctx context.Context, staged *iotools.StagedFiles, projectDir string, overrides []string, extraTarTargets ...iotools.TarTarget) ([]string, error) {
	targets := []iotools.TarTarget{
		ProjectTarTarget(a.repoDir, projectDir, regexp.QuoteMeta(baseComposeFile)),
		ProjectTarTarget(a.repoDir, projectDir, `config/(?:alerts/|dashboards/)?[a-zA-Z0-9_-]+\.(?:yml|yaml|alloy|json)`),
	}
	targets = append(targets, extraTarTargets...)

	if err := staged.StageTarGzip(ctx, a.path, targets...); err != nil {
		return nil, err
	}

	overrideDir := filepath.Dir(a.path)
	images, err := os.ReadFile(filepath.Join(overrideDir, releaseImagesFile))
	if err != nil {
		return nil, fmt.Errorf("read Compose image override for %s: %w", a.repoDir, err)
	}
	pinned := oakestraImage.ReplaceAll(images, []byte("${1}:"+a.version+"${2}"))
	if err := staged.Prepare(ctx, filepath.Join(projectDir, pinnedImagesFile), 0o644, bytes.NewReader(pinned)); err != nil {
		return nil, err
	}

	for _, name := range overrides {
		content, err := os.ReadFile(filepath.Join(overrideDir, name))
		if err != nil {
			return nil, fmt.Errorf("read Compose override %q: %w", name, err)
		}
		if err := staged.Prepare(ctx, filepath.Join(projectDir, name), 0o644, bytes.NewReader(content)); err != nil {
			return nil, err
		}
	}
	return append([]string{baseComposeFile, pinnedImagesFile}, overrides...), nil
}
