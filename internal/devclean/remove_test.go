package devclean

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/katl-dev/katl/internal/devstorage"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// runDir creates a run directory with the marker and returns it checked.
func runDir(t *testing.T) RunDir {
	t.Helper()
	root := filepath.Join(t.TempDir(), RunDirParent, "run-1")
	writeFile(t, filepath.Join(root, RunDirMarker))
	run, err := CheckRunDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// replaceRelease makes release a stand-in for the test's duration.
func replaceRelease(t *testing.T, replacement func(dir string) error) {
	t.Helper()
	real := release
	t.Cleanup(func() { release = real })
	release = replacement
}

func TestRemoveRefusesUnverifiedPaths(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "precious", "file")
	writeFile(t, outside)

	for name, remove := range map[string]func(string) error{
		"worktree": func(p string) error { return Worktree{Path: p}.Remove(t.Context()) },
		"run dir":  func(p string) error { return RunDir{Path: p, Present: true}.Remove() },
	} {
		t.Run(name, func(t *testing.T) {
			if err := remove(filepath.Dir(outside)); err == nil {
				t.Fatal("Remove accepted a path that no check verified")
			}
			if !exists(outside) {
				t.Fatalf("a refused removal deleted %s", outside)
			}
		})
	}
}

func TestRemoveDeletesOnlyTheVerifiedPath(t *testing.T) {
	run := runDir(t)
	victim := filepath.Join(t.TempDir(), "victim")
	writeFile(t, filepath.Join(victim, "file"))
	run.Path = victim

	if err := run.Remove(); err == nil {
		t.Fatal("Remove deleted a path other than the one that was verified")
	}
	if !exists(filepath.Join(victim, "file")) || !exists(run.root) {
		t.Fatal("a refused removal deleted something")
	}
}

func TestRemoveRefusesRootsThatAreNotCleanAbsolutePaths(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim", "file")
	writeFile(t, victim)

	for _, root := range []string{"relative/dir", filepath.Dir(victim) + "/sub/..", ""} {
		run := RunDir{Path: root, root: root, verified: true}
		if err := run.Remove(); err == nil {
			t.Errorf("Remove of %q succeeded", root)
		}
	}
	if !exists(victim) {
		t.Fatalf("a refused removal touched %s", victim)
	}
}

