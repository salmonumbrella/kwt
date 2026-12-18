//go:build unix

package lifecycle

import (
	"errors"
	"syscall"
)

func temporaryGroupAlive(pgid int) (bool, error) {
	if pgid <= 0 {
		return false, errors.New("temporary runner group is unknown")
	}
	err := syscall.Kill(-pgid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, nil
	}
	return false, err
}

const temporaryGroupSupported = true
