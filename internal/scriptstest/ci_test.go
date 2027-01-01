package scriptstest

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/gittest"
)

func TestCIChanges(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ ID, Run string } }
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "plan" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("missing CI plan")
	}

	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet", "--initial-branch=main")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("product.go", "original\n")
	write("old.go", "package product\n")
	runGit(t, dir, "add", "product.go", "old.go")
	runGit(t, dir, "commit", "--quiet", "-m", "initial")
	runGit(t, dir, "checkout", "--quiet", "-b", "feature")
	write("README.md", "documentation\n")
	runGit(t, dir, "mv", "old.go", "moved.md")
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "--quiet", "-m", "documentation")
	head := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	runGit(t, dir, "checkout", "--quiet", "main")
	write("product.go", "updated on main\n")
	runGit(t, dir, "commit", "--quiet", "-am", "product update")
	base := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	// Actions tests the merge of the feature with the current base branch.
	runGit(t, dir, "merge", "--quiet", "--no-ff", "feature", "-m", "PR merge")

	tools := t.TempDir()
	writeFakeExecutable(t, tools, "go", `
case "$2" in
  ./cmd/katl-vmtest-plan)
    cat > observed-paths
    printf '{"vmFlavours":[],"driverFlavours":[],"driverDigests":{},"driverDecisions":[],"productionFlavours":[],"groups":[]}\n' ;;
  ./cmd/katl-kubernetes-release)
    printf '{"include":[]}\n' ;;
  *) exit 2 ;;
esac
`)
	command := exec.Command("bash", "-euo", "pipefail", "-c", script)
	command.Dir = dir
	command.Env = append(gittest.Env(os.Environ(), dir), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GITHUB_EVENT_NAME=pull_request", "BASE_SHA="+base, "HEAD_SHA="+head,
		"GITHUB_OUTPUT="+filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("plan: %v: %s", err, output)
	}
	paths, err := os.ReadFile(filepath.Join(dir, "observed-paths"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "README.md\x00moved.md\x00old.go\x00"; string(paths) != want {
		t.Fatalf("PR changes = %q, want %q with both sides of the rename and no changes already on main", paths, want)
	}
}

func TestCIGate(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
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
	script := workflow.Jobs["result"].Steps[0].Run
	for _, tc := range []struct {
		name, checks, nix, vms, drivers, vmFlavours, driverFlavours string
		pass                                                        bool
	}{
		{"documentation", "success", "success", "skipped", "skipped", `[]`, `[]`, true},
		{"product", "success", "success", "success", "skipped", `["standard"]`, `[]`, true},
		{"kernel", "success", "success", "success", "success", `["lts"]`, `["lts"]`, true},
		{"Nix failure", "success", "failure", "skipped", "skipped", `[]`, `[]`, false},
		{"Nix cancelled", "success", "cancelled", "skipped", "skipped", `[]`, `[]`, false},
		{"Nix skipped", "success", "skipped", "skipped", "skipped", `[]`, `[]`, false},
		{"missing Nix result", "success", "", "skipped", "skipped", `[]`, `[]`, false},
		{"fast failure", "failure", "success", "skipped", "skipped", `[]`, `[]`, false},
		{"fast cancelled", "cancelled", "success", "skipped", "skipped", `[]`, `[]`, false},
		{"VM failure", "success", "success", "failure", "success", `["lts"]`, `["lts"]`, false},
		{"VM cancelled", "success", "success", "cancelled", "success", `["lts"]`, `["lts"]`, false},
		{"selected VM skipped", "success", "success", "skipped", "skipped", `["standard"]`, `[]`, false},
		{"driver failure", "success", "success", "success", "failure", `["lts"]`, `["lts"]`, false},
		{"selected driver skipped", "success", "success", "success", "skipped", `["lts"]`, `["lts"]`, false},
		{"missing plan outputs", "success", "success", "skipped", "skipped", ``, ``, false},
		{"invalid plan", "success", "success", "skipped", "skipped", `false`, `[]`, false},
		{"unexpected execution", "success", "success", "success", "skipped", `[]`, `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			needs, err := json.Marshal(map[string]any{
				"plan": map[string]any{"result": "success", "outputs": map[string]string{
					"vm-flavours": tc.vmFlavours, "driver-flavours": tc.driverFlavours, "production-flavours": `[]`,
				}},
				"checks": map[string]string{"result": tc.checks},
				"vms":    map[string]string{"result": tc.vms}, "drivers": map[string]string{"result": tc.drivers},
				"nix":           map[string]string{"result": tc.nix},
				"production":    map[string]string{"result": "skipped"},
				"qualification": map[string]string{"result": "skipped"},
				"bundle":        map[string]string{"result": "skipped"},
			})
			if err != nil {
				t.Fatal(err)
			}

			command := exec.Command("bash", "-euo", "pipefail", "-c", script)
			command.Env = append(os.Environ(), "NEEDS="+string(needs))
			output, err := command.CombinedOutput()
			if (err == nil) != tc.pass {
				t.Fatalf("CI passed = %v, want %v: %s", err == nil, tc.pass, output)
			}
		})
	}
}

func TestCIEventSelection(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ ID, Run string } }
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "plan" {
			script = step.Run
		}
	}

	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "product.go"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "product.go")
	runGit(t, dir, "commit", "--quiet", "-m", "initial")
	base := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(dir, "first-pr"), []byte("queued before the last change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "first-pr")
	runGit(t, dir, "commit", "--quiet", "-m", "first queued change")
	if err := os.WriteFile(filepath.Join(dir, "product.go"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "commit", "--quiet", "-am", "change")

	// The fake planner returns VM selections and the requested driver fixture
	// so the test can check the workflow's planner arguments and outputs.
	tools := t.TempDir()
	writeFakeExecutable(t, tools, "go", `
case "$2" in
  ./cmd/katl-vmtest-plan)
    cat > "$PLANNER_PATHS"
    printf '%s\n' "$*" > "$PLANNER_ARGS"
    production='[]'
    [[ " $* " != *" --production="* ]] || production='["standard","lts"]'
    vms='["standard","lts"]'
    groups='[{"name":"cluster"}]'
    shadow=''
    case " $* " in
      *' --vm-mode off '*) vms='[]'; groups='[]' ;;
      *' --vm-mode merge-group '*) shadow=',"vmShadow":{"suites":["config"],"runnerMinutesSaved":10}' ;;
    esac
    printf '{"vmFlavours":%s,"driverFlavours":%s,"driverDigests":{"standard":"v1:fixture"},"driverDecisions":["driver-qualification flavour=standard decision=run reason=no-record"],"productionFlavours":%s,"groups":%s%s}\n' "$vms" "$DRIVER_MATRIX" "$production" "$groups" "$shadow" ;;
  ./cmd/katl-kubernetes-release)
    printf '{"include":[]}\n' ;;
  *) exit 2 ;;
