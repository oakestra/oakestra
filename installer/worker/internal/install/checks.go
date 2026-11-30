package install

import (
	"errors"
	"runtime"

	"github.com/oakestra/oakestra/installer/internal/systemd"
)

func checkPrerequisites() error {
	if runtime.GOOS != "linux" {
		return errors.New("the worker installer requires Linux")
	}
	return systemd.CheckRunning()
}
