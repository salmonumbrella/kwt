//go:build unix

package cmd

import "syscall"

func temporaryRunnerGroup() int {
	return syscall.Getpgrp()
}
