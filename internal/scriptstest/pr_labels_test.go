package scriptstest

import (
	"slices"
	"strings"
	"testing"
)

func TestPRLabels(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "pr-labels.yml")
	var events struct {
		PR struct{ Types []string } `yaml:"pull_request_target"`
	}
	if err := workflow.On.Decode(&events); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(events.PR.Types, "opened") {
		t.Fatal("opening a PR must refresh state labels")
	}

	job := workflow.Jobs["labels"]
	requireTrustedCheckout(t, "labels", job)
	for _, step := range job.Steps {
		if isCheckout(step.Uses) && step.With["fetch-depth"] != "0" {
			t.Fatal("queue simulation needs history to find a merge base with older PRs")
		}
		if strings.Contains(step.Run, "github.event") {
			t.Fatal("event content must not enter the privileged script")
		}
	}
}