func TestRemoveStaysInsideTree(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	writeFile(t, filepath.Join(outside, "file"))
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	run := runDir(t)
	writeFile(t, filepath.Join(run.root, "_build", "f"))
	writeFile(t, filepath.Join(run.root, "ro", "f"))
	if err := os.Chmod(filepath.Join(run.root, "ro"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(run.root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(run.root, "_build", "deep-link")); err != nil {
		t.Fatal(err)
	}

	if err := run.Remove(); err != nil {
		t.Fatal(err)
	}

	if exists(run.root) {
		t.Fatal("run directory survived")
	}
	info, err := os.Stat(outside)
	if err != nil || !exists(filepath.Join(outside, "file")) {
		t.Fatalf("removal followed a symbolic link out of the tree: %v", err)
	}
	if info.Mode().Perm() != 0o500 {
		t.Fatalf("removal changed the mode of a directory outside the tree to %v", info.Mode().Perm())
	}
}

// A tree that could not be deleted keeps its marker, because the marker is the
// evidence that lets the next attempt delete the directory.
func TestRemoveKeepsMarkerUntilEverythingElseIsGone(t *testing.T) {
	run := runDir(t)
	writeFile(t, filepath.Join(run.root, "_build", "image.iso"))
	writeFile(t, filepath.Join(run.root, "scenarios", "result.json"))
	replaceRelease(t, func(dir string) error {
		if filepath.Base(dir) == "_build" {
			return errors.New("permission denied")
		}
		return devstorage.Release(dir)
	})

	err := run.Remove()

	var left *LeftoverError
	if !errors.As(err, &left) || !strings.Contains(err.Error(), "image.iso") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("Remove() = %v; want a LeftoverError naming the file and the cause", err)
	}
	if exists(filepath.Join(run.root, "scenarios")) {
		t.Fatal("a failure on one entry stopped the removal of the others")
	}
	retry, err := CheckRunDir(run.root)
	if err != nil {
		t.Fatalf("a partly removed run directory is no longer recognised, so a retry would refuse: %v", err)
	}

	release = devstorage.Release
	if err := retry.Remove(); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if exists(run.root) {
		t.Fatal("run directory survived the retry")
	}
}

// A removal that reports success but deletes nothing must not be believed.
func TestRemoveJudgesByTheFilesystem(t *testing.T) {
	run := runDir(t)
	writeFile(t, filepath.Join(run.root, "a", "b", "file"))
	replaceRelease(t, func(string) error { return nil })

	err := run.Remove()

	var left *LeftoverError
	if !errors.As(err, &left) || len(left.Paths) != 1 || left.Paths[0] != filepath.Join(run.root, "a", "b", "file") {
		t.Fatalf("Remove() = %v; want only the file that is still present", err)
	}
}

const mountHelperEnv = "KATL_DEVCLEAN_MOUNT_HELPER"

// TestRemoveRefusesRealMounts mounts a tmpfs and a same-device bind mount in
// a private mount namespace and checks that neither has its contents deleted.
func TestRemoveRefusesRealMounts(t *testing.T) {
	if dir := os.Getenv(mountHelperEnv); dir != "" {
		realMountsHelper(t, dir)
		return
	}
	unshare := workstationtest.Tool(t, "unshare")
	if err := exec.Command(unshare, "-rm", "true").Run(); err != nil {
		t.Skipf("unprivileged mount namespaces unavailable: %v", err)
	}
	dir := t.TempDir()

	cmd := exec.Command(unshare, "-rm", os.Args[0], "-test.run=^TestRemoveRefusesRealMounts$", "-test.v")
	cmd.Env = append(os.Environ(), mountHelperEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// A helper that skips still exits 0, so its own PASS line shows it ran.
	if !strings.Contains(string(out), "--- PASS: TestRemoveRefusesRealMounts") {
		t.Skipf("the mount helper did not run to a pass:\n%s", out)
	}

	// Checked from outside the mount namespace, where the mounts never existed.
	for _, name := range []string{"tmpfs", "bind"} {
		if exists(filepath.Join(dir, "wt", name, "precious")) {
			t.Fatalf("%s: the file appeared on the host filesystem", name)
		}
	}
}

func realMountsHelper(t *testing.T, dir string) {
	root := filepath.Join(dir, "wt")
	source := filepath.Join(dir, "source")
	writeFile(t, filepath.Join(source, "precious"))
	writeFile(t, filepath.Join(root, RunDirMarker))
	for _, name := range []string{"tmpfs", "bind"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mount("tmpfs", filepath.Join(root, "tmpfs"), "tmpfs", 0, ""); err != nil {
		t.Skipf("cannot mount in this namespace: %v", err)
	}
	if err := syscall.Mount(source, filepath.Join(root, "bind"), "", syscall.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "tmpfs", "precious"))

	err := RunDir{Path: root, root: root, verified: true}.Remove()

	if err == nil || !strings.Contains(err.Error(), filepath.Join(root, "bind")) || !strings.Contains(err.Error(), filepath.Join(root, "tmpfs")) {
		t.Fatalf("Remove() = %v; want a refusal naming both mounts", err)
	}
	for _, path := range []string{filepath.Join(root, "tmpfs", "precious"), filepath.Join(root, "bind", "precious"), filepath.Join(source, "precious")} {
		if !exists(path) {
			t.Fatalf("a refused removal deleted %s", path)
		}
	}
}

// A parent that deletes in the build namespace must tell a refusal, which
// changed nothing, from a partial removal that a repeat may finish.
func TestReleaseInTheBuildNamespaceKeepsTheOutcomeOfTheChild(t *testing.T) {
	stub := func(body string) string {
		path := filepath.Join(t.TempDir(), "userns")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dir := filepath.Join(t.TempDir(), "tree")

	t.Setenv(UsernsEnv, stub("exit 0"))
	if err := releaseTree(dir); err != nil {
		t.Fatalf("releaseTree() = %v; want success", err)
	}

	t.Setenv(UsernsEnv, stub("echo 'incomplete: could not remove x' >&2; exit 1"))
	var left *devstorage.LeftoverError
	if err := releaseTree(dir); !errors.As(err, &left) {
		t.Fatalf("releaseTree() = %v; want a LeftoverError", err)
	}

	t.Setenv(UsernsEnv, stub("echo 'refused: it holds mounted filesystems' >&2; exit 2"))
	err := releaseTree(dir)
	if err == nil || errors.As(err, &left) || !strings.Contains(err.Error(), "it holds mounted filesystems") {
		t.Fatalf("releaseTree() = %v; want a refusal that carries the reason", err)
	}
}
