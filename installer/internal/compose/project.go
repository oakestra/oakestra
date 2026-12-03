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

func prepareDirectories(projectDir string, extraConfigPaths []string) error {
	dirs := []string{
		projectDir,
		filepath.Join(projectDir, "config", "alerts"),
		filepath.Join(projectDir, "config", "dashboards"),
	}
	for _, configPath := range extraConfigPaths {
		dirs = append(dirs, filepath.Dir(filepath.Join(projectDir, configPath)))
	}

	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create installation directory %q: %w", dir, err)
		}
	}

	return nil
}

// StageProjectFiles prepares the Compose files and supporting configuration from an Oakestra release.
func StageProjectFiles(ctx context.Context, logger *slog.Logger, staged *iotools.StagedFiles, version, repoDir, projectDir string, extraConfigPaths ...string) error {
	if err := prepareDirectories(projectDir, extraConfigPaths); err != nil {
		return err
	}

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

	archivePrefix := `^[^/]+/` + regexp.QuoteMeta(repoDir) + "/"
	targets := []iotools.TarTarget{
		iotools.RegexpTarTarget{
			TarNameRegex:    regexp.MustCompile(archivePrefix + `docker-compose\.yml$`),
			DstPathTemplate: filepath.Join(projectDir, "docker-compose.yml"),
			DstPerm:         0o644,
		},
		iotools.RegexpTarTarget{
			TarNameRegex:    regexp.MustCompile(archivePrefix + `(config/(?:alerts/|dashboards/)?[a-zA-Z0-9_-]+\.(?:yml|yaml|alloy|json))$`),
			DstPathTemplate: filepath.Join(projectDir, "$1"),
			DstPerm:         0o644,
		},
	}
	for _, configPath := range extraConfigPaths {
		targets = append(targets, iotools.RegexpTarTarget{
			TarNameRegex:    regexp.MustCompile(archivePrefix + regexp.QuoteMeta(configPath) + "$"),
			DstPathTemplate: filepath.Join(projectDir, configPath),
			DstPerm:         0o644,
		})
	}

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
