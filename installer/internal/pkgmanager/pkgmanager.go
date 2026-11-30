package pkgmanager

import (
	"fmt"
	"strings"

	"github.com/spf13/afero"
)

type OSFamily string

const (
	Apt     OSFamily = "apt"
	Dnf     OSFamily = "dnf"
	Unknown OSFamily = "unknown"
)

type Distribution struct {
	ID       string
	Codename string
}

// Family reports the package manager used by a known distribution.
func (d Distribution) Family() OSFamily {
	switch d.ID {
	case "debian", "ubuntu":
		return Apt
	case "centos", "fedora", "rhel":
		return Dnf
	default:
		return Unknown
	}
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
	var ubuntuCodename string
	for line := range strings.SplitSeq(string(content), "\n") {
		key, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}

		value = strings.Trim(value, `"'`)
		switch key {
		case "ID":
			distribution.ID = value
		case "VERSION_CODENAME":
			distribution.Codename = value
		case "UBUNTU_CODENAME":
			ubuntuCodename = value
		}
	}

	if distribution.ID == "ubuntu" && ubuntuCodename != "" {
		distribution.Codename = ubuntuCodename
	}
	return distribution, nil
}
