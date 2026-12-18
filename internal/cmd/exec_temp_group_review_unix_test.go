//go:build unix

package cmd

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemporaryRunnerGroupOnlyWhenLeader(t *testing.T) {
	want := 0
	if syscall.Getpgrp() == os.Getpid() {
		want = os.Getpid()
	}
	require.Equal(t, want, temporaryRunnerGroup())
}
