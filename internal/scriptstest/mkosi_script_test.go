package scriptstest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/katl/internal/gittest"
	"github.com/katl-dev/katl/internal/workstationtest"
)

func TestMkosiRejectsSingleIDNamespace(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	cmd := exec.Command(workstationtest.Tool(t, "bwrap"), "--unshare-user", "--dev-bind", "/", "/", "--",
		filepath.Join(repo, "scripts", "mkosi"), "build-runtime")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "KATL_MKOSI_TOOLS_TREE=")
	output, err := runInGroup(t, cmd, scriptTimeout)
	if err == nil {
		t.Fatalf("scripts/mkosi build-runtime unexpectedly passed:\n%s", output)
	}
	if !strings.Contains(string(output), "start outside the sandbox") {
		t.Fatalf("output missing sandbox-order guidance:\n%s", output)
	}
}

// fakeHostBuild lets scripts/mkosi in repo run its host path without a user
// namespace, a tools tree or a real mkosi, none of which a unit test can have
// inside the hermetic sandbox. scripts/mkosi-userns runs its command as is,
// scripts/mkosi-host becomes host, which receives the tools tree, the image
// cache and the package cache as its first three arguments, and a mkosi on PATH
// answers --version. The returned environment selects that tools tree and PATH.
func fakeHostBuild(t *testing.T, repo, bin, host string) []string {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeExecutable(t, bin, "mkosi", `echo "mkosi 26"`)
	writeFakeExecutable(t, filepath.Join(repo, "scripts"), "mkosi-userns", `exec "$@"`)
	writeFakeExecutable(t, filepath.Join(repo, "scripts"), "mkosi-host", host)
	return []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"KATL_MKOSI_TOOLS_TREE=" + filepath.Join(t.TempDir(), "tools-tree"),
	}
}

