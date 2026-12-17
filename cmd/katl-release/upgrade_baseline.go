package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/katl-dev/katl/internal/automationpr"
	"github.com/katl-dev/katl/internal/releaseversion"
)

func (r *reader) mainUpgradeBaseline(ctx context.Context) (string, releaseversion.Version, error) {
	head, err := r.refCommit(ctx, "refs/heads/main")
	if err != nil {
		return "", releaseversion.Version{}, err
	}
	if head == "" {
		return "", releaseversion.Version{}, errors.New("could not read the main branch")
	}
	pin, err := r.upgradeBaseline(ctx, "main", head)
	return head, pin, err
}

func proposeUpgradeBaseline(ctx context.Context, args []string, stdout io.Writer, r *reader, write ctxWrite) error {
	if len(args) != 1 {
		return errors.New("usage: scripts/katl-release propose-upgrade-baseline TAG")
	}
	version, err := releaseversion.ParseTag(args[0])
	if err != nil || !version.IsFinal() {
		return fmt.Errorf("%q must be a final KatlOS release tag", args[0])
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	published, _, err := r.releasesForTag(ctx, version.Tag())
	if err != nil {
		return err
	}
	if published == nil || published.Prerelease {
		return fmt.Errorf("%s is not a published final release", version.Tag())
	}

	head, pin, err := r.mainUpgradeBaseline(ctx)
	if err != nil {
		return err
	}
	if compareFinal(pin, version) >= 0 {
		fmt.Fprintf(stdout, "Main already has upgrade baseline %s.\n", pin.Tag())
		return nil
	}

	branch := "automation/upgrade-baseline-" + version.String()
	title := fmt.Sprintf("release: use %s as the production upgrade baseline", version)
	body := fmt.Sprintf("Use the published KatlOS %s release as the source for production upgrade tests and the previous final release for the journey gate.\n\nRelease-Note: skip", version)
	content := version.Tag() + "\n"
	return ensureBranchPR(ctx, stdout, r, write, prSpec{
		branch: branch, title: title, body: body, milestone: version.Tag(),
		labels: "area: release",
		publish: func(ctx context.Context) (string, error) {
			// A rerun can find a proposal branch created before the PR was
			// opened. Keep its commit so a move of main cannot rewrite it.
			ref := "refs/heads/" + branch
			existing, err := r.refCommit(ctx, ref)
			if err != nil {
				return "", err
			}
			if existing != "" {
				file, _, err := r.fileAt(ctx, upgradeBaselineFile, existing)
				if err != nil {
					return "", err
				}
				if string(file) != content {
					return "", fmt.Errorf("%s does not pin %s", branch, version.Tag())
				}
				return existing, nil
			}
			commit, err := automationpr.Commit(ctx, automationpr.Proposal{
				Repository: r.repository, Run: r.runner(), Base: head,
				Message: title + "\n\n" + body,
				Path:    upgradeBaselineFile, Content: []byte(content),
			})
			if err != nil {
				return "", err
			}
			return commit, automationpr.CreateRef(ctx, r.runner(), r.repository, ref, commit)
		},
	})
}
