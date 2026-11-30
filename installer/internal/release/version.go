package release

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/download"
)

const Latest = "latest"

var releaseTag = regexp.MustCompile(`^(alpha-)?v[0-9]+\.[0-9]+\.[0-9]+$`)

// ResolveVersion returns a validated Oakestra release tag for a tag or alias.
func ResolveVersion(ctx context.Context, version string) (string, error) {
	const baseURL = "https://raw.githubusercontent.com/oakestra/oakestra/"

	version = strings.TrimSpace(version)
	var ref, prefix string
	switch version {
	case "", Latest:
		ref = "main"
	case "alpha":
		ref, prefix = "develop", "alpha-"
	}

	tag := version
	if ref != "" {
		value, err := download.GetText(ctx, baseURL+ref+"/version.txt")
		if err != nil {
			return "", err
		}
		if value == "" {
			return "", errors.New("Oakestra version file is empty")
		}
		tag = prefix + value
	}

	if !releaseTag.MatchString(tag) {
		return "", fmt.Errorf("invalid release tag %q (expected vX.Y.Z or alpha-vX.Y.Z)", tag)
	}
	return tag, nil
}
