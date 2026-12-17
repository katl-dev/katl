package scriptstest

import (
	"slices"
	"strings"
	"testing"
)

func TestReleaseFollowUpRoutesEvents(t *testing.T) {
	// A candidate, or a manual dispatch from a PR branch, must never
	// reach the App. Closing a milestone item only checks closure.
	workflow, _ := readWorkflow(t, "release-follow-up.yml")
	var triggers map[string]struct{ Types []string }
	if err := workflow.On.Decode(&triggers); err != nil {
		t.Fatal(err)
	}
	if release := triggers["release"].Types; !slices.Equal(release, []string{"published"}) {
		t.Fatalf("release triggers = %v, want only published", release)
	}
	for _, event := range []string{"create", "push"} {
		if _, exists := triggers[event]; exists {
			t.Fatalf("a bare tag must not start follow-up through %s", event)
		}
	}
	for _, event := range []string{"issues", "pull_request_target"} {
		if types := triggers[event].Types; !slices.Contains(types, "closed") || !slices.Contains(types, "demilestoned") {
			t.Fatalf("%s cannot follow changes in open milestone work: %v", event, types)
		}
	}
	for _, tc := range []struct {
		name, event, ref, attribute, value, tag string
		baseline, milestone                     bool
	}{
		{"final", "release", "refs/tags/v2026.12.1", "github.event.release.tag_name", "v2026.12.1", "v2026.12.1", true, true},
		{"candidate", "release", "refs/tags/v2026.12.1-rc.1", "github.event.release.prerelease", "true", "", false, false},
		{"retry on main", "workflow_dispatch", "refs/heads/main", "inputs.tag", "v2026.12.1", "v2026.12.1", true, true},
		{"retry on PR branch", "workflow_dispatch", "refs/heads/feature", "inputs.tag", "v2026.12.1", "", false, false},
		{"closed issue", "issues", "refs/heads/main", "github.event.issue.milestone.title", "v2026.12.1", "v2026.12.1", false, true},
		{"closed baseline PR", "pull_request_target", "refs/heads/main", "github.event.pull_request.milestone.title", "v2026.12.1", "v2026.12.1", false, true},
		{"item removed from a milestone", "pull_request_target", "refs/heads/main", "github.event.milestone.title", "v2026.12.1", "v2026.12.1", false, true},
		{"next release issue", "issues", "refs/heads/main", "github.event.issue.milestone.title", "next-release", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := workflowEvent(tc.event, tc.ref)
			context[tc.attribute] = tc.value
			context["type:github.event.release.prerelease"] = "boolean"
			for job, want := range map[string]bool{"baseline": tc.baseline, "milestone": tc.milestone} {
				steps := workflow.Jobs[job].Steps
				runs := truthy(evaluateExpression(t, workflow.Jobs[job].If, context))
				if runs != want {
					t.Fatalf("%s runs = %v, want %v", job, runs, want)
				}
				if runs {
					last := steps[len(steps)-1]
					if tag := expandExpressions(t, last.Env["TAG"], context); tag != tc.tag {
						t.Fatalf("%s gets %q, want %q", job, tag, tc.tag)
					}
				}
			}
		})
	}
}

func TestReleaseFollowUpUsesTrustedCheckout(t *testing.T) {
	// A milestone event may come from a PR, so neither job can execute
	// the event's head or restore code from a shared build cache.
	workflow, _ := readWorkflow(t, "release-follow-up.yml")
	for name, job := range workflow.Jobs {
		checkout := job.Steps[0]
		if !isCheckout(checkout.Uses) || checkout.With["ref"] != "refs/heads/main" || checkout.With["persist-credentials"] != "false" {
			t.Fatalf("%s must check out trusted main without persisting its credential", name)
		}
		for _, step := range job.Steps {
			if strings.HasPrefix(step.Uses, "actions/cache") || strings.HasPrefix(step.Uses, "actions/setup-go@") && step.With["cache"] != "false" {
				t.Fatalf("%s restores a shared build cache: %s", name, step.Uses)
			}
			if name == "milestone" && strings.HasPrefix(step.Uses, "actions/create-github-app-token") {
				t.Fatal("milestone events must not mint the proposal App token")
			}
		}
	}
}
