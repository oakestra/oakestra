package elevate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/oakestra/oakestra/installer/internal/enact"
)

// RequireRoot re-executes the installer with sudo when needed.
func RequireRoot(ctx context.Context, logger *slog.Logger, autoConfirm bool) error {
	if os.Geteuid() == 0 {
		return nil
	}

	executablePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve installer executable: %w", err)
	}

	sudoPath, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("sudo is unavailable (%w). Run the installer as root", err)
	}

	args := append([]string{"sudo", executablePath}, os.Args[1:]...)
	plan := enact.Plan{
		Info: "Installation requires root privileges",
		Goal: "re-execute the installer with sudo",
		Steps: []enact.Step{
			enact.FuncStep{
				Name: fmt.Sprintf("Execute %q", strings.Join(args, " ")),
				Fn: func(context.Context) error {
					return syscall.Exec(sudoPath, args, os.Environ())
				},
			},
		},
	}

	confirmed, err := plan.Execute(ctx, logger, autoConfirm)
	if err != nil {
		return err
	}
	if !confirmed {
		return errors.New("root privileges required. Run the installer with sudo or as root")
	}
	return nil
}
