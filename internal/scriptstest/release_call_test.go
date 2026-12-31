package scriptstest

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/katl/internal/gittest"
	"gopkg.in/yaml.v3"
)

const calledCommit = "0123456789abcdef0123456789abcdef01234567"

// releaseTriggers are the expression contexts of each way release-artifacts.yml
// starts. A called run sees its caller's github context, so the call carries
// the dispatched Release run's event.
var releaseTriggers = map[string]map[string]string{
	"nightly":  {"github.event_name": "schedule"},
	"dispatch": {"github.event_name": "workflow_dispatch", "github.ref_type": "branch"},
	"call":     {"github.event_name": "workflow_dispatch", "github.ref_type": "branch", "inputs.commit": calledCommit},
}

func conditionHolds(t *testing.T, condition string, ctx map[string]string) bool {
	t.Helper()
	condition = strings.TrimSpace(condition)
	if condition == "" {
		return true
	}
	if expr := expressionPattern.FindStringSubmatch(condition); len(expr) != 0 && expr[0] == condition {
		condition = expr[1]
	}
	return truthy(evaluateExpression(t, condition, ctx))
}

// jobsRun returns the jobs GitHub Actions starts for ctx.
func jobsRun(t *testing.T, workflow workflowFile, ctx map[string]string) []string {
	t.Helper()
	var names []string
	for name, run := range workflowJobRuns(t, workflow, ctx) {
		if run.reached {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

type workflowJobRun struct {
	context map[string]string
	reached bool
}

// Dependencies that run succeed unless the fixture supplies their result.
func workflowJobRuns(t *testing.T, workflow workflowFile, ctx map[string]string) map[string]workflowJobRun {
	t.Helper()
	ran := map[string]workflowJobRun{}
	visiting := map[string]bool{}
	var runs func(name string) bool
	runs = func(name string) bool {
		if result, ok := ran[name]; ok {
			return result.reached
		}
		job, ok := workflow.Jobs[name]
		if !ok {
			t.Fatalf("job needs undefined job %s", name)
		}
		if visiting[name] {
			t.Fatalf("cyclic needs at job %s", name)
		}
		visiting[name] = true
		jobCtx := maps.Clone(ctx)
		if location := ctx["workflow-file"]; location != "" {
			jobCtx["expression-location"] = location + " / " + name + " / (job): "
		}
		jobCtx["status"] = "success"
		for _, dependency := range job.dependencies() {
			ranDependency := runs(dependency.Value)
			key := "needs." + dependency.Value + ".result"
			if _, supplied := jobCtx[key]; !supplied {
				jobCtx[key] = "skipped"
				if ranDependency {
					jobCtx[key] = "success"
				}
			}
			switch jobCtx[key] {
			case "failure", "cancelled":
				jobCtx["status"] = jobCtx[key]
			case "skipped":
				if jobCtx["status"] == "success" {
					jobCtx["status"] = "skipped"
				}
			}
		}
		result := conditionRuns(t, job.If, jobCtx)
		ran[name] = workflowJobRun{jobCtx, result}
		delete(visiting, name)
		return result
	}

	for name := range workflow.Jobs {
		runs(name)
	}
	return ran
}

var statusFunction = regexp.MustCompile(`(?i)\b(always|success|failure|cancelled)\s*\(`)

func conditionRuns(t *testing.T, condition string, ctx map[string]string) bool {
	t.Helper()
	status := ctx["status"]
	return (status == "" || status == "success" || statusFunction.MatchString(condition)) &&
		conditionHolds(t, condition, ctx)
}

// Writing to repository contents or packages is what publication needs, so a
// job that asks for either is a publication job whatever it is called.
func publishes(t *testing.T, job workflowJob) bool {
	t.Helper()
	var permissions map[string]string
	if job.Permissions.Kind == yaml.MappingNode {
		if err := job.Permissions.Decode(&permissions); err != nil {
			t.Fatal(err)
		}
	}
	return permissions["contents"] == "write" || permissions["packages"] == "write"
}

// A dispatch and a call run the nightly's build and qualification graph, and
// none of them runs a publication job.
func TestReleaseTriggerJobs(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release-artifacts.yml")

	qualify := []string{
		"build-lts", "build-standard", "bundle", "extension-sdk", "identity",
		"qualification-lts", "qualification-standard", "qualified-bytes",
		"release-validation", "unit", "vmtests",
	}
	want := map[string][]string{
		"nightly":  qualify,
		"dispatch": qualify,
		"call":     qualify,
	}
	for trigger, ctx := range releaseTriggers {
		t.Run(trigger, func(t *testing.T) {
			jobs := jobsRun(t, workflow, ctx)
			expected := slices.Clone(want[trigger])
			slices.Sort(expected)
			if !slices.Equal(jobs, expected) {
				t.Errorf("jobs run = %v, want %v", jobs, expected)
			}

			for _, name := range jobs {
				if publishes(t, workflow.Jobs[name]) {
					t.Errorf("publication job %s runs", name)
				}
			}
		})
	}
}

func TestCalledReleaseCommitGateScheduling(t *testing.T) {
	t.Parallel()
	release, _ := readReleaseWorkflow(t)
	artifacts, _ := readWorkflow(t, "release-artifacts.yml")
	caller := release.Jobs["build"]
	vmtests := artifacts.Jobs["vmtests"]
	axes := matrixAxes(t, vmtests)
	for _, tc := range []struct {
		name, skipUnit, flavours, wantVMs string
	}{
		{"candidate or uncovered final", "false", "", `["standard","lts"]`},
		{"fully covered final", "true", "[]", ""},
		{"final missing LTS", "true", `["lts"]`, `["lts"]`},
		{"final missing unit", "false", "[]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := maps.Clone(releaseTriggers["call"])
			ctx["needs.decide.outputs.skip-unit"] = tc.skipUnit
			ctx["needs.decide.outputs.vm-flavours"] = tc.flavours
			ctx["inputs.skip-unit"] = expandExpressions(t, caller.With["skip-unit"], ctx)
			ctx["type:inputs.skip-unit"] = "boolean"
			ctx["inputs.vm-flavours"] = expandExpressions(t, caller.With["vm-flavours"], ctx)

			jobs := jobsRun(t, artifacts, ctx)
			if got, want := slices.Contains(jobs, "unit"), tc.skipUnit == "false"; got != want {
				t.Errorf("unit scheduled = %t, want %t", got, want)
			}
			var matrix string
			if slices.Contains(jobs, "vmtests") {
				matrix = expandExpressions(t, axes["flavour"].Value, ctx)
			}
			if matrix != tc.wantVMs {
				t.Errorf("scheduled regression flavours = %q, want %q", matrix, tc.wantVMs)
			}
			for _, required := range []string{"build-standard", "build-lts", "qualification-standard", "qualification-lts", "qualified-bytes", "release-validation"} {
				if !slices.Contains(jobs, required) {
					t.Errorf("required job %s was skipped", required)
				}
			}
		})
	}
}

// The caller reads the bundle name, its checksum digest and the validation
// verdict from job outputs that a step of a job on the called path sets.
func TestReleaseCallContract(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release-artifacts.yml")
	var on struct {
		Call struct {
			Inputs map[string]struct {
				Type     string
				Required bool
			}
			Outputs map[string]struct{ Value string }
		} `yaml:"workflow_call"`
	}
	if err := workflow.On.Decode(&on); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"version", "commit"} {
		if input, ok := on.Call.Inputs[name]; !ok || input.Type != "string" || !input.Required {
			t.Errorf("workflow_call input %s = %+v, want a required string", name, input)
		}
	}

	called := jobsRun(t, workflow, releaseTriggers["call"])
	jobOutput := regexp.MustCompile(`^\$\{\{ jobs\.([a-z-]+)\.outputs\.([a-z0-9-]+) \}\}$`)
	stepValue := regexp.MustCompile(`^\$\{\{ steps\.([a-z0-9-]+)\.(outputs\.[a-z0-9-]+|outcome) \}\}$`)
	var names []string
	for name, output := range on.Call.Outputs {
		names = append(names, name)
		match := jobOutput.FindStringSubmatch(output.Value)
		if match == nil {
			t.Errorf("output %s = %q, want a job output", name, output.Value)
			continue
		}
		job := workflow.Jobs[match[1]]
		if !slices.Contains(called, match[1]) {
			t.Errorf("output %s comes from %s, which a call does not run", name, match[1])
		}
		step := stepValue.FindStringSubmatch(job.Outputs[match[2]])
		if step == nil {
			t.Errorf("output %s reads %s output %s = %q, want a step value", name, match[1], match[2], job.Outputs[match[2]])
			continue
		}
		found := false
		for _, candidate := range job.Steps {
			if candidate.ID == step[1] {
				found = true
				if !conditionHolds(t, candidate.If, releaseTriggers["call"]) {
					t.Errorf("output %s comes from step %s, which a call skips", name, step[1])
				}
			}
		}
		if !found {
			t.Errorf("output %s reads step %s, which %s does not define", name, step[1], match[1])
		}
	}
	slices.Sort(names)
	if want := []string{"artifact", "sha256sums", "validation"}; !slices.Equal(names, want) {
		t.Errorf("workflow_call outputs = %v, want %v", names, want)
	}

	if got, want := workflow.Jobs["identity"].Outputs["artifact-name"], "${{ steps.release.outputs.artifact-name }}"; got != want {
		t.Errorf("identity artifact-name = %q, want the name the bundle upload uses", got)
	}
	validation := workflow.Jobs["release-validation"]
	for _, step := range validation.Steps {
		if validation.Outputs["result"] == "${{ steps."+step.ID+".outcome }}" && step.Env["QUALIFIED"] == "" {
			t.Errorf("validation output reads step %s, which does not judge the dependencies", step.ID)
		}
	}
}

// The digest names the bundle's SHA256SUMS file itself, so the caller can match
// it against what it publishes.
func TestReleaseCallDigest(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release-artifacts.yml")
	var script string
	for _, step := range workflow.Jobs["bundle"].Steps {
		if step.ID == "digest" {
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("the bundle job has no digest step")
	}

	dir := t.TempDir()
	sums := "1111111111111111111111111111111111111111111111111111111111111111  katlos.raw.zst\n"
	if err := os.MkdirAll(filepath.Join(dir, "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "SHA256SUMS"), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "katlos.raw.zst"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputs := filepath.Join(dir, "output")
	command := exec.Command("bash", "-euo", "pipefail", "-c", script)
	command.Dir = dir
	command.Env = append(os.Environ(), "GITHUB_OUTPUT="+outputs)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("digest step failed: %v\n%s", err, output)
	}

	written, err := os.ReadFile(outputs)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(sums))
	if want := "sha256=" + hex.EncodeToString(digest[:]) + "\n"; string(written) != want {
		t.Errorf("digest output = %q, want %q", written, want)
	}
}

// A called run takes the caller's version whatever event started the caller,
// and refuses to build any commit but the one it was asked for.
func TestReleaseCallIdentity(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release-artifacts.yml")
	var step workflowStep
	for _, candidate := range workflow.Jobs["identity"].Steps {
		if strings.Contains(candidate.Run, "katl-release-artifacts version") {
			step = candidate
		}
	}
	if got, want := step.Env["CALLED_COMMIT"], "${{ inputs.commit }}"; got != want {
		t.Fatalf("identity step CALLED_COMMIT = %q, want %q", got, want)
	}

	for _, tt := range []struct {
		name, event, commit, version string
		wantErr                      string
	}{
		{name: "candidate", event: "workflow_dispatch", commit: calledCommit, version: "2026.12.0-rc.1"},
		{name: "final", event: "workflow_dispatch", commit: calledCommit, version: "2026.12.0"},
		{name: "scheduled caller", event: "schedule", commit: calledCommit, version: "2026.12.0-rc.2"},
		{name: "other commit", event: "workflow_dispatch", commit: "89abcdef0123456789abcdef0123456789abcdef", version: "2026.12.0-rc.1", wantErr: "this run builds " + calledCommit + " from v2026.11.5. Dispatch the Release workflow on the release branch whose head is 89abcdef0123456789abcdef0123456789abcdef."},
		{name: "invalid version", event: "workflow_dispatch", commit: calledCommit, version: "2026.12.0-rc.01", wantErr: "not canonical"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			outputs := filepath.Join(dir, "output")
			command := exec.Command("bash", "-euo", "pipefail", "-c", step.Run)
			command.Dir = repoRoot(t)
			command.Env = append(gittest.Env(os.Environ(), dir), "PREVIOUS_TAG=v2026.11.5",
				"GITHUB_EVENT_NAME="+tt.event, "GITHUB_REF_TYPE=tag", "GITHUB_REF_NAME=v2026.11.5", "MANUAL_VERSION="+tt.version,
				"CALLED_COMMIT="+tt.commit, "GITHUB_OUTPUT="+outputs, "GITHUB_SHA="+calledCommit, "KATL_ARCHITECTURE=x86_64")
			output, err := command.CombinedOutput()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(string(output), tt.wantErr) {
					t.Fatalf("identity step = %v, output %q, want failure containing %q", err, output, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("identity step failed: %v\n%s", err, output)
			}
			written, err := os.ReadFile(outputs)
			if err != nil {
				t.Fatal(err)
			}
			if want := "version=" + tt.version + "\nartifact-name=katl-" + tt.version + "-x86_64-0123456789ab\n"; string(written) != want {
				t.Errorf("identity outputs = %q, want %q", written, want)
			}
		})
	}
}

// A called run's github context is its caller's, so its group must differ from
// any group its caller would take from the same context, or the two would wait
// on each other.
func TestReleaseCallConcurrency(t *testing.T) {
	t.Parallel()
	workflow, _ := readWorkflow(t, "release-artifacts.yml")
	var concurrency struct{ Group string }
	if err := workflow.Concurrency.Decode(&concurrency); err != nil {
		t.Fatal(err)
	}
	group := func(event, ref, runID, commit string) string {
		return expandExpressions(t, concurrency.Group, map[string]string{
			"github.workflow": "wf", "github.event_name": event, "github.ref": ref, "github.run_id": runID, "inputs.commit": commit,
		})
	}

	for name, tc := range map[string]struct{ got, want string }{
		"nightly":  {group("schedule", "refs/heads/main", "2", ""), "wf-nightly"},
		"dispatch": {group("workflow_dispatch", "refs/heads/main", "3", ""), "wf-3"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s group = %q, want %q", name, tc.got, tc.want)
		}
	}

	call := group("workflow_dispatch", "refs/heads/release/2026.12.0", "4", calledCommit)
	for _, caller := range []string{"wf-4", "wf-refs/heads/release/2026.12.0", "wf-release/2026.12.0", "wf-nightly"} {
		if call == caller {
			t.Errorf("called run shares group %q with its caller", call)
		}
	}
	if other := group("workflow_dispatch", "refs/heads/release/2026.12.0", "5", calledCommit); other == call {
		t.Errorf("calls from two runs share group %q", call)
	}

	release, _ := readReleaseWorkflow(t)
	var caller struct{ Group string }
	if err := release.Concurrency.Decode(&caller); err != nil {
		t.Fatal(err)
	}
	ctx := map[string]string{"github.workflow": release.Name, "github.event_name": "workflow_dispatch",
		"github.ref": "refs/heads/release/2026.12.0", "github.run_id": "4", "inputs.commit": calledCommit}
	if got, called := expandExpressions(t, caller.Group, ctx), expandExpressions(t, concurrency.Group, ctx); got == called {
		t.Errorf("Release and its called build share concurrency group %q", got)
	}
}
