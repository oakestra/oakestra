package systemd

import (
	"errors"

	"github.com/spf13/afero"
)

// CheckRunning reports an error when systemd is not managing the system.
func CheckRunning() error {
	return CheckRunningInFs(afero.NewOsFs())
}

func CheckRunningInFs(fs afero.Fs) error {
	// sd_booted checks for the same directory.
	if info, err := fs.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		return errors.New("systemd is not running on this machine")
	}
	return nil
}
