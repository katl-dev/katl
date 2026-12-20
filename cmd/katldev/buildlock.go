package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// buildLockedEnv marks an invocation that scripts/mkosi already runs under the
// build lock.
const buildLockedEnv = "KATLDEV_OUTPUT_LOCKED"

// reexecLocked is set by main. Tests call commands in-process, and replacing
// the test binary would end them.
var reexecLocked func(repoRoot string) error

// holdBuildOutputs runs this invocation again under the build lock, so a build
// in another worktree cannot publish between this command's build and the
// moment it has read or booted the result. scripts/mkosi owns the lock and its
// builds inherit it. The caller releases it with releaseBuildLock once nothing
// reads the build directory any more; exiting releases it too.
func holdBuildOutputs(repoRoot string) error {
	if reexecLocked == nil || os.Getenv(buildLockedEnv) != "" {
		return nil
	}
	return reexecLocked(repoRoot)
}

func execUnderBuildLock(repoRoot string) error {
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find katldev to run under the build lock: %w", err)
	}
	argv := append([]string{filepath.Join(repoRoot, "scripts", "mkosi"), "with-lock", self}, os.Args[1:]...)
	return syscall.Exec(argv[0], argv, append(os.Environ(), buildLockedEnv+"=1"))
}

// releaseBuildLock closes the descriptor that holds the build lock for this
// process. Builds started earlier have exited, so the lock is released.
func releaseBuildLock() {
	if fd, err := strconv.Atoi(os.Getenv("KATL_MKOSI_LOCK_FD")); err == nil {
		_ = syscall.Close(fd)
	}
	_ = os.Unsetenv("KATL_MKOSI_LOCK_FD")
}