esac
`)

	for _, tc := range []struct {
		name, event, label, baseRef string
		vmMode                      string
		regression, fullPlan        bool
		vms, drivers, check         string
	}{
		{"pull request", "pull_request", "false", "main", "off", false, false, `[]`, `["standard"]`, "CI"},
		{"pull request into release series", "pull_request", "false", "release/2026.12.x", "full", true, true, `["standard","lts"]`, `["standard"]`, "CI (release)"},
		{"pull request into non-series release branch", "pull_request", "false", "release/foo", "off", false, false, `[]`, `["standard"]`, "CI"},
		{"pull request into nested release branch", "pull_request", "false", "release/2026.12.x/foo", "off", false, false, `[]`, `["standard"]`, "CI"},
		{"labelled pull request", "pull_request", "true", "main", "affected", true, false, `["standard","lts"]`, `["standard"]`, "CI"},
		{"labelled pull request into release series", "pull_request", "true", "release/2026.12.x", "full", true, true, `["standard","lts"]`, `["standard"]`, "CI (release)"},
		{"merge group", "merge_group", "false", "", "merge-group", true, true, `["standard","lts"]`, `["standard"]`, "CI"},
		{"unqualified main push", "push", "false", "", "off", false, false, `[]`, `["standard"]`, "CI"},
		{"qualified main push", "push", "false", "", "off", false, false, `[]`, `[]`, "CI"},
		{"manual dispatch", "workflow_dispatch", "false", "", "always", false, false, `["standard","lts"]`, `["standard","lts"]`, "CI"},
		{"schedule", "schedule", "false", "", "always", false, false, `["standard","lts"]`, `["standard","lts"]`, "CI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := t.TempDir()
			outputPath := filepath.Join(run, "output")
			argsPath := filepath.Join(run, "args")
			pathsPath := filepath.Join(run, "paths")
			command := exec.Command("bash", "-e", "-c", script)
			command.Dir = dir
			command.Env = append(gittest.Env(os.Environ(), dir), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_EVENT_NAME="+tc.event, "BASE_SHA="+base, "BEFORE_SHA="+base, "VMTEST_LABEL="+tc.label, "BASE_REF="+tc.baseRef, "PAYLOAD_BASE="+tc.baseRef,
				"PLANNER_ARGS="+argsPath, "PLANNER_PATHS="+pathsPath, "DRIVER_MATRIX="+tc.drivers, "GITHUB_OUTPUT="+outputPath, "GITHUB_STEP_SUMMARY="+filepath.Join(run, "summary"))
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("plan: %v: %s", err, output)
			}
			outputs, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			if want := "vm-flavours=" + tc.vms + "\n"; !strings.Contains(string(outputs), want) {
				t.Fatalf("outputs = %s, want %q", outputs, want)
			}
			if want := "driver-flavours=" + tc.drivers + "\n"; !strings.Contains(string(outputs), want) {
				t.Fatalf("outputs = %s, want %q", outputs, want)
			}
			if want := "driver-digests={\"standard\":\"v1:fixture\"}\n"; !strings.Contains(string(outputs), want) {
				t.Fatalf("outputs = %s, want %q", outputs, want)
			}
			summary := mustReadFile(t, filepath.Join(run, "summary"))
			if want := "\ndriver-qualification flavour=standard decision=run reason=no-record\n"; !strings.Contains(string(summary), want) {
				t.Fatalf("summary = %s, want standalone line %q", summary, want)
			}
			// The fixture changes product.go, so both kinds of full plan build.
			wantProduction := `[]`
			if tc.fullPlan {
				wantProduction = `["standard","lts"]`
			}
			if want := "production-flavours=" + wantProduction + "\n"; !strings.Contains(string(outputs), want) {
				t.Fatalf("outputs = %s, want %q", outputs, want)
			}
			if tc.vms == `[]` && !strings.Contains(string(outputs), "scenarios={\"include\":[]}\n") {
				t.Fatalf("outputs = %s, want no scenarios without VM flavours", outputs)
			}
			if want := fmt.Sprintf("full-plan=%t\n", tc.fullPlan); !strings.Contains(string(outputs), want) {
				t.Fatalf("outputs = %s, want %q", outputs, want)
			}
			check := "CI"
			for _, line := range strings.Split(string(outputs), "\n") {
				if suffix, ok := strings.CutPrefix(line, "check-suffix="); ok && suffix != "" {
					check += " " + suffix
				}
			}
			if check != tc.check {
				t.Fatalf("required check = %q, want %q: outputs = %s", check, tc.check, outputs)
			}
			args, err := os.ReadFile(argsPath)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(args), "--regression"); got != tc.regression {
				t.Fatalf("planner args = %q, regression = %v, want %v", args, got, tc.regression)
			}
			if !slices.Contains(strings.Fields(string(args)), tc.vmMode) {
				t.Fatalf("planner args = %q, want VM mode %s", args, tc.vmMode)
			}
			if tc.event == "merge_group" {
				if !strings.Contains(string(args), "--base "+base) {
					t.Fatalf("planner args = %q, want payload base %s", args, base)
				}
				paths, err := os.ReadFile(pathsPath)
				if err != nil {
					t.Fatal(err)
				}
				if want := "first-pr\x00product.go\x00"; string(paths) != want {
					t.Fatalf("merge-group changes = %q, want both queued changes %q", paths, want)
				}
				if !strings.Contains(string(outputs), "vm-shadow={\"suites\":[\"config\"],\"runnerMinutesSaved\":10}\n") {
					t.Fatalf("outputs = %s, want shadow plan", outputs)
				}
				summary, err := os.ReadFile(filepath.Join(run, "summary"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(summary), `"runnerMinutesSaved": 10`) {
					t.Fatalf("summary = %s, want shadow savings", summary)
				}
			}
			for _, mode := range []string{"non-prose", "always"} {
				want := tc.fullPlan && (tc.event == "merge_group") == (mode == "non-prose")
				if got := slices.Contains(strings.Fields(string(args)), "--production="+mode); got != want {
					t.Fatalf("planner args = %q, want --production=%s present: %v", args, mode, want)
				}
			}
		})
	}
}

func TestCIProseReleaseNotes(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct{ ID, If, Run string }
		}
	}
	if err := yaml.Unmarshal(mustReadFile(t, filepath.Join(repo, ".github/workflows/ci.yml")), &workflow); err != nil {
		t.Fatal(err)
	}
	var plan, production string
	for _, step := range workflow.Jobs["plan"].Steps {
		switch step.ID {
		case "plan":
			plan = step.Run
		case "production":
			production = step.Run
			condition := expandExpressions(t, "${{ "+step.If+" }}", map[string]string{
				"steps.plan.outputs.full-plan": "true", "github.event_name": "merge_group",
			})
			if condition != "true" {
				t.Fatalf("production identity condition = %q on a full merge-group plan", condition)
			}
		}
	}
	if plan == "" || production == "" {
		t.Fatal("missing plan or production identity step")
	}

	tools := t.TempDir()
	planner := buildCommand(t, tools, "katl-vmtest-plan")
	releaseTool := buildCommand(t, tools, "katl-release")
	writeFakeExecutable(t, tools, "go", `
