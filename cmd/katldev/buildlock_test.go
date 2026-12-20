package main

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"testing"
)

func TestHoldBuildOutputsRunsAgainUnderTheLockOnce(t *testing.T) {
	var calls []string
	previous := reexecLocked
	reexecLocked = func(repoRoot string) error {
		calls = append(calls, repoRoot)
		return nil
	}
	t.Cleanup(func() { reexecLocked = previous })

	t.Setenv(buildLockedEnv, "")
	if err := holdBuildOutputs("/repo"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(buildLockedEnv, "1")
	if err := holdBuildOutputs("/repo"); err != nil {
		t.Fatal(err)
	}

	if len(calls) != 1 || calls[0] != "/repo" {
		t.Fatalf("re-executions = %v, want one for an invocation that is not yet locked and none once it is", calls)
	}
}

func TestHoldBuildOutputsFailureStopsTheCommand(t *testing.T) {
	previous := reexecLocked
	reexecLocked = func(string) error { return errors.New("exec failed") }
	t.Cleanup(func() { reexecLocked = previous })
	t.Setenv(buildLockedEnv, "")

	if err := holdBuildOutputs("/repo"); err == nil {
		t.Fatal("holdBuildOutputs() = nil, want the re-execution error")
	}
}

// Clearing the variable alone would leave the lock held for as long as the
// process runs, so the descriptor itself must be closed.
func TestReleaseBuildLockClosesTheDescriptor(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "lock")
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KATL_MKOSI_LOCK_FD", strconv.Itoa(fd))

	releaseBuildLock()

	if _, err := os.Stat("/proc/self/fd/" + strconv.Itoa(fd)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock descriptor %d still open after release: %v", fd, err)
	}
	if value, ok := os.LookupEnv("KATL_MKOSI_LOCK_FD"); ok {
		t.Fatalf("KATL_MKOSI_LOCK_FD = %q after release, want it unset", value)
	}
}
