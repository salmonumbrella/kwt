//go:build unix

package cmd

import "syscall"

func temporaryRunnerGroup() int {
	pgid := syscall.Getpgrp()
	if pgid != syscall.Getpid() {
		return 0
	}
	return pgid
}
