package devstorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/retry"
)

// Runner runs argv in dir with env added to the environment and reports a
// failure as an error. Prepare takes one so that tests need no network.
type Runner func(ctx context.Context, dir string, env []string, argv ...string) error

const (
	fetchAttempts = 3
	preparedName  = "prepared"
)

// The delays between a fetch's attempts; tests shorten them.
var fetchInitialDelay, fetchMaxDelay = 5 * time.Second, time.Minute

// preparedTargets are the scripts/mkosi commands whose builds download every
// package the images need: the installer image, and the install image, which
// builds the runtime and its sysext first.
var preparedTargets = []string{"build-installer", "build-katlos-install-image"}

// Prepare fills root from the network so that scripts/mkosi, the check
// commands and the gates then run without it, and records the environment key
// of worktree in root. It downloads the Go modules into the module cache that
// go reports, unpacks the pinned builder image as a tools tree, and builds each
// flavour's images once into a scratch output directory, which downloads the
// kernel RPMs and fills the image and package caches. The root records its key
// only after every step has succeeded, so a failed prepare leaves a root that
// does not fit and is not used for seeding. Prepare is idempotent: a repeat
// refetches nothing that the root already holds.
//
// A failed download step is retried, within attempt and delay limits, as a
// transient failure: a command's exit status does not say whether the network
// caused it. The image builds are tried once, because dnf retries its own
// downloads and a deterministic build failure would otherwise repeat a build.
//
// Prepare covers every supported flavour, so a recorded key always means the
// root can build each of them.
func Prepare(ctx context.Context, root, worktree string, run Runner, log io.Writer) (err error) {
	key, err := EnvironmentKey(worktree)
	if err != nil {
		return err
	}
	// A root that previously fit and is being refilled must not claim to fit
	// while its contents are incomplete.
	if err := os.Remove(filepath.Join(root, environmentName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	fetch := func(attempts int, what string, env []string, argv ...string) error {
		fmt.Fprintf(log, "katl-devstorage: prepare: %s\n", what)
		backoff := retry.NewBackoff(fetchInitialDelay, fetchMaxDelay)
		err := backoff.DoAttempts(ctx, attempts, func(ctx context.Context) error {
			return run(ctx, worktree, append([]string{rootVariable + "=" + root}, env...), argv...)
		}, func(error) bool { return ctx.Err() == nil })
		if err != nil {
			return fmt.Errorf("prepare: %s: %w", what, err)
		}
		return nil
	}

	if err := fetch(fetchAttempts, "download Go modules", nil, "go", "mod", "download"); err != nil {
		return err
	}
	if err := fetch(fetchAttempts, "unpack the tools tree", nil, "scripts/mkosi-builder", "tools-tree"); err != nil {
		return err
	}
	scratch := filepath.Join(root, preparedName)
	// The scratch outputs belong to the build's subordinate IDs, which only the
	// build namespace can release.
	release := func() error {
		return run(context.WithoutCancel(ctx), worktree, nil, "scripts/mkosi-userns", "scripts/katl-devstorage", "release", scratch)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, release())
		}
	}()
	for _, flavour := range flavour.Supported() {
		outputs := filepath.Join(scratch, flavour)
		for _, target := range preparedTargets {
			env := []string{"KATL_FLAVOUR=" + flavour, "KATL_MKOSI_BUILD_DIR=" + outputs}
			if err := fetch(1, fmt.Sprintf("download the %s packages: %s", flavour, target), env, "scripts/mkosi", target); err != nil {
				return err
			}
		}
	}
	if err := release(); err != nil {
		return err
	}
	return RecordEnvironment(root, key)
}