case "$2" in
  ./cmd/katl-vmtest-plan) shift 2; exec "$PLANNER" "$@" ;;
  ./cmd/katl-release) shift 2; exec "$RELEASE_TOOL" "$@" ;;
  ./cmd/katl-kubernetes-release) printf '{"include":[]}\n' ;;
  *) exit 2 ;;
esac
`)
	writeFakeExecutable(t, tools, "gh", `exit 1`)
	for _, tc := range []struct{ name, trailers string }{
		{"single trailer", "Release-Note: Update the documentation"},
		{"multiple trailers", "Release-Note: Earlier note\nRelease-Note: Update the documentation\nRelease-Note: skip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runGit(t, dir, "init", "--quiet", "--initial-branch=main")
			runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "stable release")
			runGit(t, dir, "tag", "v2026.10.0")
			runGit(t, dir, "switch", "--quiet", "-c", "release/2026.10.x")
			runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "sibling release")
			runGit(t, dir, "tag", "v2026.10.2")
			runGit(t, dir, "switch", "--quiet", "main")
			runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "prepare prerelease")
			runGit(t, dir, "tag", "v2026.10.1-rc.0")
			writeReleaseScriptFixture(t, dir, "v2026.10.2")
			runGit(t, dir, "add", productionBaselineFile)
			runGit(t, dir, "commit", "--quiet", "-m", "Pin the upgrade baseline")
			base := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
			if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("documentation\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit(t, dir, "add", "README.md")
			runGit(t, dir, "commit", "--quiet", "-m", "docs: update", "-m", tc.trailers)
			outputs := filepath.Join(dir, "output")
			env := append(gittest.Env(environmentWithout("KATL_RELEASE_TARGET"), dir),
				"PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"), "PLANNER="+planner, "RELEASE_TOOL="+releaseTool,
				"GITHUB_EVENT_NAME=merge_group", "BASE_SHA="+base, "GITHUB_OUTPUT="+outputs,
				"GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"), "KATL_REPO_ROOT="+dir)
			command := exec.Command("bash", "-e", "-c", plan)
			command.Dir, command.Env = dir, env
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("plan: %v: %s", err, output)
			}
			planOutputs := string(mustReadFile(t, outputs))
			if !strings.Contains(planOutputs, "full-plan=true\n") || !strings.Contains(planOutputs, "production-flavours=[]\n") {
				t.Fatalf("expected a full plan without Production jobs: %s", planOutputs)
			}

			command = exec.Command("bash", "-e", "-c", production)
			command.Dir, command.Env = dir, append(env, "PRODUCTION_FLAVOURS=[]")
			output, err := command.CombinedOutput()
			if err != nil {
				t.Fatalf("production identity: %v: %s", err, output)
			}
			notes := string(mustReadFile(t, filepath.Join(dir, "_build/ci-release-notes.md")))
			for _, want := range []string{"Update the documentation", "prepare prerelease", "/compare/v2026.10.2...v2026.10.3-dev.0"} {
				if !strings.Contains(notes, want) {
					t.Errorf("release notes missing %q: %s", want, notes)
				}
			}
		})
	}
}

func TestDriverStatusPublication(t *testing.T) {
	t.Parallel()
	caller, _ := readWorkflow(t, "ci.yml")
	workflow, _ := readWorkflow(t, "kernel-qualification.yml")
	for _, scope := range []struct {
		workflow workflowFile
		writers  []string
	}{
		{caller, []string{"drivers"}},
		{workflow, []string{"record-driver-start", "record-driver-result"}},
	} {
		for name, job := range scope.workflow.Jobs {
			var permissions map[string]string
			if err := job.Permissions.Decode(&permissions); err != nil {
				t.Fatal(err)
			}
			if (permissions["statuses"] == "write") != slices.Contains(scope.writers, name) {
				t.Errorf("%s job has statuses permission %q", name, permissions["statuses"])
			}
		}
	}
	requireNeeds(t, workflow, [][2]string{
		{"drivers", "record-driver-start"},
		{"record-driver-result", "record-driver-start"},
		{"record-driver-result", "drivers"},
	})

	start := workflow.Jobs["record-driver-start"]
	result := workflow.Jobs["record-driver-result"]
	if !strings.Contains(result.If, "always()") {
		t.Error("terminal publication must run when driver qualification fails")
	}
	condition := func(job workflowJob, context map[string]string) bool {
		t.Helper()
		expr := strings.NewReplacer("always()", "'true' == 'true'", "!cancelled()", "cancelled != 'true'",
			"needs.record-driver-start.result", "start.result").Replace(job.If)
		return expandExpressions(t, "${{ "+strings.Join(strings.Fields(expr), " ")+" }}", context) == "true"
	}
	for _, tc := range []struct {
		event, ref, base string
		publishes        bool
	}{
		{"push", "refs/heads/main", "", true},
		{"schedule", "refs/heads/main", "", true},
		{"workflow_dispatch", "refs/heads/main", "", true},
		{"workflow_dispatch", "refs/heads/topic", "", false},
		{"push", "refs/heads/release/2026", "", false},
		{"pull_request", "refs/pull/1/merge", "", false},
		{"merge_group", "refs/heads/gh-readonly-queue/main/pr-1", "refs/heads/main", true},
		{"merge_group", "refs/heads/gh-readonly-queue/release/2026/pr-1", "refs/heads/release/2026", false},
	} {
		context := map[string]string{"github.event_name": tc.event, "github.ref": tc.ref, "github.event.merge_group.base_ref": tc.base}
		if got := condition(start, context); got != tc.publishes {
			t.Errorf("pending publication on %s %s = %v, want %v", tc.event, tc.ref, got, tc.publishes)
		}
	}
	for _, tc := range []struct {
		start, drivers string
		runs, finishes bool
	}{
		{"success", "success", true, true},
		{"success", "failure", true, true},
		{"success", "cancelled", true, true},
		{"skipped", "success", true, false},
		{"failure", "skipped", false, false},
	} {
		context := map[string]string{"start.result": tc.start, "needs.drivers.result": tc.drivers}
		if runs := condition(workflow.Jobs["drivers"], context); runs != tc.runs {
			t.Errorf("drivers after pending job %s runs = %v, want %v", tc.start, runs, tc.runs)
		}
		if finishes := condition(result, context); finishes != tc.finishes {
			t.Errorf("publication after pending job %s and drivers %s = %v, want %v", tc.start, tc.drivers, finishes, tc.finishes)
		}
	}

	for _, tc := range []struct {
		flavour, drivers string
		publisher        workflowJob
		want             string
	}{
		{"lts", "", start, "pending"},
		{"lts", "success", result, "success"},
		{"standard", "failure", result, "failure"},
		{"standard", "cancelled", result, "failure"},
	} {
		t.Run(tc.flavour+"/"+tc.want+"/"+tc.drivers, func(t *testing.T) {
			if len(tc.publisher.Steps) != 1 {
				t.Fatal("missing status publication step")
			}
			dir := t.TempDir()
			request := filepath.Join(dir, "request")
			writeFakeExecutable(t, dir, "gh", `printf '%s\n' "$@" >> "$STATUS_REQUEST"`)
			digest := "v3:" + strings.Repeat("a", 64)
			sha := strings.Repeat("1", 40)
			state := expandExpressions(t, tc.publisher.Env["STATE"], map[string]string{"needs.drivers.result": tc.drivers})
			command := exec.Command("bash", "-euo", "pipefail", "-c", tc.publisher.Steps[0].Run)
			command.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "STATUS_REQUEST="+request,
				"FLAVOUR="+tc.flavour, "DIGEST="+digest, "STATE="+state, "GITHUB_SHA="+sha,
				"GITHUB_REPOSITORY=katl-dev/katl", "GITHUB_SERVER_URL=https://github.com", "GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=2",
			)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("publish status: %v: %s", err, output)
			}
			data, err := os.ReadFile(request)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(data), "api\n") != 1 {
				t.Errorf("wanted one status, got %s", data)
			}
			for _, arg := range []string{
				"repos/katl-dev/katl/statuses/" + sha,
				"context=katl/driver-qualification/" + tc.flavour + "/" + digest,
				"state=" + tc.want, "description=" + digest,
				"target_url=https://github.com/katl-dev/katl/actions/runs/42/attempts/2",
			} {
				if !slices.Contains(strings.Split(string(data), "\n"), arg) {
					t.Errorf("request = %s, want %q", data, arg)
				}
			}
		})
	}
}

// The required CI check must never pass because a planned job did not run, for
// any event the workflow handles.
func TestCIGatesPlannedJobs(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			PullRequest struct{ Types []string } `yaml:"pull_request"`
		} `yaml:"on"`
		Jobs map[string]struct {
			If    string    `yaml:"if"`
			Needs yaml.Node `yaml:"needs"`
			Steps []struct{ ID, Run string }
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}

	// The model below depends on these job conditions: every event runs the plan,
	// checks, Nix and result jobs, and the VM and driver jobs run exactly when
	// the plan selects them. Any other condition can skip a job without the plan
	// knowing, and a skipped job counts as passing for a required check.
	for name, want := range map[string]string{
		"plan":          "",
		"checks":        "",
		"nix":           "",
		"result":        "always()",
		"vms":           "needs.plan.outputs.vm-flavours != '[]'",
		"drivers":       "needs.plan.outputs.driver-flavours != '[]'",
		"production":    "needs.plan.outputs.production-flavours != '[]'",
		"bundle":        "needs.plan.outputs.production-flavours != '[]'",
		"qualification": "needs.plan.outputs.production-flavours != '[]'",
	} {
		if got := strings.TrimSpace(workflow.Jobs[name].If); got != want {
			t.Errorf("%s condition = %q, want %q", name, got, want)
		}
	}
	// The result job gates on every top-level validation job.
	needsOf := func(job string) []string {
		t.Helper()
		var list []string
		node := workflow.Jobs[job].Needs
		switch node.Kind {
		case 0:
		case yaml.ScalarNode:
			list = []string{node.Value}
		default:
			if err := node.Decode(&list); err != nil {
				t.Fatal(err)
			}
		}
		slices.Sort(list)
		return list
	}
	var gating []string
	for name := range workflow.Jobs {
		if name != "result" {
			gating = append(gating, name)
		}
	}
	slices.Sort(gating)
	if got := needsOf("result"); !slices.Equal(got, gating) {
		t.Errorf("result needs %v, want every validation job %v", got, gating)
	}
	for _, name := range []string{"vms", "drivers", "production"} {
		if got := needsOf(name); !slices.Equal(got, []string{"plan"}) {
			t.Errorf("%s needs %v, want only plan", name, got)
		}
	}
	if got := needsOf("bundle"); !slices.Equal(got, []string{"plan", "production"}) {
		t.Errorf("bundle needs %v, want plan and production", got)
	}
	if got := needsOf("qualification"); !slices.Equal(got, []string{"plan", "production"}) {
		t.Errorf("qualification needs %v, want plan and production", got)
	}

	var plan string
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "plan" {
			plan = step.Run
		}
	}
	gate := workflow.Jobs["result"].Steps[0].Run

	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(dir, "product.go"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "product.go")
	runGit(t, dir, "commit", "--quiet", "-m", "initial")
	base := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(dir, "product.go"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "commit", "--quiet", "-am", "change")
	tools := t.TempDir()
	writeFakeExecutable(t, tools, "go", `
