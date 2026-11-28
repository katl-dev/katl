package main

import (
	"fmt"
	"io"

	"github.com/katl-dev/katl/internal/glibcabi"
)

func runGlibcBaseline(command string, args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("%s requires a runtime root directory", command)
	}
	root := args[0]
	if command == "measure-glibc-baseline" {
		return glibcabi.WriteMeasurement(stdout, root)
	}
	baseline, err := glibcabi.Baseline()
	if err != nil {
		return err
	}
	if err := baseline.CheckRoot(root); err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, "runtime glibc baseline: passed")
	return err
}
