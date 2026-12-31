package scriptstest

import (
	"fmt"
	"os"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	layout, err := os.MkdirTemp("", "kernel-layout-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(layout)

	// kernelFixtureLocks fills this layout for the script fixtures.
	if err := os.Setenv("KATL_KERNEL_LAYOUT", layout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return workstationtest.Run(m, nil)
}
