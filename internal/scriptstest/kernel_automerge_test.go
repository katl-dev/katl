package scriptstest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/workstationtest"
	"gopkg.in/yaml.v3"
)

func TestAutomationAutoMergeEvents(t *testing.T) {
	t.Parallel()
	// A trusted kernel capture can request auto-merge before PR CI. An
	// attempt from outside main or against a different branch family cannot.
	workflow, _ := readWorkflow(t, "kernel-automerge.yml")
	var triggers map[string]struct{ Branches []string }
	if err := workflow.On.Decode(&triggers); err != nil {
		t.Fatal(err)
	}
	if want := []string{"automation/mkosi-builder-**", "automation/upgrade-baseline-**"}; !slices.Equal(triggers["workflow_run"].Branches, want) {
		t.Fatalf("CI completion triggers = %v, want %v", triggers["workflow_run"].Branches, want)
	}
	for _, tc := range []struct {
		name, event, ref, branch, conclusion string
		want                                 bool
	}{
		{"scheduled kernel update", "schedule", "refs/heads/main", "automation/kernels-standard-example", "", true},
		{"manual kernel update", "workflow_dispatch", "refs/heads/main", "automation/kernels-lts-example", "", true},
		{"kernel on untrusted source", "workflow_dispatch", "refs/heads/feature", "automation/kernels-lts-example", "", false},
		{"builder before CI", "workflow_dispatch", "refs/heads/main", "automation/mkosi-builder-example", "", false},
		{"baseline before CI", "workflow_dispatch", "refs/heads/main", "automation/upgrade-baseline-example", "", false},
		{"builder after CI", "workflow_run", "refs/heads/main", "automation/mkosi-builder-example", "success", true},
		{"baseline after CI", "workflow_run", "refs/heads/main", "automation/upgrade-baseline-example", "success", true},
		{"failed CI", "workflow_run", "refs/heads/main", "automation/mkosi-builder-example", "failure", false},
		{"kernel after CI", "workflow_run", "refs/heads/main", "automation/kernels-lts-example", "success", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			context := workflowEvent(tc.event, tc.ref)
			context["github.repository"] = "katl-dev/katl"
			if tc.event == "workflow_run" {
				context["github.event.workflow_run.head_repository.full_name"] = "katl-dev/katl"
				context["github.event.workflow_run.event"] = "pull_request"
				context["github.event.workflow_run.conclusion"] = tc.conclusion
				context["github.event.workflow_run.head_branch"] = tc.branch
			} else {
				context["inputs.branch"] = tc.branch
				context["inputs.commit"] = "proposal-head"
				context["inputs.pull-request"] = "365"
			}
			if got := truthy(evaluateExpression(t, workflow.Jobs["merge"].If, context)); got != tc.want {
				t.Fatalf("auto-merge runs = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestAutomationPullRequestNumber(t *testing.T) {
	t.Parallel()
	step := readActionSteps(t, ".github/actions/automation-pull-request")[0]
	for _, existing := range []string{"", "82"} {
		t.Run("existing="+existing, func(t *testing.T) {
			dir := t.TempDir()
			writeFakeExecutable(t, dir, "gh", `case "$1 $2" in
  'api repos/katl-dev/katl/git/ref/heads/automation/kernels-test') echo proposed ;;
  'pr list')
    [[ "$*" == *'--base main'* ]] || exit 1
    printf '%s\n' "$EXISTING" ;;
  'pr create')
    [[ -z "$EXISTING" ]] || exit 1
    echo https://github.com/katl-dev/katl/pull/83 ;;
  'pr edit') [[ "$3" == "$EXISTING" ]] ;;
  *) exit 2 ;;
esac`)
			output := filepath.Join(dir, "output")
			command := exec.Command("bash", "-euo", "pipefail", "-c", step.Run)
			command.Dir = dir
			command.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_REPOSITORY=katl-dev/katl", "BRANCH=automation/kernels-test",
				"PROPOSED_COMMIT=proposed", "TITLE=update", "BODY_FILE=body.md",
				"EXISTING="+existing, "GITHUB_OUTPUT="+output)
			if log, err := command.CombinedOutput(); err != nil {
				t.Fatalf("open or edit: %v\n%s", err, log)
			}
			want := existing
			if want == "" {
				want = "83"
			}
			if got := string(mustReadFile(t, output)); got != "number="+want+"\n" {
				t.Fatalf("PR output = %q, want number=%s", got, want)
			}
		})
	}
}

func TestAutomationPromotion(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/kernel-automerge.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ Run string }
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var scripts []string
	for _, step := range workflow.Jobs["merge"].Steps {
		scripts = append(scripts, step.Run)
	}
	type promotionCase struct {
		name, branch, author, head, state, file, actions string
		direct, retargeted, fork, truncated              bool
	}
	cases := []promotionCase{
		{name: "new kernel PR identified by number", direct: true, actions: "merge\n"},
		{name: "new kernel PR retargeted", direct: true, retargeted: true},
		{name: "merged", state: "MERGED"},
		{name: "stale revision", head: "another"},
		{name: "different author", author: "operator"},
		{name: "built-in token author", author: "app/github-actions"},
		{name: "fork", fork: true},
		{name: "truncated files", truncated: true},
		{name: "builder branch with two files", branch: "automation/mkosi-builder-test", file: "mkosi-builder.lock", truncated: true},
	}
	// The admission policy restates the same allowlist and reads these
	// samples too.
	samples, err := os.ReadFile(filepath.Join(repoRoot(t), "internal/scriptstest/testdata/automation-paths.json"))
	if err != nil {
		t.Fatal(err)
	}
	var paths []struct {
		Name, Branch, File string
		Accepted           bool
	}
	if err := json.Unmarshal(samples, &paths); err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		tc := promotionCase{name: p.Name, branch: p.Branch, file: p.File}
		if p.Accepted {
			tc.actions = "merge\n"
		}
		cases = append(cases, tc)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			branch, author, head, state := "automation/kernels-test", "app/katl-automation", "qualified", "OPEN"
			if tc.branch != "" {
				branch = tc.branch
			}
			if tc.author != "" {
				author = tc.author
			}
			if tc.head != "" {
				head = tc.head
			}
			if tc.state != "" {
				state = tc.state
			}
			file, count := "kernels/fedora-44/x86_64/standard.json", 1
			if tc.file != "" {
				file = tc.file
			}
			if tc.truncated {
				count = 2
			}
			base, number := "main", ""
			if tc.retargeted {
				base = "release/2026.12.1"
			}
			if tc.direct {
				number = "365"
			}
			proposal, err := json.Marshal(map[string]any{
				"baseRefName": base, "headRefName": branch, "headRefOid": head,
				"author": map[string]string{"login": author}, "isCrossRepository": tc.fork, "state": state,
				"changedFiles": count, "files": []map[string]string{{"path": file}},
			})
			if err != nil {
				t.Fatal(err)
			}
			for name, contents := range map[string]string{
				"proposal.json": string(proposal),
				"actions":       "",
				"gh": `#!/usr/bin/env bash
set -euo pipefail
case "$1 $2" in
  'pr list')
    [[ -z "$PULL_REQUEST" ]]
    echo 365 ;;
  'pr view')
    [[ "$3" == 365 ]]
    cat proposal.json ;;
  'pr merge')
    [[ "$*" == *'--auto --squash --match-head-commit qualified' ]]
    echo merge >> actions ;;
  *) exit 2 ;;
esac
`,
			} {
				workstationtest.WriteExecutable(t, filepath.Join(directory, name), contents)
			}
			command := exec.Command("bash", "-euo", "pipefail", "-c", strings.Join(scripts, "\n"))
			command.Dir = directory
			command.Env = append(os.Environ(), "PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GH_REPO=katl-dev/katl", "BRANCH="+branch, "EXPECTED_SHA=qualified",
				"PULL_REQUEST="+number,
				"EXPECTED_AUTHOR=app/katl-automation")
			output, runErr := command.CombinedOutput()
			actions, err := os.ReadFile(filepath.Join(directory, "actions"))
			if err != nil {
				t.Fatal(err)
			}
			if string(actions) != tc.actions {
				t.Fatalf("promotion actions = %q, want %q (error %v): %s", actions, tc.actions, runErr, output)
			}

			if tc.actions != "" && runErr != nil {
				t.Fatalf("promotion failed: %v: %s", runErr, output)
			}
		})
	}
}
