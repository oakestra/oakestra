package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/command"
	"github.com/oakestra/oakestra/installer/internal/download"
	"github.com/oakestra/oakestra/installer/internal/enact"
	"github.com/oakestra/oakestra/installer/internal/iotools"
)

var aptIdentifier = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

func aptInstallSteps(id, codename string, packages []string, autoConfirm bool) ([]enact.Step, error) {
	if !aptIdentifier.MatchString(codename) {
		return nil, errors.New("unable to determine the APT suite from /etc/os-release")
	}

	repoURL := dockerRepository + id
	configured, err := hasAPTRepository(repoURL)
	if err != nil {
		return nil, err
	}

	var steps []enact.Step
	if !configured {
		steps = append(steps,
			enact.CommandStep{Command: "apt-get", Args: []string{"update"}},
			aptInstallStep(autoConfirm, "ca-certificates"),
			enact.FuncStep{
				Name: "Configure the official Docker APT repository",
				Fn: func(ctx context.Context) error {
					return configureAPT(ctx, repoURL, codename)
				},
			},
		)
	}

	return append(steps,
		enact.CommandStep{Command: "apt-get", Args: []string{"update"}},
		aptInstallStep(autoConfirm, packages...),
	), nil
}

func aptInstallStep(autoConfirm bool, packages ...string) enact.CommandStep {
	args := []string{"install", "-y", "--no-remove"}
	if autoConfirm {
		// Keep existing conffiles such as containerd's config.toml when dpkg has no default.
		args = append(args, "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold")
	}
	return enact.CommandStep{Command: "apt-get", Args: append(args, packages...), Interactive: !autoConfirm}
}

func configureAPT(ctx context.Context, repoURL, codename string) (err error) {
	const keyPath = "/etc/apt/keyrings/oakestra-docker.asc"
	const sourcePath = "/etc/apt/sources.list.d/oakestra-docker.sources"

	configured, err := hasAPTRepository(repoURL)
	if err != nil || configured {
		return err
	}

	output, err := command.RunCaptured(ctx, "dpkg", "--print-architecture")
	if err != nil {
		return fmt.Errorf("determine APT architecture: %w", err)
	}
	architecture := strings.TrimSpace(string(output))
	if !aptIdentifier.MatchString(architecture) {
		return fmt.Errorf("invalid APT architecture %q", architecture)
	}

	for _, dir := range []string{filepath.Dir(keyPath), filepath.Dir(sourcePath)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	key, err := download.GetText(ctx, repoURL+"/gpg")
	if err != nil {
		return err
	}
	source := fmt.Sprintf("Types: deb\nURIs: %s\nSuites: %s\nComponents: stable\nArchitectures: %s\nSigned-By: %s\n", repoURL, codename, architecture, keyPath)

	staged := iotools.NewStagedFiles()
	defer func() { err = errors.Join(err, staged.Close()) }()

	if err := staged.Prepare(ctx, keyPath, 0o644, strings.NewReader(key+"\n")); err != nil {
		return err
	}
	if err := staged.Prepare(ctx, sourcePath, 0o644, strings.NewReader(source)); err != nil {
		return err
	}
	return staged.Commit(ctx)
}

func hasAPTRepository(repoURL string) (bool, error) {
	paths, err := filepath.Glob("/etc/apt/sources.list.d/*")
	if err != nil {
		return false, err
	}
	paths = append(paths, "/etc/apt/sources.list")

	for _, sourcePath := range paths {
		if ext := filepath.Ext(sourcePath); ext != ".list" && ext != ".sources" {
			continue
		}

		content, err := os.ReadFile(sourcePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}

		if sourceListsRepository(string(content), repoURL) {
			return true, nil
		}
	}
	return false, nil
}

func sourceListsRepository(content, repoURL string) bool {
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "deb" && fields[0] != "URIs:") {
			continue
		}

		for _, field := range fields[1:] {
			if strings.HasPrefix(field, "#") {
				break
			}
			if strings.TrimRight(field, "/") == repoURL {
				return true
			}
		}
	}
	return false
}
