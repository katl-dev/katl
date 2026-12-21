package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cp -aH: a link named on the command line is followed, as the plain cp calls
// that the command replaces did, and links inside a tree stay links.
func TestCloneFollowsALinkNamedAsASourceAndKeepsLinksInsideATree(t *testing.T) {
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.MkdirAll(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lib, "libx.so.2.0.1"), []byte("library"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libx.so.2.0.1", filepath.Join(lib, "libx.so.2")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "overlay")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"clone", filepath.Join(lib, "libx.so.2"), out}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "tree")
	if err := run([]string{"clone", lib, tree}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	if info, err := os.Lstat(filepath.Join(out, "libx.so.2")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("a link named as a source was not followed: %v, %v", info, err)
	}
	if data, err := os.ReadFile(filepath.Join(out, "libx.so.2")); err != nil || string(data) != "library" {
		t.Fatalf("library = %q, %v", data, err)
	}
	if target, err := os.Readlink(filepath.Join(tree, "libx.so.2")); err != nil || target != "libx.so.2.0.1" {
		t.Fatalf("link inside the tree = %q, %v", target, err)
	}
}

// A release operand that is empty, relative or unclean must never be
// resolved against the working directory, which a removal would then delete.
func TestReleaseRefusesOperandsThatAreNotCleanAbsolutePaths(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "a", "b", "sentinel")
	if err := os.WriteFile(sentinel, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "a"))

	for _, operand := range []string{"", ".", "b/..", "../a", "b", filepath.Join(dir, "a") + "/b/.."} {
		if err := run([]string{"release", operand}, &bytes.Buffer{}); err == nil {
			t.Errorf("release %q succeeded", operand)
		}
	}

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("a refused release deleted the working directory: %v", err)
	}
}

func TestCloneOfOneTreeNamesTheDestination(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run([]string{"clone", src, dst}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	if data, err := os.ReadFile(filepath.Join(dst, "sub", "file")); err != nil || string(data) != "data" {
		t.Fatalf("file = %q, %v", data, err)
	}
}

func TestMisuseIsAUsageError(t *testing.T) {
	for _, args := range [][]string{nil, {"clone", "only-one"}, {"pin", "a"}, {"release"}, {"root", "extra"}, {"unknown"}, {"hold", "lock"}, {"hold", "--", "true"}, {"checkout"}, {"checkout", "--flavour", "lts"}, {"checkout", "extra", "--", "true"}, {"seed-root", "src"}, {"seed-root", "--for", "w", "src"}, {"prepare", "extra"}, {"prepare", "--flavour", "bogus"}, {"fits", "extra"}, {"touch"}, {"collect", "extra"}} {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Errorf("run(%q) succeeded", args)
		} else if _, ok := err.(usageError); !ok {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}
}

// checkoutRoot returns a storage root, chosen by the environment, whose image
// cache holds one tree.
func checkoutRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("KATL_DEV_CACHE", root)
	if err := os.MkdirAll(filepath.Join(root, "mkosi", "image-cache", "old.cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// The command receives the directories in place of its placeholders, and what
// it adds to them is the shared cache's content once it succeeds. A wrong
// implementation that passed the placeholders through, or that never checked
// in, leaves the cache as it was.
func TestCheckoutGivesTheCommandTheCachesAndPublishesWhatItAdded(t *testing.T) {
	root := checkoutRoot(t)

	err := run([]string{"checkout", "--", "sh", "-c", `mkdir "$1/new.cache" && echo built > "$1/new.cache/data" && test -d "$2"`, "sh", "{image-cache}", "{package-cache}"}, &bytes.Buffer{})

	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "mkosi", "image-cache", "new.cache", "data")); err != nil || string(data) != "built\n" {
		t.Fatalf("published tree = %q, %v", data, err)
	}
}

// The status of the build is the command's own, and a failed build leaves the
// caches as they were. A wrong implementation that always exits 0 hides the
// failure from the caller, and one that publishes anyway keeps a half-built
// tree that later builds trust.
func TestCheckoutEndsWithTheCommandsStatusAndPublishesNothingOnFailure(t *testing.T) {
	root := checkoutRoot(t)

	used := filepath.Join(t.TempDir(), "image-cache")
	err := run([]string{"checkout", "--", "sh", "-c", `echo "$1" > "$2"; mkdir "$1/half.cache"; exit 7`, "sh", "{image-cache}", used}, &bytes.Buffer{})

	var status exitStatus
	if !errors.As(err, &status) || status != 7 {
		t.Fatalf("checkout = %v, want status 7", err)
	}
	if dir, _ := os.ReadFile(used); !strings.Contains(string(dir), "checkouts") {
		t.Skip("the test directory's filesystem cannot seed a private checkout, so the build writes the shared cache directly")
	}
	if _, err := os.Stat(filepath.Join(root, "mkosi", "image-cache", "half.cache")); err == nil {
		t.Fatal("a failed build published its tree")
	}
}

// asDevstorage lets the tests run this test binary as the command, which
// hold needs because it replaces its process.
func init() {
	if os.Getenv("KATL_TEST_AS_DEVSTORAGE") == "1" {
		main()
		os.Exit(0)
	}
}

func command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), "KATL_TEST_AS_DEVSTORAGE=1")
	return cmd
}

