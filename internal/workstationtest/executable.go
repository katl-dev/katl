package workstationtest

import (
	"os"
	"syscall"
	"testing"
)

// WriteExecutable writes a file that the test, or a process it starts, will run.
// Use it instead of os.WriteFile wherever other goroutines, such as parallel
// tests, may start processes.
//
// A child forked while the file is open for writing holds that descriptor until
// it execs, and running the file in that window fails with ETXTBSY. Holding
// ForkLock from open to close keeps this process from forking in between.
func WriteExecutable(t testing.TB, path, content string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write executable: %v", err)
	}
}