// A build leaves the directory modes of the tree mkosi produced untouched,
// whether mkosi built it or copied it from its image cache. Wrong
// implementations this separates: a post-build pass that normalises modes
// across the output.
func TestMkosiPreservesCachedTreeModes(t *testing.T) {
	t.Parallel()
	repo := scriptRepoFixture(t)
	bin := t.TempDir()
	buildDir := filepath.Join(repo, "_build", "mkosi")
	stubMkosiGoBuilds(t, bin)
	env := fakeHostBuild(t, repo, bin, `
cache="$2"
tree="$cache/runtime.cache"
if [[ ! -d "$tree" ]]; then
  mkdir -p "$tree/usr/lib64" "$tree/root"
  chmod 0555 "$tree/usr/lib64"
  chmod 0700 "$tree/root"
fi
cp -a "$tree" "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)
	env = append(gittest.Env(os.Environ(), repo), env...)
	env = append(env, "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_MKOSI_LOCK_FD=")

	for _, phase := range []string{"fresh", "cached"} {
		cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "-f", "build")
		cmd.Dir, cmd.Env = repo, env
		output, err := runInGroup(t, cmd, scriptTimeout)
		if err != nil {
			t.Fatalf("%s build: %v\n%s", phase, err, output)
		}
		root := filepath.Join(buildDir, "katl-runtime-root")
		for path, mode := range map[string]os.FileMode{"usr/lib64": 0o555, "root": 0o700} {
			info, err := os.Stat(filepath.Join(root, path))
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != mode {
				t.Errorf("%s /%s mode = %04o, want %04o", phase, path, got, mode)
			}
		}
		if err := os.Rename(root, filepath.Join(buildDir, phase)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMkosiRuntimeCacheUsesIncludedBinaryIdentity(t *testing.T) {
	t.Parallel()
	const (
		unrelated = "./internal/vmtest/testcmd/net-client"
		included  = "./cmd/katl-host-config-activate"
		guest     = "./cmd/katl-vmtest-agent"
	)
	repo := scriptRepoFixture(t)
	tmp := t.TempDir()
	buildDir := filepath.Join(tmp, "mkosi-build")
	bin := filepath.Join(tmp, "bin")
	builderCalled := filepath.Join(tmp, "builder-called")
	stubMkosiGoBuilds(t, bin, included, guest)
	env := fakeHostBuild(t, repo, bin, "touch "+shellQuote(builderCalled))
	seedRuntimeCacheOutputs(t, buildDir)
	env = append(
		os.Environ(),
		append(env,
			"KATL_MKOSI_BUILD_DIR="+buildDir,
			"KATL_BUILD_COMMIT=cache-test",
			"KATL_VERSION=0.0.0-cache-test",
			"TMPDIR="+tmp,
		)...,
	)

	build := func(t *testing.T, imageSupport string, wantHit bool, overrides ...string) {
		t.Helper()
		cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-runtime")
		cmd.Dir = repo
		cmd.Env = append(append(env, "KATL_VMTEST_IMAGE_SUPPORT="+imageSupport), overrides...)
		output, err := runInGroup(t, cmd, scriptTimeout)
		if err != nil {
			t.Fatalf("scripts/mkosi build-runtime failed: %v\n%s", err, output)
		}
		if hit := strings.Contains(string(output), "mkosi cache hit: runtime artifacts match the current repo"); hit != wantHit {
			t.Fatalf("runtime cache hit = %t, want %t:\n%s", hit, wantHit, output)
		}
		// Each step observes only its own builder invocation.
		err = os.Remove(builderCalled)
		if wantHit && !os.IsNotExist(err) || !wantHit && err != nil {
			t.Fatalf("builder call log on cache hit=%t: %v", wantHit, err)
		}
	}

	build(t, "0", false)
	t.Run("unrelated source", func(t *testing.T) {
		writeTemporaryFile(t, filepath.Join(repo, unrelated, "cache_identity_probe.go"), "package main\n\nfunc init() { println(\"unrelated change\") }\n")
		build(t, "0", true)
	})

	for _, artifact := range []string{"katl-runtime.efi", "katl-kernel-inputs.tar"} {
		t.Run("corrupt "+artifact, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(buildDir, artifact), []byte("corrupt"), 0o644); err != nil {
				t.Fatalf("corrupt runtime artifact: %v", err)
			}
			build(t, "0", false)
		})
		seedRuntimeCacheOutputs(t, buildDir)
	}

	writeTemporaryFile(t, filepath.Join(repo, included, "cache_identity_probe.go"), "package main\n\nfunc init() { println(\"included binary change\") }\n")
	t.Run("included source", func(t *testing.T) {
		build(t, "0", false)
	})

	t.Run("instrumented guest agent", func(t *testing.T) {
		build(t, "1", false)
		build(t, "1", true)
		writeTemporaryFile(t, filepath.Join(repo, guest, "cache_identity_probe.go"), "package main\n\nfunc init() { println(\"changed instrumented guest agent\") }\n")
		build(t, "1", false)
	})

	// Artifacts built by one tools tree are not evidence for another.
	t.Run("other tools tree", func(t *testing.T) {
		build(t, "1", false)
		build(t, "1", true)
		other := "KATL_MKOSI_TOOLS_TREE=" + filepath.Join(t.TempDir(), "other-tools-tree")
		build(t, "1", false, other)
		build(t, "1", true, other)
	})
}

func TestMkosiRuntimeCacheMissesWhenBinaryIdentityUnavailable(t *testing.T) {
	t.Parallel()
	repo := scriptRepoFixture(t)
	tmp := t.TempDir()
	buildDir := filepath.Join(tmp, "mkosi-build")
	bin := filepath.Join(tmp, "bin")
	builderRuns := filepath.Join(tmp, "builder-runs.txt")
	stubMkosiGoBuilds(t, bin)
	env := fakeHostBuild(t, repo, bin, `echo run >> `+shellQuote(builderRuns))
	seedRuntimeCacheOutputs(t, buildDir)
	env = append(
		os.Environ(),
		append(env,
			"KATL_MKOSI_BUILD_DIR="+buildDir,
			"KATL_BUILD_COMMIT=cache-test",
			"KATL_VERSION=0.0.0-cache-test",
			"TMPDIR="+tmp,
		)...,
	)

	build := func(overrides ...string) string {
		t.Helper()
		cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-runtime")
		cmd.Dir = repo
		cmd.Env = append(append([]string(nil), env...), overrides...)
		output, err := runInGroup(t, cmd, scriptTimeout)
		if err != nil {
			t.Fatalf("scripts/mkosi build-runtime failed: %v\n%s", err, output)
		}
		return string(output)
	}

	build()
	stamp := filepath.Join(buildDir, ".katl-stamps", "runtime.sha256")
	before := mustReadFile(t, stamp)
	if err := os.Remove(builderRuns); err != nil {
		t.Fatalf("remove initial builder log: %v", err)
	}

	if output := build("KATL_FAKE_GO_BUILD_FAIL=1"); strings.Contains(output, "mkosi cache hit: runtime") {
		t.Fatalf("binary identity failure still hit cache:\n%s", output)
	}
	if got := readLinesForScripts(t, builderRuns); len(got) == 0 {
		t.Fatalf("binary identity failure did not run the builder")
	}
	if after := mustReadFile(t, stamp); !bytes.Equal(after, before) {
		t.Fatalf("binary identity failure changed cache stamp from %q to %q", before, after)
	}
}

func TestMkosiImageCacheWithExternalExtensions(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	tmp := t.TempDir()
	fixture := scriptRepoFixture(t)
	bin := filepath.Join(tmp, "bin")
	scripts := filepath.Join(fixture, "scripts")
	buildDir := filepath.Join(fixture, "_build", "mkosi")
	if err := os.MkdirAll(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	seedRuntimeCacheOutputs(t, buildDir)
	if err := os.WriteFile(filepath.Join(fixture, "mkosi.conf"), []byte("[Distribution]\nRelease=44\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	baseRelease, err := os.ReadFile(filepath.Join(repo, "scripts", "fedora-release"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scripts, "fedora-release"), baseRelease, 0o755); err != nil {
		t.Fatal(err)
	}
	writeReleaseArtifact(t, buildDir, "katlos-install-0.0.0-dev-x86_64.squashfs")
	writeReleaseArtifact(t, buildDir, "katl-endpoint-advertiser.raw")
	writeFakeExecutable(t, scripts, "mkosi", "exit 0\n")
	writeFakeExecutable(t, scripts, "build-endpoint-advertiser-sysext", "exit 0\n")
	writeFakeExecutable(t, scripts, "build-katlos-install-image", `printf 'assembled\n' >> "$KATL_ASSEMBLY_LOG"
`)
	stubMkosiGoBuilds(t, bin)
	hostEnv := fakeHostBuild(t, fixture, bin, "exit 0\n")
	log := filepath.Join(tmp, "assembly.log")
	env := append(os.Environ(), hostEnv...)
	env = append(env,
		"KATL_REPO_ROOT="+fixture,
		"KATL_MKOSI_BUILD_DIR="+buildDir,
		"KATL_VERSION=0.0.0-dev",
		"KATL_ARCHITECTURE=x86_64",
		"KATL_ASSEMBLY_LOG="+log,
	)
	// A repeated ordinary build is cached. An external selection must always
	// reach assembly, including when only its blob contents have changed.
	for _, step := range []struct {
		selection string
		builds    int
	}{
		{
			builds: 1,
		},
		{
			builds: 1,
		},
		{
			selection: filepath.Join(tmp, "release.json"),
			builds:    2,
		},
		{
			selection: filepath.Join(tmp, "release.json"),
			builds:    3,
		},
		{
			builds: 4,
		},
		{
			builds: 4,
		},
	} {
		cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-katlos-install-image")
		cmd.Env = append(env, "KATL_EXTENSION_RELEASE="+step.selection)
		if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
			t.Fatalf("build: %v\n%s", err, output)
		}
		if got := len(readLinesForScripts(t, log)); got != step.builds {
			t.Fatalf("selection %q: assembly count = %d, want %d", step.selection, got, step.builds)
		}
	}
}

// shellQuote quotes a path for the body of a fake script.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// stubMkosiGoBuilds replaces incidental Go compilation in scripts/mkosi and
// its build hooks. Cache tests need deterministic binary bytes to hash, so
// packages whose sources they change are compiled for real. The hook's kernel
// input export needs a real builder root and is skipped, as is module
// download; every other go run,
// including scripts/mkosi kernel preparation, stays intact.
func stubMkosiGoBuilds(t *testing.T, bin string, realPackages ...string) {
	t.Helper()
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	goPath := workstationtest.Tool(t, "go")
	if err := os.Symlink(goPath, filepath.Join(bin, "real-go")); err != nil {
		t.Fatal(err)
	}
	writeFakeExecutable(t, bin, "go", `
if [[ "$1" == run && "${3:-}" == export-kernel-inputs ]]; then
  exit 0
fi
if [[ "$1" == mod && "$2" == download ]]; then
  exit 0
fi
package="${@: -1}"
if [[ "$1" != build || " `+strings.Join(realPackages, " ")+` " == *" $package "* ]]; then
  exec "${0%/*}/real-go" "$@"
fi
if [[ "${KATL_FAKE_GO_BUILD_FAIL:-0}" == 1 ]]; then
  exit 42
fi
while [[ $# -gt 1 ]]; do
  if [[ "$1" == -o ]]; then
    mkdir -p "$(dirname "$2")"
    printf '%s\n' "$package" > "$2"
    exit 0
  fi
  shift
done
echo 'mkosi fixture expected go build with -o' >&2
exit 2
`)
}

func writeFakeExecutable(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := "#!/usr/bin/env bash\nset -euo pipefail\n" + body
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	return path
}

func readLinesForScripts(t *testing.T, path string) []string {
	t.Helper()
	data := mustReadFile(t, path)
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func seedRuntimeCacheOutputs(t *testing.T, buildDir string) {
	t.Helper()
	paths := []string{
		filepath.Join(buildDir, "artifacts.json"),
		filepath.Join(buildDir, "katl-runtime-root"),
		filepath.Join(buildDir, "katl-runtime.packages.tsv"),
		filepath.Join(buildDir, "katl-runtime-root.initrd"),
		filepath.Join(buildDir, "katl-runtime-root.vmlinuz"),
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "katl-runtime-root") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatalf("MkdirAll(%s) error = %v", path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("seed"), 0o644); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", path, err)
		}
	}
	for _, name := range []string{"katl-runtime-root.squashfs", "katl-runtime.efi", "katl-kernel-inputs.tar"} {
		writeReleaseArtifact(t, buildDir, name)
	}
	seedKernelMetadata(t, buildDir, scriptKernelSet("standard"))
}

func scriptRepoFixture(t *testing.T) string {
	t.Helper()
	repo, fixture := repoRoot(t), t.TempDir()
	copyScriptRepo(t, repo, fixture)
	runGit(t, fixture, "init", "--quiet")
	useBuiltDevStorage(t, fixture)
	seedKernelLocks(t, fixture)
	if err := os.MkdirAll(filepath.Join(fixture, "mkosi.conf.d"), 0755); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// useBuiltDevStorage makes the copy of scripts/katl-devstorage in dir run a
// prebuilt binary: the PATH of a build under test holds a stub go that would
// otherwise stand in for the one that builds the owner.
func useBuiltDevStorage(t *testing.T, dir string) {
	t.Helper()
	binary := buildCommand(t, t.TempDir(), "katl-devstorage")
	writeFakeExecutable(t, filepath.Join(dir, "scripts"), "katl-devstorage", `exec `+shellQuote(binary)+` "$@"`+"\n")
}

func copyScriptRepo(t *testing.T, repo, fixture string) {
	t.Helper()
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", `tar -C "$1" --exclude=./.git --exclude=./.jj --exclude=./.beads --exclude=./.claude/worktrees --exclude=./_build --exclude=./build -cf - . | tar -C "$2" -xf -`, "bash", repo, fixture)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("copy script test repository: %v\n%s", err, output)
	}
}

func writeTemporaryFile(t *testing.T, path string, content string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("temporary test file already exists: %s", path)
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat temporary test file %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", path, err)
	}
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove temporary test file %s: %v", path, err)
		}
	})
}

func TestMkosiFlavourInvalidatesArtifacts(t *testing.T) {
	t.Parallel()
	repo, tmp := scriptRepoFixture(t), t.TempDir()
	buildDir, bin := filepath.Join(tmp, "build"), filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	calls := filepath.Join(tmp, "calls")
	env := fakeHostBuild(t, repo, bin, `printf '%s %s\n' "$KATL_FLAVOUR" "$2" >> `+shellQuote(calls))
	seedRuntimeCacheOutputs(t, buildDir)
	env = append(os.Environ(), append(env, "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_BUILD_COMMIT=flavour-test", "KATL_VERSION=2026.9.0-dev.1")...)
	for _, step := range []struct {
		flavour string
		builds  int
	}{{"standard", 1}, {"standard", 1}, {"lts", 2}, {"lts", 2}, {"standard", 3}} {
		seedKernelMetadata(t, buildDir, scriptKernelSet(step.flavour))
		cmd := exec.Command(filepath.Join(repo, "scripts/mkosi"), "build-runtime")
		cmd.Dir, cmd.Env = repo, append(append([]string(nil), env...), "KATL_FLAVOUR="+step.flavour)
		if out, err := runInGroup(t, cmd, scriptTimeout); err != nil {
			t.Fatalf("%s: %v\n%s", step.flavour, err, out)
		}
		if got := len(readLinesForScripts(t, calls)); got != step.builds {
			t.Fatalf("%s: builder runs=%d, want %d", step.flavour, got, step.builds)
		}
	}
	writeTemporaryFile(t, filepath.Join(repo, "mkosi.conf.d", "cache-probe.conf"), "[Build]\nEnvironment=CACHE_PROBE=changed\n")
	cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-runtime")
	cmd.Dir, cmd.Env = repo, append(append([]string(nil), env...), "KATL_FLAVOUR=standard")
	if out, err := runInGroup(t, cmd, scriptTimeout); err != nil {
		t.Fatalf("changed mkosi input: %v\n%s", err, out)
	}
	runs := readLinesForScripts(t, calls)
	if len(runs) != 4 {
		t.Fatalf("workspace configuration change did not rebuild: calls=%d", len(runs))
	}
	// Each flavour builds in its own image cache, so one never reuses the other's packages.
	caches := filepath.Join(repo, ".git", "katl-dev", "mkosi")
	want := []string{
		"standard " + filepath.Join(caches, "image-cache"),
		"lts " + filepath.Join(caches, "image-cache-lts"),
		"standard " + filepath.Join(caches, "image-cache"),
		"standard " + filepath.Join(caches, "image-cache"),
	}
	if strings.Join(runs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("builder runs (flavour, cache) = %q, want %q", runs, want)
	}
}

// Linked worktrees share the main checkout's mkosi image cache, which mkosi
// replaces in place without locking. The fake builder rewrites that shared
// cache slowly, as mkosi does, and copies it back as the image root.
func TestMkosiWorktreeBuildsShareCacheSafely(t *testing.T) {
	t.Parallel()
	root, tmp := t.TempDir(), t.TempDir()
	checkout := filepath.Join(root, "main")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, checkout, "init", "--quiet")
	runGit(t, checkout, "commit", "--quiet", "--allow-empty", "-m", "fixture")
	worktrees := []string{filepath.Join(root, "first"), filepath.Join(root, "second")}
	for _, worktree := range worktrees {
		runGit(t, checkout, "worktree", "add", "--quiet", "--detach", worktree)
		copyScriptRepo(t, repoRoot(t), worktree)
		useBuiltDevStorage(t, worktree)
		seedKernelLocks(t, worktree)
	}

	bin := filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	packageSets := [][]string{{}, {}}
	for i := 1; i <= 10; i++ {
		packageSets[0] = append(packageSets[0], fmt.Sprintf("alpha-%d", i))
		packageSets[1] = append(packageSets[1], fmt.Sprintf("beta-%d", i))
	}

	errs := make([]error, len(worktrees))
	outputs := make([][]byte, len(worktrees))
	var builds sync.WaitGroup
	for i, worktree := range worktrees {
		// Each worktree's builder installs its own package set. The builder
		// runs in a cleared environment, so the set is part of its script.
		hostEnv := fakeHostBuild(t, worktree, bin, `cache="$2"
tree="$cache/fake.cache"
rm -rf "$tree"
mkdir -p "$tree"
for package in `+strings.Join(packageSets[i], " ")+`; do
  printf '%s\n' "$package" >"$tree/$package"
  sleep 0.2
done
rm -rf "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
cp -a "$tree" "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)
		env := gittest.Env(os.Environ(), worktree)
		env = append(env, hostEnv...)
		env = append(env, "KATL_MKOSI_BUILD_DIR=", "KATL_MKOSI_LOCK_FD=", "TMPDIR="+tmp)
		cmd := exec.Command(filepath.Join(worktree, "scripts", "mkosi"), "runtime")
		cmd.Dir, cmd.Env = worktree, env
		builds.Add(1)
		go func() {
			defer builds.Done()
			outputs[i], errs[i] = runInGroup(t, cmd, scriptTimeout)
		}()
	}
	builds.Wait()

	for i, worktree := range worktrees {
		if errs[i] != nil {
			t.Fatalf("scripts/mkosi runtime in %s failed: %v\n%s", worktree, errs[i], outputs[i])
		}
		entries, err := os.ReadDir(filepath.Join(worktree, "_build", "mkosi", "katl-runtime-root"))
		if err != nil {
			t.Fatalf("read %s image root: %v", worktree, err)
		}
		var got []string
		for _, entry := range entries {
			got = append(got, entry.Name())
		}
		want := append([]string(nil), packageSets[i]...)
		sort.Strings(want)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatalf("%s image root holds %v, want its own package set %v", worktree, got, want)
		}
	}
}

// sharedCheckout returns linked worktrees of one repository, each ready to run
// scripts/mkosi with a fake builder.
func sharedCheckout(t *testing.T, count int) []string {
	t.Helper()
	root := t.TempDir()
	checkout := filepath.Join(root, "main")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, checkout, "init", "--quiet")
	runGit(t, checkout, "commit", "--quiet", "--allow-empty", "-m", "fixture")
	var worktrees []string
	for i := 0; i < count; i++ {
		worktree := filepath.Join(root, fmt.Sprintf("worktree-%d", i))
		runGit(t, checkout, "worktree", "add", "--quiet", "--detach", worktree)
		copyScriptRepo(t, repoRoot(t), worktree)
		useBuiltDevStorage(t, worktree)
		seedKernelLocks(t, worktree)
		worktrees = append(worktrees, worktree)
	}
	return worktrees
}