case "$2" in
  ./cmd/katl-vmtest-plan)
    cat > /dev/null
    production='[]'
    [[ " $* " != *" --production="* ]] || production='["standard","lts"]'
    printf '{"vmFlavours":["standard","lts"],"driverFlavours":["standard","lts"],"driverDigests":{},"driverDecisions":[],"productionFlavours":%s,"groups":[{"name":"cluster"}]}\n' "$production" ;;
  ./cmd/katl-kubernetes-release)
    printf '{"include":[]}\n' ;;
  *) exit 2 ;;
esac
`)

	for _, tc := range []struct{ name, event, label string }{
		{"pull request", "pull_request", "false"},
		{"labelled pull request", "pull_request", "true"},
		{"merge group", "merge_group", "false"},
		{"push", "push", "false"},
		{"dispatch", "workflow_dispatch", "false"},
		{"schedule", "schedule", "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputPath := filepath.Join(t.TempDir(), "output")
			command := exec.Command("bash", "-e", "-c", plan)
			command.Dir = dir
			command.Env = append(gittest.Env(os.Environ(), dir), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
				"GITHUB_EVENT_NAME="+tc.event, "BASE_SHA="+base, "BEFORE_SHA="+base, "VMTEST_LABEL="+tc.label,
				"GITHUB_OUTPUT="+outputPath, "GITHUB_STEP_SUMMARY="+filepath.Join(t.TempDir(), "summary"))
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("plan: %v: %s", err, output)
			}
			outputs, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatal(err)
			}
			planned := map[string]bool{"plan": true, "checks": true, "nix": true}
			for _, line := range strings.Split(string(outputs), "\n") {
				switch {
				case strings.HasPrefix(line, "vm-flavours="):
					planned["vms"] = line != "vm-flavours=[]"
				case strings.HasPrefix(line, "driver-flavours="):
					planned["drivers"] = line != "driver-flavours=[]"
				case strings.HasPrefix(line, "production-flavours="):
					planned["production"] = line != "production-flavours=[]"
					planned["bundle"] = planned["production"]
					planned["qualification"] = planned["production"]
				}
			}

			needs := func(results map[string]string) bool {
				t.Helper()
				body, err := json.Marshal(map[string]any{
					"checks": map[string]string{"result": results["checks"]},
					"plan": map[string]any{"result": results["plan"], "outputs": map[string]string{
						"vm-flavours":         map[bool]string{true: `["standard"]`, false: `[]`}[planned["vms"]],
						"driver-flavours":     map[bool]string{true: `["standard"]`, false: `[]`}[planned["drivers"]],
						"production-flavours": map[bool]string{true: `["standard","lts"]`, false: `[]`}[planned["production"]],
					}},
					"nix": map[string]string{"result": results["nix"]},
					"vms": map[string]string{"result": results["vms"]}, "drivers": map[string]string{"result": results["drivers"]},
					"production":    map[string]string{"result": results["production"]},
					"qualification": map[string]string{"result": results["qualification"]},
					"bundle":        map[string]string{"result": results["bundle"]},
				})
				if err != nil {
					t.Fatal(err)
				}
				_, err = runCIResult(gate, body)
				return err == nil
			}
			// A job runs when planned and is skipped otherwise.
			healthy := func() map[string]string {
				results := map[string]string{}
				for _, job := range []string{"plan", "checks", "nix", "vms", "drivers", "production", "qualification", "bundle"} {
					results[job] = "skipped"
					if planned[job] {
						results[job] = "success"
					}
				}
				return results
			}
			if !needs(healthy()) {
				t.Fatalf("CI failed although every planned job succeeded: %v", planned)
			}
			for job, isPlanned := range planned {
				if !isPlanned {
					continue
				}
				for _, result := range []string{"skipped", "failure", "cancelled", ""} {
					results := healthy()
					results[job] = result
					if needs(results) {
						t.Errorf("CI passed with %s %q although it was planned", job, result)
					}
				}
			}
		})
	}
}

func runCIResult(script string, needs []byte) ([]byte, error) {
	command := exec.Command("bash", "-euo", "pipefail", "-c", script)
	command.Env = append(os.Environ(), "NEEDS="+string(needs))
	return command.CombinedOutput()
}

// Only adding vmtest may restart CI, and no workflow triggered by a label or an
// edit may publish a CI result of either name: a skipped or cancelled job counts
// against the required check for the head SHA.
func TestLabelWorkflowsPublishNoCI(t *testing.T) {
	t.Parallel()
	type workflowFile struct {
		On struct {
			PullRequest struct{ Types []string } `yaml:"pull_request"`
		} `yaml:"on"`
		Permissions map[string]string
		Concurrency yaml.Node
		Jobs        map[string]struct {
			Permissions yaml.Node
			Name        string
			If          string `yaml:"if"`
			Concurrency yaml.Node
		}
	}
	paths, err := filepath.Glob(filepath.Join(repoRoot(t), ".github/workflows/*.yml"))
	if err != nil {
		t.Fatal(err)
	}

	var sawLabelWorkflow bool
	for _, path := range paths {
		name := filepath.Base(path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var workflow workflowFile
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatal(err)
		}
		types := workflow.On.PullRequest.Types
		if !slices.Contains(types, "labeled") && !slices.Contains(types, "edited") {
			continue
		}
		if name == "ci.yml" {
			t.Errorf("ci.yml pull request types %v include labeled or edited; any label or edit would cancel the run", types)
		}
		labeled := slices.Contains(types, "labeled")
		sawLabelWorkflow = sawLabelWorkflow || labeled
		// A workflow-level group would admit runs whose jobs are skipped.
		if !workflow.Concurrency.IsZero() {
			t.Errorf("%s has workflow-level concurrency; put it on the job so skipped runs never enter the group", name)
		}
		for id, job := range workflow.Jobs {
			for _, check := range []string{"CI", "CI (release)"} {
				if job.Name == check || id == check {
					t.Errorf("%s job %s publishes a check named %q", name, id, check)
				}
			}
			// A read-only edit notification cannot restart CI. Its check
			// name still matters even when its token has no permissions.
			if !labeled && workflow.Permissions != nil && len(workflow.Permissions) == 0 && job.Permissions.IsZero() {
				continue
			}
			if !strings.Contains(job.If, "github.event.label.name") || !strings.Contains(job.If, "'vmtest'") {
				t.Errorf("%s job %s condition = %q, want it limited to the vmtest label", name, id, job.If)
			}
			if job.Concurrency.IsZero() {
				t.Errorf("%s job %s has no concurrency group", name, id)
			}
		}
	}
	if !sawLabelWorkflow {
		t.Error("no workflow restarts CI when vmtest is added")
	}
}

// The required check names the base its payload tested, so a rerun, a merge
// group, a push or a dispatch can never publish the release check.
func TestResultCheckNameFollowsPayloadBase(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Name    string
			Outputs map[string]string
			Steps   []struct {
				ID  string
				Env map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}

	const wantName = "CI${{ needs.plan.outputs.check-suffix && format(' {0}', needs.plan.outputs.check-suffix) || '' }}"
	if got := workflow.Jobs["result"].Name; got != wantName {
		t.Errorf("result job name = %q, want %q", got, wantName)
	}
	if got, want := workflow.Jobs["plan"].Outputs["check-suffix"], "${{ steps.plan.outputs.check-suffix }}"; got != want {
		t.Errorf("plan check-suffix output = %q, want %q", got, want)
	}
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "plan" {
			if got, want := step.Env["PAYLOAD_BASE"], "${{ github.base_ref }}"; got != want {
				t.Errorf("plan PAYLOAD_BASE = %q, want %q: the name must follow the base the payload tested, not the live base", got, want)
			}
		}
	}
}

// A retargeted pull request must be replanned from the live labels and base,
// which a rerun cannot read from its frozen event payload. The base is the
// branch it merges into, which for a member of a native stack is the stack's.
func TestPlanReadsLiveState(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				ID  string
				Env map[string]string
				Run string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var read, plan struct {
		Env map[string]string
		Run string
	}
	for _, step := range workflow.Jobs["plan"].Steps {
		switch step.ID {
		case "pr":
			read.Env, read.Run = step.Env, step.Run
		case "plan":
			plan.Env, plan.Run = step.Env, step.Run
		}
	}
	if got, want := plan.Env["BASE_REF"], "${{ steps.pr.outputs.base }}"; got != want {
		t.Errorf("plan BASE_REF = %q, want %q", got, want)
	}
	if got, want := plan.Env["VMTEST_LABEL"], "${{ steps.pr.outputs.vmtest }}"; got != want {
		t.Errorf("plan VMTEST_LABEL = %q, want %q", got, want)
	}

	for _, tc := range []struct {
		name, prJSON, vmtest, base string
	}{
		{"labelled release pull request", `{"labels":[{"name":"area: ci"},{"name":"vmtest"}],"base":{"ref":"release/2026.12.x"}}`, "true", "release/2026.12.x"},
		{"unlabelled pull request", `{"labels":[{"name":"area: ci"}],"base":{"ref":"main"},"stack":null}`, "false", "main"},
		{"no labels", `{"labels":[],"base":{"ref":"main"}}`, "false", "main"},
		{"stack member above another", `{"labels":[],"base":{"ref":"ext/parent"},"stack":{"base":{"ref":"main"},"position":2,"size":2}}`, "false", "main"},
		{"labelled member of a release stack", `{"labels":[{"name":"vmtest"}],"base":{"ref":"fix/parent"},"stack":{"base":{"ref":"release/2026.12.x"},"position":2,"size":2}}`, "true", "release/2026.12.x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outputs := runPullRequestRead(t, read.Run, tc.prJSON)
			for _, want := range []string{"vmtest=" + tc.vmtest + "\n", "base=" + tc.base + "\n"} {
				if !strings.Contains(outputs, want) {
					t.Errorf("outputs = %q, want %q", outputs, want)
				}
			}
		})
	}
}

// runPullRequestRead runs the plan job's pull request read against prJSON, the
// response to GitHub's "get a pull request", and returns the step outputs.
func runPullRequestRead(t *testing.T, script, prJSON string) string {
	t.Helper()
	// The fake gh serves one pull request and applies --jq with jq, as gh
	// does, so the step is judged by the outputs it publishes.
	tools := t.TempDir()
	writeFakeExecutable(t, tools, "gh", `
