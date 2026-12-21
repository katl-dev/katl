// Command katl-devstorage exposes the development storage owner to shell:
// cloning, pinning and releasing files and trees, the storage root, the locks
// and caches that builds share, and seeded roots.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/katl-dev/katl/internal/devclean"
	"github.com/katl-dev/katl/internal/devstorage"
	"github.com/katl-dev/katl/internal/flavour"
)

const usage = `usage: katl-devstorage root
       katl-devstorage clone SRC DST
       katl-devstorage clone SRC... DIR
       katl-devstorage pin SRC DST
       katl-devstorage release DIR...
       katl-devstorage hold LOCKFILE -- COMMAND [ARGUMENT...]
       katl-devstorage holding LOCKFILE
       katl-devstorage touch DIR...
       katl-devstorage collect
       katl-devstorage checkout [--flavour standard|lts] -- COMMAND [ARGUMENT...]
       katl-devstorage seed-root [--for WORKTREE] SRC DST
       katl-devstorage prepare [--flavour standard|lts]...
       katl-devstorage fits`

// Exit statuses: a usage error changed nothing; a failure may have changed
// something, and a release that left entries behind can be repeated.
const (
	exitFailed = 1
	exitUsage  = 2
)

// stderr receives the messages of waits and of cache publication.
var stderr io.Writer = os.Stderr

func main() {
	err := run(os.Args[1:], os.Stdout)
	var usageErr usageError
	var childErr exitStatus
	switch {
	case err == nil:
	case errors.As(err, &childErr):
		os.Exit(int(childErr))
	case errors.As(err, &usageErr):
		fmt.Fprintln(os.Stderr, "katl-devstorage:", err)
		os.Exit(exitUsage)
	default:
		fmt.Fprintln(os.Stderr, "katl-devstorage:", err)
		os.Exit(exitFailed)
	}
}

// exitStatus is the status of a command that checkout ran, for checkout to exit
// with.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("the command exited with status %d", int(e)) }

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
	case "hold":
		return hold(operands)
	case "holding":
		// Whether this process inherited the lock, for scripts that re-run
		// themselves under it.
		if len(operands) != 1 {
			return usageError(usage)
		}
		if !devstorage.Holds(operands[0]) {
			return exitStatus(1)
		}
	case "touch":
		if len(operands) == 0 {
			return usageError(usage)
		}
		var errs []error
		for _, dir := range operands {
			errs = append(errs, devstorage.Touch(dir))
		}
		return errors.Join(errs...)
	case "collect":
		if len(operands) != 0 {
			return usageError(usage)
		}
		return collect()
	case "checkout":
		return checkout(operands)
	case "seed-root":
		return seedRoot(operands)
	case "prepare":
		return prepare(operands)
	case "fits":
		return fits(operands)
	default:
		return usageError(usage)
	}
	return nil
}

