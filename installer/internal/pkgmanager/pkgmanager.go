package pkgmanager

import (
	"fmt"
	"strings"

	"github.com/spf13/afero"
)

type OS uint8

const (
	Unknown OS = iota
	Debian
	Ubuntu
	Fedora
	CentOS
	RHEL
)

type Distribution struct {
	OS       OS
	Codename string
}

// Detect reads the distribution from /etc/os-release.
func Detect() (Distribution, error) {
	return DetectInFs(afero.NewOsFs())
}

func DetectInFs(fs afero.Fs) (Distribution, error) {
	content, err := afero.ReadFile(fs, "/etc/os-release")
	if err != nil {
		return Distribution{}, fmt.Errorf("identify Linux distribution: %w", err)
	}

	var distribution Distribution
	for line := range strings.SplitSeq(string(content), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}

		value = strings.Trim(value, `"'`)
		switch key {
		case "ID":
			distribution.OS = parseOS(value)
		case "VERSION_CODENAME":
			distribution.Codename = value
		}
	}

	return distribution, nil
}

func parseOS(id string) OS {
	switch id {
	case "debian":
		return Debian
	case "ubuntu":
		return Ubuntu
	case "fedora":
		return Fedora
	case "centos":
		return CentOS
	case "rhel":
		return RHEL
	default:
		return Unknown
	}
}
