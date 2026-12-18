//go:build !unix

package cmd

func temporaryRunnerGroup() int { return 0 }
