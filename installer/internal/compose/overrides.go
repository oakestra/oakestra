package compose

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/oakestra/oakestra/installer/internal/prompt"
)

var releaseOverrideName = regexp.MustCompile("^" + overrideNamePattern + "$")

// SelectOverrides validates explicit overrides or prompts for the release's standard overrides.
func (a *ProjectArchive) SelectOverrides(ctx context.Context, requested []string, autoConfirm bool) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(a.path))
	if err != nil {
		return nil, fmt.Errorf("list Compose overrides: %w", err)
	}

	var available []string
	for _, entry := range entries {
		name := entry.Name()
		if name != releaseImagesFile && releaseOverrideName.MatchString(name) {
			available = append(available, name)
		}
	}

	for _, name := range requested {
		if !slices.Contains(available, name) {
			return nil, fmt.Errorf("compose override %q is unavailable for %s in %s (available: %s)", name, a.repoDir, a.version, strings.Join(available, ", "))
		}
	}
	if autoConfirm || len(requested) > 0 || len(available) == 0 {
		return requested, nil
	}

	choices := make([]huh.Option[string], 0, len(available))
	for _, name := range available {
		choices = append(choices, huh.NewOption(name, name))
	}
	var selected []string
	form := huh.NewForm(huh.NewGroup(huh.NewMultiSelect[string]().
		Title("Compose overrides for the " + strings.ReplaceAll(a.repoDir, "_", " ")).
		Description("Optional. Applied in the displayed order.").
		Options(choices...).
		Height(min(len(choices), 10) + 2).
		Value(&selected)))
	if err := prompt.RunForm(ctx, form); err != nil {
		return nil, err
	}
	return selected, nil
}