// runBuilds runs scripts/mkosi runtime in each worktree at once, with the same
// fake builder, and fails on any build that fails.
func runBuilds(t *testing.T, worktrees []string, host string) {
	t.Helper()
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	errs := make([]error, len(worktrees))
	outputs := make([][]byte, len(worktrees))
	var builds sync.WaitGroup
	for i, worktree := range worktrees {
		env := append(gittest.Env(os.Environ(), worktree), fakeHostBuild(t, worktree, bin, strings.ReplaceAll(host, "@BUILD@", fmt.Sprint(i)))...)
		env = append(env, "KATL_MKOSI_BUILD_DIR=", "KATL_MKOSI_LOCK_FD=", "TMPDIR="+tmp)
		cmd := exec.Command(filepath.Join(worktree, "scripts", "mkosi"), "runtime")
		cmd.Dir, cmd.Env = worktree, env
		builds.Add(1)
		go func() {
			defer builds.Done()
			outputs[i], errs[i] = runInGroup(t, cmd, scriptTimeout)
		}()
	}
	builds.Wait()
	for i, worktree := range worktrees {
		if errs[i] != nil {
			t.Fatalf("scripts/mkosi runtime in %s failed: %v\n%s", worktree, errs[i], outputs[i])
		}
	}
}

// Builds in two worktrees run at once where each has its own copy of the
// caches, and one after the other where they share one directory, which mkosi
// replaces in place without locking. Each build waits up to a minute for the
// other to start when it can run beside it, and fails if the other is running
// when it cannot. Wrong implementations this separates: one lock around the
// whole build, which fails the first case and is why several cold gates timed
// out, and no lock around a shared cache, which fails the second.
func TestMkosiBuildsInDifferentWorktreesRunAtOnceOnlyWithPrivateCaches(t *testing.T) {
	t.Parallel()
	worktrees := sharedCheckout(t, 2)
	signals := t.TempDir()

	runBuilds(t, worktrees, `touch `+shellQuote(signals)+`/started-@BUILD@
case "$2" in
*/checkouts/*)
    for _ in $(seq 600); do
        [[ -e `+shellQuote(signals)+`/started-0 && -e `+shellQuote(signals)+`/started-1 ]] && break
        sleep 0.1
    done
    [[ -e `+shellQuote(signals)+`/started-0 && -e `+shellQuote(signals)+`/started-1 ]] || { echo "the other build did not start while this one ran, but each has its own caches" >&2; exit 1; }
    ;;
*)
    touch `+shellQuote(signals)+`/running-@BUILD@
    sleep 1
    for other in 0 1; do
        [[ "$other" == @BUILD@ || ! -e `+shellQuote(signals)+`/running-$other ]] || { echo "build $other ran in the shared cache at the same time" >&2; exit 1; }
    done
    rm -f `+shellQuote(signals)+`/running-@BUILD@
    ;;
esac
mkdir -p "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)
}

// A build that changes the image cache publishes the change, and a build in
// another worktree starts from it. A wrong implementation that checks caches
// out without checking them in, or that checks each worktree's out from its
// own state, leaves the second build without the tree.
func TestMkosiBuildPublishesItsCacheForOtherWorktrees(t *testing.T) {
	t.Parallel()
	worktrees := sharedCheckout(t, 2)
	seen := filepath.Join(t.TempDir(), "seen")

	runBuilds(t, worktrees[:1], `mkdir -p "$2/published.cache"
echo built > "$2/published.cache/data"
mkdir -p "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)
	runBuilds(t, worktrees[1:], `cp "$2/published.cache/data" `+shellQuote(seen)+`
mkdir -p "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)

	if got := strings.TrimSpace(string(mustReadFile(t, seen))); got != "built" {
		t.Fatalf("the second worktree's build saw %q in the published tree, want built", got)
	}
}

// Every worktree of a checkout builds against caches checked out of one storage
// root, whether the output directory is the default or one a gate names, and
// KATL_DEV_CACHE moves the root. A checkout is a private copy where seeding is
// cheap and the shared directory otherwise. Wrong implementations this
// separates: a root per worktree, and caches that follow KATL_MKOSI_BUILD_DIR.
func TestMkosiCachesLiveInTheSharedStorageRoot(t *testing.T) {
	t.Parallel()
	root, tmp := t.TempDir(), t.TempDir()
	checkout := filepath.Join(root, "main")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, checkout, "init", "--quiet")
	runGit(t, checkout, "commit", "--quiet", "--allow-empty", "-m", "fixture")
	bin := filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	calls := filepath.Join(tmp, "calls")

	build := func(worktree, outputs, devCache string) string {
		t.Helper()
		hostEnv := fakeHostBuild(t, worktree, bin, `printf '%s %s\n' "$2" "$3" > `+shellQuote(calls)+"\nrm -rf \"$KATL_MKOSI_BUILD_DIR/katl-runtime-root\"\nmkdir \"$KATL_MKOSI_BUILD_DIR/katl-runtime-root\"\n")
		env := append(gittest.Env(os.Environ(), worktree), hostEnv...)
		env = append(env, "KATL_MKOSI_BUILD_DIR="+outputs, "KATL_DEV_CACHE="+devCache, "KATL_MKOSI_LOCK_FD=", "TMPDIR="+tmp)
		cmd := exec.Command(filepath.Join(worktree, "scripts", "mkosi"), "runtime")
		cmd.Dir, cmd.Env = worktree, env
		if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
			t.Fatalf("scripts/mkosi runtime in %s: %v\n%s", worktree, err, output)
		}
		return strings.TrimSpace(string(mustReadFile(t, calls)))
	}
	worktrees := []string{filepath.Join(root, "first"), filepath.Join(root, "second")}
	for _, worktree := range worktrees {
		runGit(t, checkout, "worktree", "add", "--quiet", "--detach", worktree)
		copyScriptRepo(t, repoRoot(t), worktree)
		useBuiltDevStorage(t, worktree)
		seedKernelLocks(t, worktree)
	}

	// The shared directories, or a checkout directory in the same storage
	// root, hold the caches.
	inRoot := func(got, storage string) bool {
		image, packages, _ := strings.Cut(got, " ")
		for _, cache := range []struct{ path, name string }{{image, "image-cache"}, {packages, "package-cache"}} {
			shared := filepath.Join(storage, "mkosi", cache.name)
			checkedOut, _ := filepath.Match(filepath.Join(storage, "mkosi", "checkouts", "*", cache.name), cache.path)
			if cache.path != shared && !checkedOut {
				return false
			}
		}
		return true
	}
	shared := filepath.Join(checkout, ".git", "katl-dev")
	for _, worktree := range worktrees {
		for _, outputs := range []string{"", filepath.Join(worktree, "_build", "gate", "standard", "mkosi")} {
			if got := build(worktree, outputs, ""); !inRoot(got, shared) {
				t.Errorf("caches of %s with outputs %q = %q, want them in %s", worktree, outputs, got, shared)
			}
		}
	}

	moved := filepath.Join(root, "moved")
	if got := build(worktrees[0], "", moved); !inRoot(got, moved) {
		t.Errorf("caches with KATL_DEV_CACHE = %q, want them in %s", got, moved)
	}
}

func TestMkosiBuildRequiresEveryArtifact(t *testing.T) {
	t.Parallel()
	repo := scriptRepoFixture(t)
	for _, missing := range []string{"katl-runtime-root.vmlinuz", "katl-runtime-root"} {
		t.Run(missing, func(t *testing.T) {
			tmp := t.TempDir()
			buildDir, bin := filepath.Join(tmp, "build"), filepath.Join(tmp, "bin")
			stubMkosiGoBuilds(t, bin)
			// The builder reports success without restoring the artifact.
			env := fakeHostBuild(t, repo, bin, "exit 0\n")
			seedRuntimeCacheOutputs(t, buildDir)
			if err := os.RemoveAll(filepath.Join(buildDir, missing)); err != nil {
				t.Fatal(err)
			}
			env = append(os.Environ(), append(env, "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_MKOSI_LOCK_FD=", "KATL_BUILD_COMMIT=artifact-test", "KATL_VERSION=0.0.0-artifact-test", "TMPDIR="+tmp)...)

			for attempt := 1; attempt <= 2; attempt++ {
				cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-runtime")
				cmd.Dir, cmd.Env = repo, env
				output, err := runInGroup(t, cmd, scriptTimeout)
				if err == nil {
					t.Fatalf("attempt %d: build-runtime passed without %s:\n%s", attempt, missing, output)
				}
				if want := "build finished without expected artifact: " + filepath.Join(buildDir, missing); !strings.Contains(string(output), want) {
					t.Fatalf("attempt %d: error does not name the missing artifact %q:\n%s", attempt, want, output)
				}
			}
		})
	}
}

// The install image build runs the runtime and sysext builds through nested
// scripts/mkosi invocations, which must reuse the lock their parent holds.
func TestMkosiNestedBuildsReuseLock(t *testing.T) {
	t.Parallel()
	repo, tmp := scriptRepoFixture(t), t.TempDir()
	buildDir, bin := filepath.Join(tmp, "build"), filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	env := fakeHostBuild(t, repo, bin, "exit 0\n")
	writeFakeExecutable(t, filepath.Join(repo, "scripts"), "build-endpoint-advertiser-sysext", `exec "$(dirname "$0")/mkosi" --profile endpoint-advertiser-sysext -f build
`)
	writeFakeExecutable(t, filepath.Join(repo, "scripts"), "build-katlos-install-image", "exit 0\n")
	seedRuntimeCacheOutputs(t, buildDir)
	writeReleaseArtifact(t, buildDir, "katlos-install-0.0.0-dev-x86_64.squashfs")
	writeReleaseArtifact(t, buildDir, "katl-endpoint-advertiser.raw")
	env = append(os.Environ(), append(env, "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_MKOSI_LOCK_FD=", "KATL_VERSION=0.0.0-dev", "KATL_ARCHITECTURE=x86_64", "TMPDIR="+tmp)...)

	cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "build-katlos-install-image")
	cmd.Dir, cmd.Env = repo, env
	output, err := runInGroup(t, cmd, 2*time.Minute)
	if errors.Is(err, errScriptTimeout) {
		t.Fatalf("nested scripts/mkosi waited on its parent's lock:\n%s", output)
	}
	if err != nil {
		t.Fatalf("build-katlos-install-image failed: %v\n%s", err, output)
	}
	if strings.Contains(string(output), "waiting for") {
		t.Fatalf("nested scripts/mkosi waited for the lock:\n%s", output)
	}
}

// with-lock lets a caller read outputs across several builds, so the lock must
// stay held while the command runs, nested invocations must not wait on it,
// and it must be free once the command exits.
func TestMkosiWithLockHoldsTheLockForTheCommand(t *testing.T) {
	t.Parallel()
	repo, tmp := scriptRepoFixture(t), t.TempDir()
	buildDir := filepath.Join(tmp, "build")
	lock := filepath.Join(buildDir, "lock")
	env := append(os.Environ(), "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_MKOSI_LOCK_FD=", "TMPDIR="+tmp)
	probe := `
set -euo pipefail
if flock --nonblock "$1" true 2>/dev/null; then echo "lock is free inside with-lock"; exit 1; fi
"$2" with-lock true
`
	cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "with-lock", "bash", "-c", probe, "bash", lock, filepath.Join(repo, "scripts", "mkosi"))
	cmd.Dir, cmd.Env = repo, env
	output, err := runInGroup(t, cmd, time.Minute)
	if err != nil {
		t.Fatalf("with-lock command failed: %v\n%s", err, output)
	}
	if strings.Contains(string(output), "waiting for") {
		t.Fatalf("a nested with-lock waited on its parent's lock:\n%s", output)
	}

	free := exec.Command("flock", "--nonblock", lock, "true")
	if output, err := free.CombinedOutput(); err != nil {
		t.Fatalf("lock still held after the command exited: %v\n%s", err, output)
	}
}

func TestMkosiWithLockRequiresACommand(t *testing.T) {
	t.Parallel()
	repo := scriptRepoFixture(t)
	cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "with-lock")
	cmd.Dir, cmd.Env = repo, append(os.Environ(), "KATL_MKOSI_BUILD_DIR="+filepath.Join(t.TempDir(), "build"), "KATL_MKOSI_LOCK_FD=")
	output, err := runInGroup(t, cmd, time.Minute)
	if err == nil || !strings.Contains(string(output), "requires a command") {
		t.Fatalf("with-lock without a command: err = %v\n%s", err, output)
	}
}

// Image builds run on the host. A stale KATL_CONTAINER_RUNTIME or
// KATL_MKOSI_IMAGE in the caller's environment, from before the container path
// was removed, must not bring a container runtime back.
func TestMkosiStartsNoContainerRuntime(t *testing.T) {
	t.Parallel()
	repo, tmp := scriptRepoFixture(t), t.TempDir()
	buildDir, bin := filepath.Join(tmp, "build"), filepath.Join(tmp, "bin")
	stubMkosiGoBuilds(t, bin)
	env := fakeHostBuild(t, repo, bin, "exit 0\n")
	runtimeCalls := filepath.Join(tmp, "runtime-calls")
	for _, name := range []string{"podman", "docker"} {
		writeFakeExecutable(t, bin, name, `echo "$0 $*" >> `+shellQuote(runtimeCalls)+"\nexit 1\n")
	}
	seedRuntimeCacheOutputs(t, buildDir)
	env = append(os.Environ(), append(env, "KATL_MKOSI_BUILD_DIR="+buildDir, "KATL_MKOSI_LOCK_FD=",
		"KATL_CONTAINER_RUNTIME=podman", "KATL_MKOSI_IMAGE=localhost/katl-mkosi-builder:stale", "TMPDIR="+tmp)...)

	for _, args := range [][]string{{"build-runtime"}, {"--profile", "installer-image", "-f", "build"}} {
		cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), args...)
		cmd.Dir, cmd.Env = repo, env
		if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
			t.Fatalf("scripts/mkosi %v: %v\n%s", args, err, output)
		}
	}
	if _, err := os.Stat(runtimeCalls); !os.IsNotExist(err) {
		t.Fatalf("scripts/mkosi started a container runtime:\n%s", mustReadFile(t, runtimeCalls))
	}
}

func TestMkosiBuilderVersion(t *testing.T) {
	t.Parallel()
	repo, bin := repoRoot(t), t.TempDir()
	for _, tc := range []struct {
		name, mkosi string
		args        []string
		want        string
		fail        bool
	}{
		{name: "version", mkosi: `echo "mkosi 26.1"`, want: "26.1\n"},
		{name: "empty version", mkosi: `echo "mkosi "`, fail: true},
		{name: "arguments", mkosi: `echo "mkosi 26"`, args: []string{"extra"}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeExecutable(t, bin, "mkosi", tc.mkosi)
			cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), append([]string{"builder-version"}, tc.args...)...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			output, err := cmd.Output()
			if (err != nil) != tc.fail || string(output) != tc.want {
				t.Fatalf("builder-version %v = %q, %v; want %q, failure=%t", tc.args, output, err, tc.want, tc.fail)
			}
		})
	}
}

const scriptTimeout = 10 * time.Minute

var errScriptTimeout = errors.New("script timed out")

// runInGroup runs cmd in its own process group and returns its combined
// output. The whole group is killed on timeout and when the test ends, so no
// descendant of cmd, such as a flock waiter, outlives the test.
func runInGroup(t *testing.T, cmd *exec.Cmd, timeout time.Duration) ([]byte, error) {
	t.Helper()
	return runInGroupContext(t, t.Context(), cmd, timeout, io.Discard)
}

func runInGroupContext(t *testing.T, ctx context.Context, cmd *exec.Cmd, timeout time.Duration, output io.Writer) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	combined := io.MultiWriter(&out, output)
	cmd.Stdout, cmd.Stderr = combined, combined
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pgid := cmd.Process.Pid
	killGroup := func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }
	t.Cleanup(killGroup)

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return out.Bytes(), err
	case <-ctx.Done():
		killGroup()
		<-done
		return out.Bytes(), errScriptTimeout
	}
}

// A build's workspace is the directory beside its outputs, whatever the
// output directory is, so mkosi moves each output into place by rename, and
// builds with different output directories never share one. mkosi 26 refuses
// a workspace inside any build source, which the fake mkosi enforces, so the
// workspace is acceptable only when mkosi-host passes views of the repository
// and the output directory whose mount points lie outside both trees. The
// repository view is read-only, and its mount points exist before that, and
// mkosi stays in the real directory. Wrong implementations this separates: a
// fixed workspace such as ${TMPDIR}/katl-mkosi-workspace, build sources that
// name the repository or output directory directly, mount points inside the
// tree they show, a writable repository view, and --directory on the view.
func TestMkosiHostWorkspaceIsBesideTheOutputs(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	bin, record, mounts := filepath.Join(tmp, "bin"), filepath.Join(tmp, "record"), filepath.Join(tmp, "mounts")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// A read-only remount of the repository view fails where mkosi could not
	// create the mount points it needs under it.
	writeFakeExecutable(t, bin, "mount", `
printf '%s\n' "$*" >> `+shellQuote(mounts)+`
if [[ "$*" == *remount* ]]; then
    for point in _build/go-cache _build/go-mod _build/mkosi-host-output; do
        [[ -d "$point" ]] || { echo "mount point $point does not exist in $PWD" >&2; exit 1; }
    done
fi`)
	writeFakeExecutable(t, bin, "mkosi", `
workspace="" sources=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --workspace-directory) workspace="$2"; shift ;;
        --build-sources) sources="$2"; shift ;;
        --directory) echo "mkosi must run in the real directory, not $2" >&2; exit 1 ;;
    esac
    shift
