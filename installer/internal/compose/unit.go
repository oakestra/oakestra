package compose

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/iotools"
)

// StageUnit prepares a systemd unit that runs the Compose project.
func StageUnit(ctx context.Context, staged *iotools.StagedFiles, unitPath, description, dockerPath, projectDir string, files []string) error {
	var composeCommand strings.Builder
	composeCommand.WriteString(strconv.Quote(strings.ReplaceAll(dockerPath, "%", "%%")))
	composeCommand.WriteString(" compose")
	for _, file := range files {
		composeCommand.WriteString(" -f ")
		composeCommand.WriteString(strconv.Quote(file))
	}
	command := composeCommand.String()
	unit := fmt.Sprintf(`[Unit]
Description=%s
Requires=docker.service
After=docker.service

[Service]
Type=simple
Restart=always
RestartSec=5s
WorkingDirectory=%s
ExecStartPre=%s config --quiet
ExecStart=%s up --no-build
ExecStop=%s down

[Install]
WantedBy=multi-user.target
`, description, projectDir, command, command, command)

	return staged.Prepare(ctx, unitPath, 0o644, strings.NewReader(unit))
}
