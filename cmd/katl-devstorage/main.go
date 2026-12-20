// Command katl-devstorage exposes the development storage owner to shell:
// cloning, pinning and releasing files and trees, and the storage root.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/katl-dev/katl/internal/devstorage"
)

const usage = `usage: katl-devstorage root
       katl-devstorage clone SRC DST
       katl-devstorage clone SRC... DIR
       katl-devstorage pin SRC DST
       katl-devstorage release DIR...`

// Exit statuses: a usage error changed nothing; a failure may have changed
// something, and a release that left entries behind can be repeated.
const (
	exitFailed = 1
	exitUsage  = 2
)

func main() {
	err := run(os.Args[1:], os.Stdout)
	var usageErr usageError
	switch {
	case err == nil:
	case errors.As(err, &usageErr):
		fmt.Fprintln(os.Stderr, "katl-devstorage:", err)
		os.Exit(exitUsage)
	default:
		fmt.Fprintln(os.Stderr, "katl-devstorage:", err)
		os.Exit(exitFailed)
	}
}

type usageError string

func (e usageError) Error() string { return string(e) }

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return usageError(usage)
	}
	operands := args[1:]
	switch args[0] {
	case "root":
		if len(operands) != 0 {
			return usageError(usage)
		}
		root, err := devstorage.Root()
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, root)
	case "clone":
		if len(operands) < 2 {
			return usageError(usage)
		}
		return clone(operands[:len(operands)-1], operands[len(operands)-1])
	case "pin":
		if len(operands) != 2 {
			return usageError(usage)
		}
		return devstorage.Pin(operands[0], operands[1])
	case "release":
		if len(operands) == 0 {
			return usageError(usage)
		}
		// Operands go to Release as given. Making them absolute would turn
		// an empty operand, or one that cleans to a parent, into the working
		// directory.
		var errs []error
		for _, dir := range operands {
			errs = append(errs, devstorage.Release(dir))
		}
		return errors.Join(errs...)
	default:
		return usageError(usage)
	}
	return nil
}

// clone copies like cp -aH: a file shares its blocks where it can, a directory
// becomes an equal tree that keeps the symbolic links inside it, and a
// symbolic link named as a source is followed, as the plain cp calls it
// replaces did. With one source dst is the new path; with several it is a
// directory that receives them.
func clone(sources []string, dst string) error {
	if len(sources) == 1 {
		if info, err := os.Stat(dst); err != nil || !info.IsDir() {
			return cloneEntry(sources[0], dst)
		}
	}
	info, err := os.Stat(dst)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dst)
	}
	for _, src := range sources {
		if err := cloneEntry(src, filepath.Join(dst, filepath.Base(src))); err != nil {
			return err
		}
	}
	return nil
}

func cloneEntry(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return devstorage.CloneFile(src, dst, info.Mode().Perm())
	}
	// Seeding a tree replaces what is at dst, so dst must name it exactly.
	if dst == "" || filepath.Clean(dst) != dst {
		return fmt.Errorf("refusing to seed %q: not a clean path", dst)
	}
	abs, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	return devstorage.SeedTree(src, abs)
}