[[ "$1" == api ]] || exit 2
shift
while (($#)); do
  case "$1" in
    --jq) expr="$2"; shift 2 ;;
    -*) exit 2 ;;
    *) path="$1"; shift ;;
  esac
done
[[ "$path" == repos/example/lab/pulls/603 ]] || exit 2
jq -r "$expr" <<< "$PR_JSON"
`)
	outputPath := filepath.Join(t.TempDir(), "output")
	command := exec.Command("bash", "-e", "-c", script)
	command.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_TOKEN=x", "PR=603", "GITHUB_REPOSITORY=example/lab", "GITHUB_OUTPUT="+outputPath, "PR_JSON="+prJSON)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("read: %v: %s", err, output)
	}
	outputs, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(outputs)
}

// Version-less series branches get fast checks on push and build no release
// artifacts, which only the nightly schedule, a dispatch and Release calls produce.
func TestReleaseBranchTriggers(t *testing.T) {
	t.Parallel()
	push := func(file string) (branches, tags, ignored []string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		var workflow struct {
			On struct {
				Push struct {
					Branches       []string
					Tags           []string
					BranchesIgnore []string `yaml:"branches-ignore"`
				} `yaml:"push"`
			} `yaml:"on"`
		}
		if err := yaml.Unmarshal(data, &workflow); err != nil {
			t.Fatal(err)
		}
		p := workflow.On.Push
		return p.Branches, p.Tags, p.BranchesIgnore
	}
	triggers := func(patterns []string, branch string) bool {
		t.Helper()
		for _, pattern := range patterns {
			// path.Match models only * (not crossing a slash), ? and [...]; GitHub
			// filters give other metacharacters a meaning it does not share.
			if strings.ContainsAny(pattern, `+!\`) || strings.Contains(pattern, "**") {
				t.Fatalf("branch filter %q uses syntax path.Match does not model", pattern)
			}
			if ok, err := path.Match(pattern, branch); err != nil {
				t.Fatal(err)
			} else if ok {
				return true
			}
		}
		return false
	}

	ci, _, _ := push("ci.yml")
	branches, tags, ignored := push("release-artifacts.yml")
	if artifacts, _ := readWorkflow(t, "release-artifacts.yml"); len(branches)+len(tags)+len(ignored) != 0 || tagStarts(t, artifacts.On) {
		t.Error("release artifacts starts on a push; only the schedule, a dispatch and Release calls carry a version")
	}
	for _, tc := range []struct {
		branch string
		ci     bool
	}{
		{"main", true},
		{"release/2026.12.x", true},
		{"release/2026.12.0", true},
		{"release/foo", false},
		{"release/experiment/2026.12.x", false},
		{"release/2026.12.x/foo", false},
	} {
		if got := triggers(ci, tc.branch); got != tc.ci {
			t.Errorf("push to %s triggers CI = %v, want %v", tc.branch, got, tc.ci)
		}
	}
}

// A rerun, or a reopen after a retarget, can check out a merge made on an
// earlier base, so CI must fail rather than pass for a tree that will not land.
// The tested branch is the payload's github.base_ref, which GitHub sets to the
// stack's base for a stack member.
func TestPlanRequiresTestedBase(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				ID   string
				Name string
				If   string `yaml:"if"`
				Env  map[string]string
				Run  string
			}
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var read, require string
	var env map[string]string
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "pr" {
			read = step.Run
		}
		if step.Name == "Require the tested base" {
			require, env = step.Run, step.Env
			if step.If != "github.event_name == 'pull_request'" {
				t.Errorf("step condition = %q, want pull_request events only", step.If)
			}
		}
	}
	if read == "" || require == "" {
		t.Fatal("plan job does not read the live base and require the tested base")
	}

	// As after the plan job's checkout, the branches exist only as origin's.
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet")
	tree := strings.TrimSpace(runGit(t, dir, "write-tree"))
	commit := func(message string, parents ...string) string {
		args := []string{"commit-tree", tree, "-m", message}
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return strings.TrimSpace(runGit(t, dir, args...))
	}
	const release = "release/2026.12.x"
	root := commit("root")
	mainTip := commit("main change", root)
	releaseEarlier := commit("release change", root)
	releaseTip := commit("later release change", releaseEarlier)
	head := commit("pull request change", root)
	parent := commit("parent change", root)
	parentMerge := commit("parent test merge", root, parent)
	runGit(t, dir, "update-ref", "refs/remotes/origin/main", mainTip)
	runGit(t, dir, "update-ref", "refs/remotes/origin/"+release, releaseTip)

	standalone := func(base string) string {
		return fmt.Sprintf(`{"labels":[],"base":{"ref":%q},"stack":null}`, base)
	}
	// Position does not reset when lower members merge, so a bottom member
	// can hold any position.
	stacked := func(base, stackBase string) string {
		return fmt.Sprintf(`{"labels":[],"base":{"ref":%q},"stack":{"base":{"ref":%q},"position":2,"size":2}}`, base, stackBase)
	}
	onto := func(base string) []string { return []string{base, head} }
	for _, tc := range []struct {
		name, tested, prJSON string
		parents              []string // of the checked out commit
		want                 []string // in the error; nil when the run passes
	}{
		{"merge into the tip", "main", standalone("main"), onto(mainTip), nil},
		{"branch advanced past the merge", release, standalone(release), onto(releaseEarlier), nil},
		{"release target merged into main", release, standalone(release), onto(mainTip),
			[]string{"not on " + release, "git rebase --force-rebase origin/" + release, "--force-with-lease"}},
		{"bottom stack member", "main", stacked("main", "main"), onto(mainTip), nil},
		{"bottom release stack member merged into main", release, stacked(release, release), onto(mainTip),
			[]string{"not on " + release, "--force-with-lease"}},
		{"upper main stack member on a stale parent merge", "main", stacked("ext/parent", "main"), onto(parentMerge), nil},
		{"upper release stack member", release, stacked("fix/parent", release), onto(releaseTip),
			[]string{"directly against " + release}},
		{"upper member of a stack into another branch", "ext/base", stacked("ext/parent", "ext/base"), onto(parentMerge),
			[]string{"directly against ext/base"}},
		{"merge of another head", "main", standalone("main"), []string{mainTip, parent},
			[]string{"test merge of " + head, "--force-with-lease"}},
		{"head without a merge", "main", standalone("main"), []string{root},
			[]string{"test merge of " + head}},
		{"merge of a further commit", "main", standalone("main"), []string{mainTip, head, parent},
			[]string{"test merge of " + head}},
		{"retargeted to release branch", "main", standalone(release), onto(releaseTip),
			[]string{"tested main", "now merges into " + release, "--force-with-lease"}},
		{"retargeted to main", release, standalone("main"), onto(mainTip),
			[]string{"tested " + release, "now merges into main"}},
		{"stack retargeted", "main", stacked(release, release), onto(releaseTip),
			[]string{"tested main", "now merges into " + release}},
		// Joining a stack starts no run, so an upper member opened on the
		// member below keeps a payload that names it.
		{"upper member joined a stack after testing its own base", "ext/parent", stacked("ext/parent", "main"), onto(parentMerge), nil},
		{"upper member tested a branch that is neither", "ext/other", stacked("ext/parent", "main"), onto(parentMerge),
			[]string{"tested ext/other", "now merges into main", "git rebase --force-rebase origin/ext/parent"}},
		{"upper release stack member tested its own base", "fix/parent", stacked("fix/parent", release), onto(releaseTip),
			[]string{"directly against " + release}},
		{"bottom member tested another branch", "ext/parent", stacked("main", "main"), onto(mainTip),
			[]string{"tested ext/parent", "now merges into main", "git rebase --force-rebase origin/main"}},
		{"left its stack on the parent branch", "main", standalone("ext/parent"), onto(mainTip),
			[]string{"tested main", "now merges into ext/parent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runGit(t, dir, "update-ref", "--no-deref", "HEAD", commit(tc.name, tc.parents...))

			// The payload's base SHA is the target's tip even when the checkout
			// is an earlier merge, so it must not decide the outcome.
			values := map[string]string{
				"${{ github.base_ref }}":                    tc.tested,
				"${{ github.event.pull_request.head.sha }}": head,
				"${{ github.event.pull_request.base.sha }}": releaseTip,
			}
			for line := range strings.Lines(runPullRequestRead(t, read, tc.prJSON)) {
				name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
				values["${{ steps.pr.outputs."+name+" }}"] = value
			}
			command := exec.Command("bash", "-e", "-c", require)
			command.Dir = dir
			command.Env = gittest.Env(os.Environ(), dir)
			for name, expression := range env {
				value, ok := values[expression]
				if !ok {
					t.Fatalf("step env %s = %q, which the test cannot supply", name, expression)
				}
				command.Env = append(command.Env, name+"="+value)
			}

			output, err := command.CombinedOutput()
			if (err != nil) != (tc.want != nil) {
				t.Fatalf("err = %v, want failure %v: %s", err, tc.want != nil, output)
			}
			for _, want := range tc.want {
				if !strings.Contains(string(output), want) {
					t.Errorf("output = %q, want %q", output, want)
				}
			}
		})
	}
}

// CI retains artifacts for one day for each planned production flavour.
func TestCIProductionJobs(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Uses     string `yaml:"uses"`
			Strategy struct{ Matrix struct{ Flavour string } }
			With     map[string]any
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}

	production := workflow.Jobs["production"]
	if production.Uses != "./.github/workflows/production-build.yml" {
		t.Errorf("production uses %q, want the reusable production build", production.Uses)
	}
	if got := production.With["retention-days"]; got != 1 {
		t.Errorf("production retention-days = %v, want 1", got)
	}
	if got := production.Strategy.Matrix.Flavour; got != "${{ fromJSON(needs.plan.outputs.production-flavours) }}" {
		t.Errorf("production matrix = %q, want the planned flavours", got)
	}
}

func TestCIProductionBundleHandoff(t *testing.T) {
	t.Parallel()
	ci, _ := readWorkflow(t, "ci.yml")
	build, _ := readWorkflow(t, productionBuild)
	const metadata = "katl-release-metadata-${{ inputs.flavour }}-${{ github.sha }}"
	const pattern = "katl-release-metadata-*-${{ github.sha }}"

	var paths []string
	for _, step := range build.Jobs["assemble"].Steps {
		if strings.HasPrefix(step.Uses, "actions/upload-artifact@") && step.With["name"] == metadata {
			paths = strings.Fields(step.With["path"])
		}
	}
	slices.Sort(paths)
	want := []string{
		"dist/RELEASE_NOTES.md",
		"dist/SHA256SUMS",
		"dist/katl-installer*.packages.tsv",
		"dist/katl-runtime*.extensions.json",
		"dist/katl-runtime*.packages.tsv",
		"dist/katlos-target-facts-*.json",
	}
	if !slices.Equal(paths, want) {
		t.Errorf("bundle metadata paths = %v, want %v", paths, want)
	}

	var downloads []string
	for _, step := range ci.Jobs["bundle"].Steps {
		if step.Uses == "./.github/actions/combine-flavours" {
			t.Error("CI bundle uses the full release download")
		}
		if kind, subject, _, ok := hostedDownload(step); ok {
			if kind != "artifacts" {
				t.Errorf("CI bundle download kind = %q, want artifacts for both flavours", kind)
			}
			downloads = append(downloads, subject)
		}
	}
	if !slices.Equal(downloads, []string{pattern}) {
		t.Errorf("CI bundle downloads %v, want only %q", downloads, pattern)
	}
}

func TestCIProductionIdentity(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "ci.yml")
	var identity workflowStep
	for _, step := range workflow.Jobs["plan"].Steps {
		if step.ID == "production" {
			identity = step
		}
	}
	if identity.Run == "" {
		t.Fatal("missing production identity step")
	}

	// Release tags are cut on their own release branches, so a release
	// branch cut from main reaches only v2026.11.4 until its own final tag
	// exists, while the pin names v2026.11.7.
	dir := t.TempDir()
	runGit(t, dir, "init", "--quiet", "--initial-branch=main")
	runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "release: first")
	runGit(t, dir, "tag", "v2026.11.4")
	runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "ci: shipped in v2026.11.7")
	runGit(t, dir, "switch", "--quiet", "-c", "release/2026.11.7")
	runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "release: v2026.11.7")
	runGit(t, dir, "tag", "v2026.11.7")
	runGit(t, dir, "switch", "--quiet", "main")
	writeReleaseScriptFixture(t, dir, "v2026.11.7")
	runGit(t, dir, "add", productionBaselineFile)
	runGit(t, dir, "commit", "--quiet", "-m", "ci: pin the upgrade baseline")
	runGit(t, dir, "switch", "--quiet", "-c", "release/2026.11.8")
	base := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
	runGit(t, dir, "commit", "--quiet", "--allow-empty", "-m", "ci: tested change")
	if err := os.Mkdir(filepath.Join(dir, "_build"), 0o755); err != nil {
		t.Fatal(err)
	}

	tools := t.TempDir()
	writeFakeExecutable(t, tools, "gh", "touch \"$GH_CALLS\"\nexit 1\n")

	for _, tc := range []struct {
		name, event, prBase, mergeBase, flavours string
		fullPlan                                 bool
	}{
		{"release branch pull request", "pull_request", base, "", `["standard","lts"]`, true},
		{"merge group", "merge_group", "", base, `["standard","lts"]`, true},
		{"push", "push", "", "", `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			outputPath, calls := filepath.Join(state, "output"), filepath.Join(state, "gh-calls")
			ctx := map[string]string{
				"github.event_name": tc.event, "steps.plan.outputs.full-plan": fmt.Sprint(tc.fullPlan),
				"github.event.pull_request.base.sha": tc.prBase, "github.event.merge_group.base_sha": tc.mergeBase,
			}
			if got := expandExpressions(t, "${{ "+identity.If+" }}", ctx); got != "true" {
				t.Fatalf("production identity should run, got %q", got)
			}
			env := []string{
				"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH"), "GH_CALLS=" + calls,
				"KATL_REPO_ROOT=" + dir, "GITHUB_EVENT_NAME=" + tc.event,
				"PRODUCTION_FLAVOURS=" + tc.flavours, "GITHUB_OUTPUT=" + outputPath,
			}
			for name, value := range identity.Env {
				if name != "PRODUCTION_FLAVOURS" && name != "GH_TOKEN" {
					env = append(env, name+"="+expandExpressions(t, value, ctx))
				}
			}
			command := exec.Command("bash", "-euo", "pipefail", "-c", identity.Run)
			command.Dir = dir
			command.Env = append(gittest.Env(environmentWithout("KATL_RELEASE_TARGET"), dir), env...)
			if output, err := command.CombinedOutput(); err != nil {
				t.Fatalf("identity: %v: %s", err, output)
			}
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("production identity consulted GitHub, stat call marker: %v", err)
			}

			outputs := string(mustReadFile(t, outputPath))
			for _, want := range []string{"previous-tag=v2026.11.7\n", "version=2026.11.8-dev.0\n"} {
				if !strings.Contains(outputs, want) {
					t.Errorf("outputs = %s, want %q", outputs, want)
				}
			}

			// Only a run without production builds renders the notes here.
			if tc.flavours != "[]" {
				return
			}
			notes := string(mustReadFile(t, filepath.Join(dir, "_build/ci-release-notes.md")))
			if !strings.Contains(notes, "`v2026.11.7...v2026.11.8-dev.0`") {
				t.Errorf("notes do not compare against the pinned release:\n%s", notes)
			}
			if !strings.Contains(notes, "**ci:** tested change") {
				t.Errorf("notes omit the tested change:\n%s", notes)
			}
			if strings.Contains(notes, "shipped in v2026.11.7") {
				t.Errorf("notes include a change the pinned release already shipped:\n%s", notes)
			}
		})
	}

	t.Run("missing pin fails the plan", func(t *testing.T) {
		runGit(t, dir, "tag", "-d", "v2026.11.7")
		runGit(t, dir, "branch", "v2026.11.7", "release/2026.11.7")
		command := exec.Command("bash", "-euo", "pipefail", "-c", identity.Run)
		command.Dir = dir
		command.Env = append(gittest.Env(os.Environ(), dir), "KATL_REPO_ROOT="+dir,
			"PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"), "GH_CALLS="+filepath.Join(t.TempDir(), "gh-calls"),
			"GITHUB_EVENT_NAME=merge_group", "PRODUCTION_FLAVOURS=[]", "GITHUB_OUTPUT="+filepath.Join(t.TempDir(), "output"))
		if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), productionBaselineFile) || !strings.Contains(string(output), "v2026.11.7") {
			t.Fatalf("missing tag should fail and name the pin and tag: %v: %s", err, output)
		}
	})
}

