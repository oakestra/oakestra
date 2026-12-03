package install

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"charm.land/huh/v2"
	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/oakestra/oakestra/installer/internal/progress"
	"github.com/oakestra/oakestra/installer/internal/prompt"
	"github.com/oakestra/oakestra/installer/internal/release"
	"github.com/oakestra/oakestra/installer/internal/systemd"
)

const netManagerConfigDir = "/etc/netmanager"

type archiveSource int

const (
	gitHubArchives archiveSource = iota
	localArchives
)

type workerArchives struct {
	source          archiveSource
	version         string
	nodeArchivePath string
	netArchivePath  string
}

func (i *Installer) selectWorkerArchives(ctx context.Context, version string) (*workerArchives, error) {
	archives := workerArchives{source: gitHubArchives}
	if !i.autoConfirm {
		source, err := selectArchiveSource(ctx)
		if err != nil {
			return nil, err
		}
		archives.source = source
	}

	if archives.source == localArchives {
		confirmed, err := selectLocalArchives(ctx, &archives.nodeArchivePath, &archives.netArchivePath)
		if err != nil || !confirmed {
			return nil, err
		}
		return &archives, nil
	}

	tag, err := resolveReleaseVersion(ctx, version, i.autoConfirm)
	if err != nil {
		return nil, err
	}
	archives.version = tag

	if !i.autoConfirm {
		confirmed, err := prompt.Confirm(ctx, fmt.Sprintf("Use Oakestra release %s for this worker?", tag))
		if err != nil || !confirmed {
			return nil, err
		}
	}
	return &archives, nil
}

func selectArchiveSource(ctx context.Context) (archiveSource, error) {
	source := gitHubArchives
	form := huh.NewForm(huh.NewGroup(huh.NewSelect[archiveSource]().
		Title("Installation source").
		Options(
			huh.NewOption("Download GitHub release", gitHubArchives),
			huh.NewOption("Provide local archives", localArchives),
		).
		Value(&source)))
	if err := prompt.RunForm(ctx, form); err != nil {
		return source, fmt.Errorf("select worker archive source: %w", err)
	}

	return source, nil
}

func resolveReleaseVersion(ctx context.Context, version string, autoConfirm bool) (string, error) {
	version = strings.TrimSpace(version)
	if version == "" && !autoConfirm {
		form := huh.NewForm(huh.NewGroup(huh.NewInput().
			Title("Oakestra release tag or alias").
			Placeholder(release.Latest).
			Value(&version)))
		if err := prompt.RunForm(ctx, form); err != nil {
			return "", err
		}
	}

	tag, err := release.ResolveVersion(ctx, version)
	if err != nil {
		return "", fmt.Errorf("resolve Oakestra version: %w", err)
	}
	return tag, nil
}

func (i *Installer) installFirstParty(ctx context.Context, archives workerArchives) error {
	for _, dir := range []string{"/bin", workerUnitDir, netManagerConfigDir, "/var/log/oakestra"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create worker directory %q: %w", dir, err)
		}
	}

	if archives.source == gitHubArchives {
		tempDir, err := iotools.CreateLargeTempDir("worker")
		if err != nil {
			return err
		}
		defer iotools.RemoveAllOrWarn(i.logger, tempDir)

		archives.nodeArchivePath, archives.netArchivePath, err = i.downloadArchives(ctx, archives.version, tempDir)
		if err != nil {
			return err
		}
	}

	i.logger.InfoContext(ctx, "Installing Oakestra worker binaries and services")
	return installArchives(ctx, archives.nodeArchivePath, archives.netArchivePath)
}

