//go:build unix

package cmd

import (
	"os"
	"syscall"
)

func temporaryRunnerGroup() int {
	if group := syscall.Getpgrp(); group == os.Getpid() {
		return group
	}
	return 0
}
