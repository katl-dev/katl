package scriptstest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/katl-dev/katl/internal/gittest"
	"github.com/katl-dev/katl/internal/workstationtest"
)

// In the build namespace the caller's own files belong to the overflow ID, so
// OpenSSH refuses the caller's SSH configuration and git cannot fetch over
// SSH. The clean-up scripts therefore decide as the caller and enter the
// namespace only to delete a tree, which needs the subordinate IDs it maps.
// This runs the real wrapper, and skips where the host cannot enter the
// namespace, as it cannot inside the hermetic sandbox.
func TestWorktreeCleanDecidesAsTheCallerAndDeletesSubordinateOwnedFiles(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	userns := filepath.Join(root, "scripts", "mkosi-userns")
	if out, err := exec.Command(userns, "true").CombinedOutput(); err != nil {
		t.Skipf("scripts/mkosi-userns cannot enter the build namespace here, so subordinate-owned files cannot be created: %v\n%s", err, out)
	}
	if os.Getuid() == 0 {
		t.Skip("the caller is root, so its namespace and the build namespace cannot be told apart")
	}

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Subordinate-owned files cannot be deleted by the test's own cleanup.
	t.Cleanup(func() { _ = exec.Command(userns, "rm", "-rf", "--", base).Run() })

	repo, wt, origin := filepath.Join(base, "repo"), filepath.Join(base, "wt"), filepath.Join(base, "origin.git")
	env := gittest.Env(os.Environ(), repo)
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git(base, "init", "--quiet", "--bare", "--initial-branch=main", origin)
	git(base, "init", "--quiet", "--initial-branch=main", repo)
	git(repo, "remote", "add", "origin", "ssh://git@example.invalid"+origin)
	git(repo, "commit", "--quiet", "--allow-empty", "-m", "base")
	git(repo, "push", "--quiet", origin, "main")
	git(repo, "fetch", "--quiet", origin, "main:refs/remotes/origin/main")
	git(repo, "worktree", "add", "--quiet", "-b", "feature", wt, "main")
	git(wt, "push", "--quiet", origin, "feature")

	owned := filepath.Join(wt, "_build", "owned")
	if err := os.MkdirAll(owned, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(owned, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(userns, "chown", "-R", "1:1", owned).CombinedOutput(); err != nil {
		t.Fatalf("chown into the subordinate range: %v\n%s", err, out)
	}
	info, err := os.Stat(filepath.Join(owned, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ownerUID(t, info); got == uint32(os.Getuid()) {
		t.Fatalf("the fixture file belongs to the caller (%d), so it proves nothing", got)
	}

	// The stub plays the SSH server on this host and records which user ran
	// it. Git runs it for the fetch that confirms the branch is pushed.
	log := filepath.Join(base, "ssh.log")
	stub := filepath.Join(base, "ssh")
	workstationtest.WriteExecutable(t, stub, "#!/bin/sh\nid -u >> \"$KATL_TEST_SSH_LOG\"\nfor last; do :; done\nexec sh -c \"$last\"\n")

	// The wrapper finds katl-devclean on PATH, as it does where one is installed.
	bin := t.TempDir()
	buildCommand(t, bin, "katl-devclean")

	cmd := exec.Command(filepath.Join(root, "scripts", "worktree-clean"), wt)
	cmd.Dir = repo
	cmd.Env = append(env,
		"PATH="+bin+string(os.PathListSeparator)+pathWithoutDevclean(),
		"GIT_SSH_COMMAND="+stub,
		"KATL_TEST_SSH_LOG="+log,
		"KATL_REPO_ROOT="+repo,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("worktree-clean failed: %v\n%s", err, out)
	}

	if _, err := os.Lstat(wt); err == nil {
		t.Fatalf("the worktree with subordinate-owned files survived:\n%s", out)
	}
	recorded, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("git never fetched over SSH, so the policy was not exercised: %v\n%s", err, out)
	}
	for _, uid := range strings.Fields(string(recorded)) {
		if uid != strconv.Itoa(os.Getuid()) {
			t.Fatalf("git ran as user %s inside the build namespace; want the caller %d", uid, os.Getuid())
		}
	}
}

func ownerUID(t *testing.T, info os.FileInfo) uint32 {
	t.Helper()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("no owner in %T", info.Sys())
	}
	return st.Uid
}

// The command that scripts/mkosi-userns runs makes its bind mounts in a mount
// namespace of its own, where a read-only remount refuses writes, and the host
// never sees them. Wrong implementations this separates: a command that
// shares the caller's mounts, whose bind mounts then outlive it, and one whose
// remount leaves the view writable. Like the test above, it skips where the
// host cannot enter the build namespace.
func TestMkosiUsernsMountsStayInTheCommandsNamespace(t *testing.T) {
	t.Parallel()
	userns := filepath.Join(repoRoot(t), "scripts", "mkosi-userns")
	if out, err := exec.Command(userns, "true").CombinedOutput(); err != nil {
		t.Skipf("scripts/mkosi-userns cannot enter the build namespace here: %v\n%s", err, out)
	}
	source, view := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "marker"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	script := `mount --bind "$1" "$2" && mount -o remount,bind,ro "$2" && [[ -e "$2/marker" ]] && ! touch "$2/written"`
	if out, err := exec.Command(userns, "bash", "-c", script, "bash", source, view).CombinedOutput(); err != nil {
		t.Fatalf("mount inside the build namespace: %v\n%s", err, out)
	}
	if entries, err := os.ReadDir(view); err != nil || len(entries) != 0 {
		t.Errorf("view mount point holds %v (err %v) after the command, want it unmounted on the host", entries, err)
	}
	if _, err := os.Stat(filepath.Join(source, "written")); !os.IsNotExist(err) {
		t.Errorf("a write through the read-only view reached the source: %v", err)
	}
}
