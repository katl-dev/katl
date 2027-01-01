package workstationtest

import (
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestWriteExecutableRunsWhileProcessesStart(t *testing.T) {
	truePath := Tool(t, "true")
	stop := make(chan struct{})
	var forkers sync.WaitGroup
	defer forkers.Wait()
	defer close(stop)
	for range 4 {
		forkers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					if err := exec.Command(truePath).Run(); err != nil {
						t.Errorf("start concurrent process: %v", err)
						return
					}
				}
			}
		})
	}

	// An unguarded write fails with "text file busy" within a few dozen runs.
	dir := t.TempDir()
	for i := range 200 {
		path := filepath.Join(dir, strconv.Itoa(i))
		WriteExecutable(t, path, "#!/bin/sh\n")
		if err := exec.Command(path).Run(); err != nil {
			t.Fatalf("run executable %d: %v", i, err)
		}
	}
}
