package devstorage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// environmentTree writes the inputs of a worktree and returns its directory.
func environmentTree(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"flake.lock":                            "nix0",
		"mkosi-builder.lock":                    "builder0",
		"go.mod":                                "module katl",
		"packages/crun/spec":                    "crun0",
		"kernels/fedora-45/x86_64/lts.json":     "kernel0",
		"mkosi.profiles/runtime/mkosi.conf":     "[Content]\nPackages=a",
		"mkosi.profiles/runtime/mkosi.postinst": "#!/bin/sh",
		"README.md":                             "docs",
	} {
		write(t, filepath.Join(dir, name), []byte(content), 0o644)
	}
	return dir
}

func environmentKey(t *testing.T, dir string) string {
	t.Helper()
	key, err := EnvironmentKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// The key says whether a root's contents fit a work item, so it must follow
// every input that decides them and nothing else: a key that ignored one
// would seed a build with the wrong packages, and one that followed the
// worktree's location or unrelated files would never match.
func TestEnvironmentKeyFollowsTheInputsAndNothingElse(t *testing.T) {
	base := environmentKey(t, environmentTree(t))

	if got := environmentKey(t, environmentTree(t)); got != base {
		t.Errorf("an identical worktree elsewhere has key %s, want %s", got, base)
	}
	for name, content := range map[string]string{
		"flake.lock":                        "nix1",
		"mkosi-builder.lock":                "builder1",
		"go.mod":                            "module other",
		"packages/crun/spec":                "crun1",
		"packages/new/spec":                 "new",
		"kernels/fedora-45/x86_64/lts.json": "kernel1",
		"mkosi.profiles/runtime/mkosi.conf": "[Content]\nPackages=a b",
	} {
		dir := environmentTree(t)
		write(t, filepath.Join(dir, name), []byte(content), 0o644)
		if got := environmentKey(t, dir); got == base {
			t.Errorf("changing %s kept the key", name)
		}
	}
	for _, name := range []string{"README.md", "mkosi.profiles/runtime/mkosi.postinst", "internal/x/x.go"} {
		dir := environmentTree(t)
		write(t, filepath.Join(dir, name), []byte("unrelated change"), 0o644)
		if got := environmentKey(t, dir); got != base {
			t.Errorf("changing %s changed the key", name)
		}
	}
}

func TestFitsRequiresTheRecordedEnvironment(t *testing.T) {
	worktree := environmentTree(t)
	root := t.TempDir()

	fit, err := Fits(root, worktree)
	if err != nil || fit.Matches || !strings.Contains(fit.Reason, "prepare") {
		t.Fatalf("an unprepared root: fit = %+v, err = %v; want no match that says to prepare", fit, err)
	}

	if err := RecordEnvironment(root, environmentKey(t, worktree)); err != nil {
		t.Fatal(err)
	}
	if fit, err := Fits(root, worktree); err != nil || !fit.Matches {
		t.Fatalf("a root prepared for the worktree: fit = %+v, err = %v", fit, err)
	}

	write(t, filepath.Join(worktree, "mkosi-builder.lock"), []byte("builder1"), 0o644)
	fit, err = Fits(root, worktree)
	if err != nil || fit.Matches {
		t.Fatalf("a root prepared for other inputs: fit = %+v, err = %v", fit, err)
	}
}

// A seeded root can make a build faster and cannot change its result only if a
// root prepared for other inputs seeds nothing: an unfit root's packages would
// otherwise become the work item's.
func TestSeedRootForUsesOnlyARootThatFitsTheWorktree(t *testing.T) {
	worktree := environmentTree(t)
	src := newCaches(t, map[string]string{"a.cache": "a0"}, nil)
	if err := RecordEnvironment(src, environmentKey(t, worktree)); err != nil {
		t.Fatal(err)
	}

	fitting := filepath.Join(t.TempDir(), "root")
	if err := private.SeedRootFor(src, fitting, worktree, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(fitting, "mkosi/image-cache/a.cache/data")); string(got) != "a0" {
		t.Errorf("a fitting root seeded %q, want its caches", got)
	}
	if fit, err := Fits(fitting, worktree); err != nil || !fit.Matches {
		t.Errorf("the seeded root does not record the environment it was seeded with: %+v, %v", fit, err)
	}

	write(t, filepath.Join(worktree, "flake.lock"), []byte("nix1"), 0o644)
	other := filepath.Join(t.TempDir(), "root")
	var log bytes.Buffer
	if err := private.SeedRootFor(src, other, worktree, &log); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(other)
	if err != nil || len(entries) != 0 {
		t.Errorf("an unfit root seeded %v (err %v), want an empty root", entries, err)
	}
	if !strings.Contains(log.String(), "not seeding") {
		t.Errorf("log %q does not say the root was not used", log.String())
	}
}

type recordedRun struct {
	dir  string
	env  []string
	argv []string
}

func TestPrepareFetchesEverythingThenRecordsTheEnvironment(t *testing.T) {
	worktree := environmentTree(t)
	root := filepath.Join(t.TempDir(), "root")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	var runs []recordedRun
	run := func(_ context.Context, dir string, env []string, argv ...string) error {
		runs = append(runs, recordedRun{dir, env, argv})
		// A step that ends the prepare must not have recorded a fit before it.
		if fit, _ := Fits(root, worktree); fit.Matches {
			t.Errorf("the root fits before %v finished", argv)
		}
		return nil
	}

	if err := Prepare(context.Background(), root, worktree, []string{"standard", "lts"}, run, io.Discard); err != nil {
		t.Fatal(err)
	}

	var commands []string
	for i, r := range runs {
		if r.dir != worktree {
			t.Errorf("%v ran in %s, want the worktree", r.argv, r.dir)
		}
		// The final release runs in the build namespace and names its directory.
		if i < len(runs)-1 && !slices.Contains(r.env, "KATL_DEV_CACHE="+root) {
			t.Errorf("%v does not run against the root: %v", r.argv, r.env)
		}
		commands = append(commands, strings.Join(r.argv, " "))
	}
	want := []string{
		"go mod download",
		"scripts/mkosi-builder tools-tree",
		"scripts/mkosi build-installer",
		"scripts/mkosi build-katlos-install-image",
		"scripts/mkosi build-installer",
		"scripts/mkosi build-katlos-install-image",
		"scripts/mkosi-userns scripts/katl-devstorage release " + filepath.Join(root, "prepared"),
	}
	if !slices.Equal(commands, want) {
		t.Errorf("commands = %q, want %q", commands, want)
	}
	for _, r := range runs[2:6] {
		if !slices.ContainsFunc(r.env, func(e string) bool {
			return strings.HasPrefix(e, "KATL_MKOSI_BUILD_DIR="+filepath.Join(root, "prepared"))
		}) {
			t.Errorf("%v does not build into the scratch directory: %v", r.argv, r.env)
		}
	}
	if fit, err := Fits(root, worktree); err != nil || !fit.Matches {
		t.Errorf("prepared root does not fit: %+v, %v", fit, err)
	}
}

// A root whose prepare failed must not claim to fit, or a runner would seed
// work from an incomplete one and see the builds fail offline.
func TestPrepareLeavesNoRecordWhenAStepFails(t *testing.T) {
	worktree := environmentTree(t)
	root := t.TempDir()
	if err := RecordEnvironment(root, environmentKey(t, worktree)); err != nil {
		t.Fatal(err)
	}
	fetchInitialDelay, fetchMaxDelay = time.Millisecond, time.Millisecond
	t.Cleanup(func() { fetchInitialDelay, fetchMaxDelay = 5*time.Second, time.Minute })
	failure := errors.New("registry unreachable")
	attempts := 0
	run := func(_ context.Context, _ string, _ []string, argv ...string) error {
		if argv[0] == "scripts/mkosi-builder" {
			attempts++
			return failure
		}
		return nil
	}

	err := Prepare(context.Background(), root, worktree, []string{"standard"}, run, io.Discard)

	if !errors.Is(err, failure) {
		t.Fatalf("Prepare = %v, want the failing step's error", err)
	}
	if attempts != fetchAttempts {
		t.Errorf("the failing download ran %d times, want %d bounded retries", attempts, fetchAttempts)
	}
	if fit, _ := Fits(root, worktree); fit.Matches {
		t.Error("a failed prepare left a root that fits")
	}
}
