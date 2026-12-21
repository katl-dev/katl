package main

import (
	"bytes"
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
	"sync"
	"syscall"

	"github.com/katl-dev/katl/internal/devstorage"
	"github.com/katl-dev/katl/internal/flavour"
)

type gateGroup struct {
	name string
	args []string
}

func runGate(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("vmtest-run gate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	runner := flags.String("runner", "", "path to scripts/vmtest-run")
	id := flags.String("id", "", "run ID prefix")
	flavours := flags.String("flavour", "", "comma-separated kernel flavours")
	affected := flags.Bool("affected", false, "test affected CI groups")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *runner == "" || *id == "" {
		return errors.New("missing VM test runner or run ID")
	}
	if *flavours == "" && *affected {
		*flavours = strings.Join(kernelFlavours, ",")
	}
	var selected []string
	for _, value := range strings.Split(*flavours, ",") {
		normalized, err := flavour.Normalize(value)
		if err != nil || value == "" || slices.Contains(selected, normalized) {
			return errors.New("--flavour requires standard, lts, or both without duplicates")
		}
		selected = append(selected, normalized)
	}
	for _, name := range []string{"KATL_VMTEST_RUN_ID", "KATL_VMTEST_RUN_DIR", "KATL_VMTEST_LIBVIRT_DOMAIN_PREFIX", "KATL_MKOSI_BUILD_DIR"} {
		if os.Getenv(name) != "" {
			return fmt.Errorf("unset %s to let the gate allocate paths and identities", name)
		}
	}

	jobs := []gateGroup{{args: flags.Args()}}
	if *affected {
		if flags.NArg() != 0 {
			return errors.New("--affected supplies the Go test arguments from the CI plan")
		}
		var err error
		jobs, err = affectedGateGroups()
		if err != nil {
			return err
		}
	}
	if len(jobs) == 0 {
		fmt.Fprintln(stdout, "vmtest gate: no affected groups")
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	type result struct {
		summary string
		err     error
	}
	results := make([]result, len(selected))
	var workers sync.WaitGroup
	for i, kernel := range selected {
		workers.Go(func() {
			var summary bytes.Buffer
			err := runFlavour(ctx, *runner, *id+"-"+kernel, kernel, jobs, &summary, stderr)
			results[i] = result{summary.String(), err}
		})
	}
	workers.Wait()

	fmt.Fprintln(stdout, "vmtest gate summary:")
	var errs []error
	for _, outcome := range results {
		fmt.Fprint(stdout, outcome.summary)
		errs = append(errs, outcome.err)
	}
	return errors.Join(errs...)
}

func affectedGateGroups() ([]gateGroup, error) {
	// CI plans from commits, but the runner tests the working tree, so the two
	// agree only on a clean tree.
	status, err := exec.Command("git", "status", "--porcelain").Output()
	if err != nil {
		return nil, fmt.Errorf("read working tree status: %w", err)
	}
	if len(status) != 0 {
		return nil, errors.New("--affected plans from committed changes, but the working tree has uncommitted or untracked changes; commit them or run git stash -u, or name the tests to run")
	}
	baseOutput, err := exec.Command("git", "merge-base", "origin/main", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("find merge base with origin/main: %w", err)
	}
	base := strings.TrimSpace(string(baseOutput))
	changes, err := exec.Command("git", "diff", "--name-only", "--no-renames", "-z", base, "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("read changes from %s to HEAD: %w", base, err)
	}
	paths, err := readChangedPaths(bytes.NewReader(changes))
	if err != nil {
		return nil, err
	}
	decision, _ := selectVMs(paths, affectedVMs, base)
	var jobs []gateGroup
	for _, group := range batchGroups(decision.groups) {
		jobs = append(jobs, gateGroup{
			name: group.Name,
			args: []string{group.Package, "-run", "^(" + group.Tests + ")$", "-count=1"},
		})
	}
	return jobs, nil
}

// gateBuildDir is the output directory a flavour's runs own. It lies outside
// _build/mkosi, and the runner derives the flavour's fixture cache from it as
// the sibling vmtest directory, so installed-runtime fixtures, which have one
// slot per node name, never share a cache between flavours.
func gateBuildDir(kernel string) (string, error) {
	root, err := filepath.Abs(filepath.Join("_build", "gate", kernel))
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "mkosi"), nil
}

func runFlavour(ctx context.Context, runner, id, kernel string, jobs []gateGroup, summary, stderr io.Writer) error {
	fmt.Fprintf(summary, "%s gate %s\n", kernel, id)
	buildDir, err := gateBuildDir(kernel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return err
	}

	var errs []error
	for _, job := range jobs {
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		runID := id
		if job.name != "" {
			runID += "-" + job.name
		}
		fmt.Fprintf(stderr, "vmtest gate: starting %s (%s)\n", runID, buildDir)
		cmd := exec.CommandContext(ctx, runner, append([]string{"--"}, job.args...)...)
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.Env = append(os.Environ(),
			"KATL_FLAVOUR="+kernel,
			"KATL_MKOSI_BUILD_DIR="+buildDir,
			"KATL_VMTEST_RUN_ID="+runID,
			"KATL_VMTEST_SUITE=required",
		)
		cmd.Stdout = summary
		cmd.Stderr = stderr
		fmt.Fprintf(summary, "  run %s\n", runID)
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(summary, "  %s: %v\n", runID, err)
			errs = append(errs, fmt.Errorf("%s: %w", runID, err))
		}
	}
	if len(errs) > 0 {
		// A failed gate keeps its fixtures for the retry, and the next
		// gate that passes releases them.
		return errors.Join(errs...)
	}
	// The fixture cache is the gate's own, derived from the build directory
	// as scripts/vmtest-run derives it, and nothing reads it once the gate has
	// passed.
	if err := devstorage.Release(filepath.Join(filepath.Dir(buildDir), "vmtest")); err != nil {
		return fmt.Errorf("release the %s fixture cache: %w", kernel, err)
	}
	return nil
}