// A planned production build must succeed for CI to pass, and an unplanned one
// must not run.
func TestCIGateProduction(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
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
	script := workflow.Jobs["result"].Steps[0].Run

	for _, tc := range []struct {
		name, flavours, production, qualification, bundle string
		pass                                              bool
	}{
		{"success", `["standard","lts"]`, "success", "success", "success", true},
		{"production failure", `["standard","lts"]`, "failure", "success", "skipped", false},
		{"production cancelled", `["standard","lts"]`, "cancelled", "success", "skipped", false},
		{"selected but skipped", `["standard","lts"]`, "skipped", "success", "skipped", false},
		{"bundle failure", `["standard","lts"]`, "success", "success", "failure", false},
		{"bundle cancelled", `["standard","lts"]`, "success", "success", "cancelled", false},
		{"selected bundle skipped", `["standard","lts"]`, "success", "success", "skipped", false},
		{"unselected but run", `[]`, "success", "skipped", "skipped", false},
		{"unselected bundle run", `[]`, "skipped", "skipped", "success", false},
		{"qualification failure", `["standard","lts"]`, "success", "failure", "success", false},
		{"qualification cancelled", `["standard","lts"]`, "success", "cancelled", "success", false},
		{"selected qualification skipped", `["standard","lts"]`, "success", "skipped", "success", false},
		{"unselected qualification run", `[]`, "skipped", "success", "skipped", false},
		{"missing plan output", ``, "skipped", "skipped", "skipped", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			needs, err := json.Marshal(map[string]any{
				"plan": map[string]any{"result": "success", "outputs": map[string]string{
					"vm-flavours": `[]`, "driver-flavours": `[]`, "production-flavours": tc.flavours,
				}},
				"checks":        map[string]string{"result": "success"},
				"nix":           map[string]string{"result": "success"},
				"vms":           map[string]string{"result": "skipped"},
				"drivers":       map[string]string{"result": "skipped"},
				"production":    map[string]string{"result": tc.production},
				"qualification": map[string]string{"result": tc.qualification},
				"bundle":        map[string]string{"result": tc.bundle},
			})
			if err != nil {
				t.Fatal(err)
			}
			command := exec.Command("bash", "-euo", "pipefail", "-c", script)
			command.Env = append(os.Environ(), "NEEDS="+string(needs))
			output, err := command.CombinedOutput()
			if (err == nil) != tc.pass {
				t.Fatalf("CI passed = %v, want %v: %s", err == nil, tc.pass, output)
			}
		})
	}
}