// seedRoot seeds a root. With --for it seeds only from a root that fits the
// worktree, and otherwise creates an empty root, saying why.
func seedRoot(operands []string) error {
	flags := flag.NewFlagSet("seed-root", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	worktree := flags.String("for", "", "worktree whose environment the source root must fit")
	if err := flags.Parse(operands); err != nil || flags.NArg() != 2 {
		return usageError(usage)
	}
	if *worktree == "" {
		return devstorage.SeedRoot(flags.Arg(0), flags.Arg(1), stderr)
	}
	return devstorage.SeedRootFor(flags.Arg(0), flags.Arg(1), *worktree, stderr)
}

// prepare fills the storage root from the network for the worktree in the
// working directory.
func prepare(operands []string) error {
	flags := flag.NewFlagSet("prepare", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var flavours []string
	flags.Func("flavour", "flavour whose images to prepare, repeatable; default all", func(value string) error {
		kind, err := flavour.Normalize(value)
		flavours = append(flavours, kind)
		return err
	})
	if err := flags.Parse(operands); err != nil || flags.NArg() != 0 {
		return usageError(usage)
	}
	if len(flavours) == 0 {
		flavours = flavour.Supported()
	}
	root, err := devstorage.Root()
	if err != nil {
		return err
	}
	worktree, err := os.Getwd()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return devstorage.Prepare(ctx, root, worktree, flavours, runFetch, stderr)
}

// runFetch is the command runner of prepare.
func runFetch(ctx context.Context, dir string, env []string, argv ...string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	return cmd.Run()
}

// fits ends with status 1 and the reason on standard error when the storage
// root does not record the environment of the worktree in the working
// directory, for a runner to decide whether the root can seed work.
func fits(operands []string) error {
	if len(operands) != 0 {
		return usageError(usage)
	}
	root, err := devstorage.Root()
	if err != nil {
		return err
	}
	worktree, err := os.Getwd()
	if err != nil {
		return err
	}
	fit, err := devstorage.Fits(root, worktree)
	if err != nil {
		return err
	}
	if !fit.Matches {
		fmt.Fprintln(stderr, "katl-devstorage:", fit.Reason)
		return exitStatus(1)
	}
	return nil
}

// commandAfterSeparator returns the arguments before and after the first "--".
func commandAfterSeparator(operands []string) (before, command []string, err error) {
	for i, operand := range operands {
		if operand == "--" {
			if i+1 == len(operands) {
				break
			}
			return operands[:i], operands[i+1:], nil
		}
	}
	return nil, nil, usageError(usage)
}

// collect releases the build data of the checkout in the working directory that
// the lifecycle rules say has expired.
func collect() error {
	root, err := devstorage.Root()
	if err != nil {
		return err
	}
	worktrees, err := devclean.WorktreePaths(context.Background(), os.Environ(), ".")
	if err != nil {
		return err
	}
	return devstorage.Collect(root, worktrees, stderr)
}

// hold runs a command with a lock held, as devstorage.Hold describes.
func hold(operands []string) error {
	before, command, err := commandAfterSeparator(operands)
	if err != nil || len(before) != 1 {
		return usageError(usage)
	}
	return devstorage.Hold(before[0], command, stderr)
}

// checkout runs a command against a checkout of mkosi's caches, giving it the
// directories in place of the arguments {image-cache} and {package-cache}, and
// ends with the command's status. Check-in happens here, in the process that
// holds the checkout's lock, so that a killed build's checkout is one whose
// lock is free.
func checkout(operands []string) error {
	before, command, err := commandAfterSeparator(operands)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet("checkout", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	kind := flags.String("flavour", "standard", "kernel flavour of the image cache")
	if err := flags.Parse(before); err != nil || flags.NArg() != 0 {
		return usageError(usage)
	}

	cwd, _ := os.Getwd()
	checkedOut, err := devstorage.CheckOut(*kind, fmt.Sprintf("pid %d in %s: %s", os.Getpid(), cwd, strings.Join(command, " ")), stderr)
	if err != nil {
		return err
	}
	argv := slices.Clone(command)
	for i, argument := range argv {
		switch argument {
		case "{image-cache}":
			argv[i] = checkedOut.ImageCache
		case "{package-cache}":
			argv[i] = checkedOut.PackageCache
		}
	}

	status, runErr := runCommand(argv, checkedOut.Held())
	// A cache never changes a result: failing to publish one is reported and
	// does not fail the build that finished.
	if err := checkedOut.CheckIn(runErr == nil && status == 0); err != nil {
		fmt.Fprintf(stderr, "katl-devstorage: could not publish the build's caches: %v\n", err)
	}
	if runErr != nil {
		return runErr
	}
	if status != 0 {
		return exitStatus(status)
	}
	return nil
}

// runCommand runs argv with the open files inherited, passes termination signals on
// to it, and returns its exit status, 128 and the signal number if a signal
// ended it.
func runCommand(argv []string, inherit []*os.File) (int, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = inherit
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() {
		for sig := range signals {
			_ = cmd.Process.Signal(sig)
		}
	}()
	err := cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	return 0, err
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
