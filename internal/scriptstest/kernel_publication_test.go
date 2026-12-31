package scriptstest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/releasestate"
)

const actionsBot = "github-actions[bot]"

// kernelPublicationRun is a dispatch of Release on main that publishes a kernel
// patch.
func kernelPublicationRun(actor string) map[string]string {
	ctx := workflowEvent("workflow_dispatch", "refs/heads/main")
	ctx["github.actor"] = actor
	ctx["inputs.kernel-release"] = "2026.12.3"
	return ctx
}

// Publication without approval is for what Kernel Release started, from main.
// Every final that somebody starts by hand still waits for it.
func TestKernelPublicationJobs(t *testing.T) {
	t.Parallel()
	release, _ := readReleaseWorkflow(t)
	final := func(actor string) map[string]string {
		ctx := workflowEvent("workflow_dispatch", "refs/heads/release/2026.12.3")
		ctx["github.actor"] = actor
		ctx["needs.decide.outputs.action"] = string(releasestate.Final)
		ctx["needs.decide.outputs.attempt"] = "1"
		ctx["inputs.kernel-release"] = ""
		return ctx
	}
	onBranch := kernelPublicationRun(actionsBot)
	onBranch["github.ref"] = "refs/heads/release/2026.12.3"
	for _, tc := range []struct {
		name string
		ctx  map[string]string
		// publishes are the jobs that write a release.
		publishes []string
	}{
		{"final started by hand", final("maintainer"), []string{"publish"}},
		{"final started by Kernel Release", final(actionsBot), nil},
		{"publication dispatched by Kernel Release", kernelPublicationRun(actionsBot), []string{"publish-kernel"}},
		{"publication dispatched by hand", kernelPublicationRun("maintainer"), nil},
		{"publication dispatched on a release branch", onBranch, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			ran := jobsRun(t, release, tc.ctx)
			for _, id := range ran {
				if slices.ContainsFunc(release.Jobs[id].Steps, writesRelease) && id != "publish-candidate" {
					got = append(got, id)
				}
			}
			// A publication builds and decides nothing.
			if tc.ctx["inputs.kernel-release"] != "" && !slices.Equal(ran, tc.publishes) {
				t.Errorf("jobs = %v, want %v", ran, tc.publishes)
			}
			if !slices.Equal(got, tc.publishes) {
				t.Errorf("publishing jobs = %v, want %v", got, tc.publishes)
			}
		})
	}
}

// Kernel Release finds the publication it dispatched by the run's title.
func TestKernelPublicationRunName(t *testing.T) {
	t.Parallel()
	release, _ := readReleaseWorkflow(t)
	title := fmt.Sprintf(releasestate.KernelPublicationTitle, "{0}", "{1}")
	want := "format('" + title + "', inputs.kernel-release, inputs.kernel-commit)"
	if !strings.Contains(release.RunName, want) {
		t.Errorf("run-name = %q, want it to hold %q", release.RunName, want)
	}
}

// The job takes nothing from the release branch until main's code has confirmed
// the release.
func TestKernelPublicationConfirmsFirst(t *testing.T) {
	t.Parallel()
	release, _ := readReleaseWorkflow(t)
	confirm, takes := -1, -1
	for i, step := range release.Jobs["publish-kernel"].Steps {
		switch {
		case confirm < 0 && strings.Contains(step.Run, "katl-release confirm-kernel-release"):
			confirm = i
		case takes < 0 && (step.With["ref"] != "" || step.ID == "credential" || writesRelease(step)):
			takes = i
		}
		if confirm < 0 && strings.HasPrefix(step.Uses, "actions/checkout@") && step.With["ref"] != "" {
			t.Errorf("step %d checks out %s before the release is confirmed", i, step.With["ref"])
		}
	}
	if confirm < 0 || takes < confirm {
		t.Fatalf("confirmation is step %d and the release branch is first used at step %d", confirm, takes)
	}
}
