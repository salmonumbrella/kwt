//go:build unix

package cmd

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTemporaryRunnerGroupAlwaysReturnsGroup(t *testing.T) {
	if env := os.Getenv("KWT_TEST_GROUP_CHECK"); env != "" {
		pgid := temporaryRunnerGroup()
		os.Stdout.WriteString(strconv.Itoa(pgid))
		os.Exit(0)
	}
	for _, leader := range []bool{true, false} {
		name := "non-leader"
		if leader {
			name = "leader"
		}
		t.Run(name, func(t *testing.T) {
			child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTemporaryRunnerGroupAlwaysReturnsGroup$")
			child.Env = append(os.Environ(), "KWT_TEST_GROUP_CHECK=1")
			if leader {
				child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			}
			out, err := child.Output()
			require.NoError(t, err)
			got, err := strconv.Atoi(string(out))
			require.NoError(t, err)
			require.NotZero(t, got, "temporaryRunnerGroup() must never return 0")
		})
	}
}