done
IFS=, read -ra trees <<<"$sources"
for tree in "${trees[@]%%:*}"; do
    if [[ "$workspace/" == "$tree/"* ]]; then
        echo "The workspace directory ($workspace) cannot be a subdirectory of any source directory ($tree)" >&2
        exit 1
    fi
done
printf '%s %s\n' "$workspace" "${trees[0]}" >> `+shellQuote(record))

	var workspaces []string
	for _, worktree := range []string{t.TempDir(), t.TempDir()} {
		for _, buildDir := range []string{
			filepath.Join(worktree, "_build", "mkosi"),
			filepath.Join(worktree, "_build", "gate", "standard", "mkosi"),
			filepath.Join(worktree, "_build", "gate", "lts", "mkosi"),
		} {
			if err := os.RemoveAll(mounts); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(filepath.Join(repoRoot(t), "scripts", "mkosi-host"), filepath.Join(tmp, "tools"), filepath.Join(tmp, "image-cache"), filepath.Join(tmp, "package-cache"), "build")
			cmd.Dir = worktree
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"KATL_MKOSI_BUILD_DIR="+buildDir, "GOCACHE="+filepath.Join(tmp, "go-cache"), "GOMODCACHE="+filepath.Join(tmp, "go-mod"),
				"KATL_BUILD_RUNTIME_RPMS=0", "KATL_INSTALLER_PACKAGE_SET=", "KATL_EMIT_RUNTIME_ARTIFACT=0", "KATL_RUNTIME_RPMS_ONLY=0")
			if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
				t.Fatalf("mkosi-host with outputs %s: %v\n%s", buildDir, err, output)
			}

			workspace := filepath.Join(buildDir, "workspace")
			workspaces = append(workspaces, workspace)
			lines := readLinesForScripts(t, record)
			fields := strings.Fields(lines[len(lines)-1])
			repoView := fields[1]
			if fields[0] != workspace {
				t.Errorf("workspace for outputs %s = %s, want %s", buildDir, fields[0], workspace)
			}
			view := filepath.Dir(repoView)
			for _, tree := range []string{worktree, buildDir} {
				if view == tree || strings.HasPrefix(view+"/", tree+"/") {
					t.Errorf("mount points %s lie inside %s, which a view of it would contain", view, tree)
				}
			}
			want := []string{
				"--bind " + worktree + " " + repoView,
				"-o remount,bind,ro " + repoView,
				"--bind " + buildDir + " " + view + "/output",
			}
			if got := readLinesForScripts(t, mounts); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("mounts for outputs %s = %q, want %q", buildDir, got, want)
			}
		}
	}

	seen := map[string]bool{}
	for _, workspace := range workspaces {
		if seen[workspace] {
			t.Errorf("workspace %s is shared by two builds", workspace)
		}
		seen[workspace] = true
	}
}

// KATL_OFFLINE=1 builds from a prepared root: no module download, no proxy for
// any Go command of the build, and mkosi told not to refresh repository
// metadata. Wrong implementations this separates: an offline switch that still
// downloads modules or leaves mkosi free to refresh, and one that also changes
// an online build.
func TestMkosiOfflineBuildsWithoutDownloadingAnything(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		offline string
		want    bool
	}{{"online", "0", false}, {"offline", "1", true}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := scriptRepoFixture(t)
			bin, wrap := t.TempDir(), t.TempDir()
			stubMkosiGoBuilds(t, bin)
			goLog, hostLog := filepath.Join(t.TempDir(), "go"), filepath.Join(t.TempDir(), "host")
			writeFakeExecutable(t, wrap, "go", `
