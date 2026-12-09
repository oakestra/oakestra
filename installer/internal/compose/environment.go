package compose

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/iotools"
)

type EnvVar struct {
	Name  string
	Value string
}

// StageEnvironment prepares the project's .env file.
func StageEnvironment(ctx context.Context, staged *iotools.StagedFiles, projectDir, projectName string, vars []EnvVar) error {
	var env strings.Builder
	_, _ = fmt.Fprintf(&env, "COMPOSE_PROJECT_NAME=%s\n", projectName)
	for _, variable := range vars {
		value := strings.ReplaceAll(variable.Value, "'", "\\'")
		_, _ = fmt.Fprintf(&env, "%s='%s'\n", variable.Name, value)
	}

	envPath := filepath.Join(projectDir, ".env")
	return staged.Prepare(ctx, envPath, 0o644, strings.NewReader(env.String()))
}
