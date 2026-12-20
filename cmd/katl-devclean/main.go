// Command katl-devclean decides whether scripts/vmtest-clean and
// scripts/worktree-clean may delete the path they were given, and deletes it.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/katl-dev/katl/internal/devclean"
	"github.com/katl-dev/katl/internal/devstorage"
)

const usage = "usage: katl-devclean run-dir <path> | remove run-dir <path> | remove owned-run-dir <run-id> <path> | remove worktree <repo> <path> <script>; the parent runs release-tree <path> in the build namespace"

func main() {
	err := run(context.Background(), os.Args[1:])
	if err == nil {
		return
	}
	var left *devclean.LeftoverError
	var treeLeft *devstorage.LeftoverError
	if errors.As(err, &left) || errors.As(err, &treeLeft) {
		fmt.Fprintln(os.Stderr, "incomplete:", err)
		os.Exit(devclean.ExitIncomplete)
	}
	fmt.Fprintln(os.Stderr, "refused:", err)
	os.Exit(devclean.ExitRefused)
}

// run prints key=value lines describing what the caller may delete, or what
// remove deleted.
func run(ctx context.Context, args []string) error {
	switch {
	case len(args) == 2 && args[0] == devclean.ReleaseTreeCommand:
		// The tree was verified by the parent, which runs this in the build
		// namespace so that the subordinate IDs of a build are mapped.
		return devstorage.Release(args[1])
	case len(args) == 2 && args[0] == "run-dir":
		dir, err := devclean.CheckRunDir(args[1])
		if err != nil {
			return err
		}
		fmt.Printf("path=%s\npresent=%t\n", dir.Path, dir.Present)
	case len(args) == 3 && args[0] == "remove" && args[1] == "run-dir":
		dir, err := devclean.CheckRunDir(args[2])
		if err != nil {
			return err
		}
		if err := dir.Remove(); err != nil {
			return err
		}
		fmt.Printf("path=%s\n", dir.Path)
	case len(args) == 4 && args[0] == "remove" && args[1] == "owned-run-dir":
		dir, err := devclean.CheckOwnedRunDir(args[3], args[2])
		if err != nil {
			return err
		}
		if err := dir.Remove(); err != nil {
			return err
		}
		fmt.Printf("path=%s\n", dir.Path)
	case len(args) == 5 && args[0] == "remove" && args[1] == "worktree":
		lookup := devclean.GitHubLookup{Environ: os.Environ(), Repo: args[2]}
		wt, err := devclean.CheckWorktree(ctx, os.Environ(), lookup, args[2], args[3])
		if err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		if err := wt.CheckNotInUse(args[4], cwd); err != nil {
			return err
		}
		if err := wt.Remove(ctx); err != nil {
			return err
		}
		deleted, kept := wt.DeleteBranchIfUnmoved(ctx)
		fmt.Printf("path=%s\nbranch=%s\ndelete-branch=%t\nkeep-reason=%s\nmerged-pr=%d\ntip=%s\nbranch-deleted=%t\nbranch-kept=%s\n", wt.Path, wt.Branch, wt.DeleteBranch, wt.KeepReason, wt.MergedPR, wt.Tip, deleted, kept)
	default:
		return fmt.Errorf("%s", usage)
	}
	return nil
}
