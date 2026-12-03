package compose

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/oakestra/oakestra/installer/internal/iotools"
)

// StageUnit prepares a systemd unit that runs the Compose project.
func StageUnit(ctx context.Context, staged *iotools.StagedFiles, unitPath, description, dockerPath, projectDir string) error {
	docker := strconv.Quote(strings.ReplaceAll(dockerPath, "%", "%%"))
	unit := fmt.Sprintf(`[Unit]
Description=%s
Requires=docker.service
After=docker.service

[Service]
Type=simple
Restart=always
RestartSec=5s
WorkingDirectory=%s
ExecStartPre=%s compose config --quiet
ExecStart=%s compose up --no-build
ExecStop=%s compose down

[Install]
WantedBy=multi-user.target
`, description, projectDir, docker, docker, docker)

	return staged.Prepare(ctx, unitPath, 0o644, strings.NewReader(unit))
}