// The command runs with the lock held and names its descriptor in the
// environment, so that nested builds neither wait for nor release it. A wrong
// implementation that releases the lock before running the command, or does
// not pass it on, lets another build in while this one runs.
func TestHoldRunsTheCommandWithTheLockHeldAndInherited(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	cmd := command(t, "hold", lock, "--", "sh", "-c",
		`flock -n "$KATL_MKOSI_LOCK_FD" && echo "$KATL_MKOSI_LOCK_FD" reacquired; flock -n "$1" -c true && echo free || echo held`, "sh", lock)

	out, err := cmd.CombinedOutput()

	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Re-locking through the inherited descriptor is the same open file
	// description, so it succeeds; a fresh open of the file must be refused.
	if want := "held\n"; !strings.HasSuffix(string(out), want) || strings.Contains(string(out), "free") {
		t.Fatalf("output = %q, want the lock held by the command", out)
	}
}

// A nested build holds the lock of the build that started it. Taking it again
// would wait for its own parent for ever.
func TestNestedHoldOfTheSameLockRunsWithoutWaiting(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	cmd := command(t, "hold", lock, "--", "sh", "-c", `"$1" hold "$2" -- echo nested`, "sh", os.Args[0], lock)
	done := make(chan []byte, 1)
	go func() {
		out, _ := cmd.CombinedOutput()
		done <- out
	}()

	select {
	case out := <-done:
		if !strings.Contains(string(out), "nested") {
			t.Fatalf("output = %q", out)
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("a nested hold of the same lock waited for its parent")
	}
}

// Scripts re-run themselves under a lock only when they do not hold it. A wrong
// implementation that compares lock file names and not the open file reports a
// lock held that this process merely names.
func TestHoldingReportsOnlyAnInheritedLock(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	if err := command(t, "holding", lock).Run(); err == nil {
		t.Fatal("holding reported a lock this process never took")
	}

	held := command(t, "hold", lock, "--", os.Args[0], "holding", lock)
	held.Env = append(held.Env, "KATL_TEST_AS_DEVSTORAGE=1")
	if output, err := held.CombinedOutput(); err != nil {
		t.Fatalf("holding inside hold: %v\n%s", err, output)
	}
}

// A held lock is a use of its directory, so that a collector never releases
// the output directory of a build that runs, and touch records one by hand.
func TestHoldAndTouchRecordTheUseOfADirectory(t *testing.T) {
	dir := t.TempDir()
	if err := command(t, "hold", filepath.Join(dir, "lock"), "--", "true").Run(); err != nil {
		t.Fatal(err)
	}
	fixtures := t.TempDir()

	if err := run([]string{"touch", fixtures}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	for _, stamped := range []string{dir, fixtures} {
		if _, err := os.Stat(filepath.Join(stamped, ".katl-used")); err != nil {
			t.Errorf("%s has no stamp: %v", stamped, err)
		}
	}
}

// collect covers the worktrees of the checkout it runs in, not only the root.
// A wrong implementation that releases the root's caches alone leaves each
// worktree's old output directories to fill the disk.
func TestCollectReleasesUnusedDataOfTheCheckoutsWorktrees(t *testing.T) {
	repo := t.TempDir()
	t.Setenv("KATL_DEV_CACHE", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	if output, err := exec.Command("git", "-C", repo, "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, output)
	}
	stale, recent := filepath.Join(repo, "_build", "vmtest"), filepath.Join(repo, "_build", "mkosi")
	for _, dir := range []string{stale, recent} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)

	if err := run([]string{"collect"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(stale); err == nil {
		t.Error("a fixture cache unused for 30 days survives")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Errorf("a directory in use was released: %v", err)
	}
}

// A runner decides from fits whether a root can seed work, so a root that
// records another environment must end the command with status 1 and say why.
func TestFitsEndsWithStatusOneForARootThatDoesNotMatch(t *testing.T) {
	t.Setenv("KATL_DEV_CACHE", filepath.Join(t.TempDir(), "root"))
	t.Chdir(t.TempDir())
	var log bytes.Buffer
	stderr = &log
	t.Cleanup(func() { stderr = os.Stderr })

	err := run([]string{"fits"}, &bytes.Buffer{})

	var status exitStatus
	if !errors.As(err, &status) || status != 1 {
		t.Fatalf("fits = %v, want exit status 1", err)
	}
	if !strings.Contains(log.String(), "prepare") {
		t.Errorf("fits said %q, want guidance to prepare the root", log.String())
	}
}
