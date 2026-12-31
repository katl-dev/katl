package scriptstest

import (
	"slices"
	"strings"
	"testing"
)

func TestPRLabels(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "pr-labels.yml")
	ci, _ := readWorkflow(t, "ci.yml")
	signal, _ := readWorkflow(t, "pr-label-events.yml")
	var ciEvents struct {
		PR struct{ Types []string } `yaml:"pull_request"`
	}
	if err := ci.On.Decode(&ciEvents); err != nil {
		t.Fatal(err)
	}
	var events struct {
		Run struct{ Workflows, Types []string } `yaml:"workflow_run"`
	}
	if err := workflow.On.Decode(&events); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ciEvents.PR.Types, "opened") || !slices.Contains(events.Run.Workflows, ci.Name) || !slices.Contains(events.Run.Types, "requested") {
		t.Fatal("opening a PR must refresh state labels before CI completes")
	}
	if !slices.Contains(events.Run.Workflows, signal.Name) || signal.Permissions == nil || len(signal.Permissions) != 0 {
		t.Fatal("other PR events must wake the labels workflow without token permissions")
	}

	job := workflow.Jobs["labels"]
	requireTrustedCheckout(t, "labels", job)
	if job.Environment.Value != "pr-labels" {
		t.Fatal("the label credential belongs to the main-only pr-labels environment")
	}
	for _, step := range job.Steps {
		if isCheckout(step.Uses) && step.With["fetch-depth"] != "0" {
			t.Fatal("queue simulation needs history to find a merge base with older PRs")
		}
		if strings.Contains(step.Run, "github.event") {
			t.Fatal("event content must not enter the privileged script")
		}
	}
}