func selectLocalArchives(ctx context.Context, nodeArchivePath, netArchivePath *string) (bool, error) {
	currentDir, err := os.Getwd()
	if err != nil {
		return false, fmt.Errorf("determine initial archive directory: %w", err)
	}

	confirmed := true
	form := huh.NewForm(
		huh.NewGroup(
			huh.NewFilePicker().
				Title("NodeEngine archive").
				AllowedTypes([]string{".tar.gz", ".tgz"}).
				Validate(huh.ValidateNotEmpty()).
				CurrentDirectory(currentDir).
				Value(nodeArchivePath),
			huh.NewFilePicker().
				Title("NetManager archive").
				AllowedTypes([]string{".tar.gz", ".tgz"}).
				Validate(huh.ValidateNotEmpty()).
				CurrentDirectory(currentDir).
				Value(netArchivePath),
		),
		huh.NewGroup(huh.NewConfirm().
			Title("Use the selected archives for this worker?").
			Value(&confirmed)),
	)
	if err := prompt.RunForm(ctx, form); err != nil {
		return false, fmt.Errorf("select worker archives: %w", err)
	}

	return confirmed, nil
}

func (i *Installer) downloadArchives(ctx context.Context, version, tempDir string) (string, string, error) {
	tag := url.PathEscape(version)

	nodeArchivePath := filepath.Join(tempDir, "NodeEngine.tar.gz")
	nodeURL := fmt.Sprintf("https://github.com/oakestra/oakestra/releases/download/%s/NodeEngine_%s.tar.gz", tag, runtime.GOARCH)
	i.logger.InfoContext(ctx, "Downloading NodeEngine", "version", version)
	if err := download.GetFile(ctx, nodeURL, nodeArchivePath, 0o644, progress.Track(filepath.Base(nodeArchivePath))); err != nil {
		return "", "", fmt.Errorf("download NodeEngine: %w", err)
	}

	netArchivePath := filepath.Join(tempDir, "NetManager.tar.gz")
	netURL := fmt.Sprintf("https://github.com/oakestra/oakestra-net/releases/download/%s/NetManager_%s.tar.gz", tag, runtime.GOARCH)
	i.logger.InfoContext(ctx, "Downloading NetManager", "version", version)
	if err := download.GetFile(ctx, netURL, netArchivePath, 0o644, progress.Track(filepath.Base(netArchivePath))); err != nil {
		return "", "", fmt.Errorf("download NetManager: %w", err)
	}
	return nodeArchivePath, netArchivePath, nil
}

func installArchives(ctx context.Context, nodeArchivePath, netArchivePath string) (err error) {
	configTargets, err := netManagerConfigTargets()
	if err != nil {
		return err
	}

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	if err := staged.StageTarGzip(ctx, nodeArchivePath,
		iotools.ExactTarTarget{TarName: "NodeEngine", DstPath: "/bin/NodeEngine", DstPerm: 0o755},
		iotools.ExactTarTarget{TarName: "nodeengined", DstPath: "/bin/nodeengined", DstPerm: 0o755},
		iotools.ExactTarTarget{TarName: nodeEngineUnit, DstPath: nodeEngineUnitPath, DstPerm: 0o644},
	); err != nil {
		return err
	}

	netTargets := append([]iotools.TarTarget{
		iotools.ExactTarTarget{TarName: "NetManager", DstPath: "/bin/NetManager", DstPerm: 0o755},
		iotools.ExactTarTarget{TarName: netManagerUnit, DstPath: netManagerUnitPath, DstPerm: 0o644},
	}, configTargets...)
	if err := staged.StageTarGzip(ctx, netArchivePath, netTargets...); err != nil {
		return err
	}

	if err := stopSystemdUnits(ctx); err != nil {
		return err
	}
	if err := staged.Commit(ctx); err != nil {
		return err
	}

	return systemd.Reload(ctx)
}

func netManagerConfigTargets() ([]iotools.TarTarget, error) {
	names := []string{"tuncfg.json", "netcfg.json"}
	targets := make([]iotools.TarTarget, 0, len(names))
	for _, name := range names {
		dstPath := filepath.Join(netManagerConfigDir, name)
		if _, err := os.Lstat(dstPath); err == nil {
			dstPath += ".new"
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("check NetManager config %q: %w", dstPath, err)
		}
		targets = append(targets, iotools.ExactTarTarget{TarName: name, DstPath: dstPath, DstPerm: 0o644})
	}
	return targets, nil
}