if [[ "$1" == mod && "$2" == download ]]; then
  echo "download proxy=${GOPROXY:-unset}" >> `+shellQuote(goLog)+`
  exit 0
fi
exec `+shellQuote(filepath.Join(bin, "go"))+` "$@"
`)
			env := fakeHostBuild(t, repo, bin, `
printf 'proxy=%s args=%s\n' "${GOPROXY:-unset}" "$*" >> `+shellQuote(hostLog)+`
mkdir -p "$KATL_MKOSI_BUILD_DIR/katl-runtime-root"
`)
			env = append(gittest.Env(os.Environ(), repo), env...)
			env = append(env, "PATH="+wrap+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"KATL_MKOSI_BUILD_DIR="+filepath.Join(repo, "_build", "mkosi"), "KATL_MKOSI_LOCK_FD=", "KATL_OFFLINE="+tc.offline)
			cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "-f", "build")
			cmd.Dir, cmd.Env = repo, env
			if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
				t.Fatalf("build: %v\n%s", err, output)
			}

			downloaded := fileExists(goLog)
			host := string(mustReadFile(t, hostLog))
			if downloaded == tc.want {
				t.Errorf("modules downloaded = %v, want %v", downloaded, !tc.want)
			}
			if got := strings.Contains(host, "--cache-only=metadata"); got != tc.want {
				t.Errorf("mkosi told cache-only = %v, want %v:\n%s", got, tc.want, host)
			}
			if got := strings.Contains(host, "proxy=off"); got != tc.want {
				t.Errorf("GOPROXY=off in the build environment = %v, want %v:\n%s", got, tc.want, host)
			}
		})
	}
}

// The runtime RPM build selects its Go toolchain inside mkosi box, which may be
// unable to reach the module proxy, so the host downloads the pinned one first.
// Wrong implementations this separates: a hard-coded version, a download after
// the box has run, and one that ignores KATL_OFFLINE.
func TestMkosiDownloadsTheContainerdToolchainBeforeTheBuild(t *testing.T) {
	t.Parallel()
	const toolchain = "mod download golang.org/toolchain@v0.0.1-go1.99.1.linux-amd64"
	cases := []struct {
		name, command, offline string
		want                   []string
	}{
		{"runtime", "build-runtime-rpms", "0", []string{"mod download", toolchain, "build"}},
		{"offline", "build-runtime-rpms", "1", []string{"build"}},
		{"installer", "-f", "0", []string{"mod download", "build"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := scriptRepoFixture(t)
			writeArtifact(t, filepath.Join(repo, "packages", "containerd"), "source.json", `{"goVersion":"1.99.1"}`)
			bin, wrap := t.TempDir(), t.TempDir()
			stubMkosiGoBuilds(t, bin)
			log := filepath.Join(t.TempDir(), "steps")
			writeFakeExecutable(t, wrap, "go", `