// Production VM qualifies the assembled bytes the production job uploaded for
// the same commit, upgrading from the release the production identity chose.
func TestCIQualificationJob(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), ".github/workflows/ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Uses        string `yaml:"uses"`
			Strategy    struct{ Matrix struct{ Flavour string } }
			With        map[string]any
			Permissions map[string]string
		}
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}

	qualification := workflow.Jobs["qualification"]
	if qualification.Uses != "./.github/workflows/production-vmtests.yml" {
		t.Errorf("qualification uses %q, want the production VM workflow", qualification.Uses)
	}
	if got := qualification.Strategy.Matrix.Flavour; got != "${{ fromJSON(needs.plan.outputs.production-flavours) }}" {
		t.Errorf("qualification matrix = %q, want the planned production flavours", got)
	}
	for name, want := range map[string]any{
		"flavour":       "${{ matrix.flavour }}",
		"artifact-name": "katl-assembled-${{ matrix.flavour }}-${{ github.sha }}",
		"previous-tag":  "${{ needs.plan.outputs.production-previous-tag }}",
	} {
		if got := qualification.With[name]; got != want {
			t.Errorf("qualification %s = %v, want %v", name, got, want)
		}
	}
	if _, ok := qualification.With["run-id"]; ok {
		t.Error("qualification sets run-id, which would download another run's bytes")
	}
	if got := qualification.Permissions["actions"]; got != "read" {
		t.Errorf("qualification actions permission = %q, want read to download the build artifact", got)
	}
}