if [[ "$1" == mod && "$2" == download ]]; then
  echo "$*" >> `+shellQuote(log)+`
  exit 0
fi
exec `+shellQuote(filepath.Join(bin, "go"))+` "$@"
`)
			env := fakeHostBuild(t, repo, bin, `echo build >> `+shellQuote(log))
			env = append(gittest.Env(os.Environ(), repo), env...)
			env = append(env, "PATH="+wrap+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"KATL_MKOSI_BUILD_DIR="+filepath.Join(repo, "_build", "mkosi"), "KATL_MKOSI_LOCK_FD=", "KATL_OFFLINE="+tc.offline)
			args := []string{tc.command}
			if tc.command == "-f" {
				args = append(args, "build")
			}
			cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), args...)
			cmd.Dir, cmd.Env = repo, env
			if output, err := runInGroup(t, cmd, scriptTimeout); err != nil {
				t.Fatalf("build: %v\n%s", err, output)
			}

			if got := readLinesForScripts(t, log); strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("steps = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMkosiRejectsAnUnknownOfflineValue(t *testing.T) {
	t.Parallel()
	repo := scriptRepoFixture(t)
	cmd := exec.Command(filepath.Join(repo, "scripts", "mkosi"), "-f", "build")
	cmd.Dir, cmd.Env = repo, append(gittest.Env(os.Environ(), repo), "KATL_OFFLINE=yes")
	output, err := runInGroup(t, cmd, scriptTimeout)
	if err == nil || !strings.Contains(string(output), "KATL_OFFLINE must be 0 or 1") {
		t.Fatalf("KATL_OFFLINE=yes: err = %v, output:\n%s", err, output)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
