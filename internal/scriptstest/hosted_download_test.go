package scriptstest

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/katl-dev/katl/internal/flavour"
	"github.com/katl-dev/katl/internal/workstationtest"
)

var goTestTimeout = regexp.MustCompile(`-timeout (\d+)m\b`)
var directDownload = regexp.MustCompile(`(?m)^[ \t]*gh[ \t]+(run|release)[ \t]+download\b`)

type budgetStep struct {
	Name            string            `yaml:"name"`
	If              string            `yaml:"if"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	Env             map[string]string `yaml:"env"`
	Timeout         int               `yaml:"timeout-minutes"`
	ContinueOnError string            `yaml:"continue-on-error"`
}

type budgetFile struct {
	Jobs map[string]struct {
		Uses    string       `yaml:"uses"`
		Timeout int          `yaml:"timeout-minutes"`
		Steps   []budgetStep `yaml:"steps"`
	} `yaml:"jobs"`
	Runs struct {
		Steps []budgetStep `yaml:"steps"`
	} `yaml:"runs"`
}

func (s budgetStep) label(i int) string {
	switch {
	case s.Name != "":
		return s.Name
	case s.Uses != "":
		return s.Uses
	}
	return "step " + strconv.Itoa(i)
}

// perBundle matches a run script that iterates the extension bundle
// inventory, which the release workflow carries from katl-release
// extension-bundles as EXTENSION_BUNDLES.
var perBundle = regexp.MustCompile(`\.bundles\[\][^\n]*<<< "\$EXTENSION_BUNDLES"`)

// downloadBudget is the longest a step's hosted-download calls may run. A
// step that loops over the extension bundle inventory downloads once per
// bundle, so its worst case grows with the inventory.
func (s budgetStep) downloadBudget() int {
	if !hostedDownloadCall.MatchString(s.Run) {
		return 0
	}
	worst := downloadWorstCase(s.Env)
	if perBundle.MatchString(s.Run) {
		worst *= len(flavour.Supported())
	}
	return worst
}

// budgetViolations reports how a workflow or composite action breaks the time
// budget policy: every artifact download goes through hosted-download, every
// job step has a timeout that fits the job's, go test's own timeout fires
// before its step's and job's, and a cache restore that stalls is a miss.
func budgetViolations(data []byte, compositeDownloads map[string]int) ([]string, error) {
	var file budgetFile
	if err := yaml.Unmarshal(data, &file); err != nil {
		return nil, err
	}

	var violations []string
	common := func(where string, i int, s budgetStep) {
		if strings.HasPrefix(s.Uses, "actions/download-artifact@") {
			violations = append(violations, fmt.Sprintf("%s: %s downloads with %s; use .github/scripts/hosted-download", where, s.label(i), s.Uses))
		}
		if command := strings.TrimSpace(directDownload.FindString(s.Run)); command != "" {
			violations = append(violations, fmt.Sprintf("%s: %s downloads with %s; use .github/scripts/hosted-download", where, s.label(i), command))
		}
		if strings.HasPrefix(s.Uses, "actions/cache/restore@") && s.ContinueOnError != "true" {
			violations = append(violations, fmt.Sprintf("%s: cache restore %s must continue on error so a stall is a miss", where, s.label(i)))
		}
	}
	for i, s := range file.Runs.Steps {
		common("composite", i, s)
	}

	for jobName, job := range file.Jobs {
		where := "job " + jobName
		if job.Uses != "" {
			continue
		}
		if job.Timeout <= 0 {
			violations = append(violations, where+": no timeout-minutes")
		}
		for i, s := range job.Steps {
			label := s.label(i)
			common(where, i, s)
			if s.Timeout <= 0 {
				violations = append(violations, fmt.Sprintf("%s: %s has no timeout-minutes", where, label))
			}
			if strings.HasPrefix(s.Uses, "actions/cache/restore@") && s.Timeout > cacheRestoreMinutes {
				violations = append(violations, fmt.Sprintf("%s: cache restore %s has %d minutes; a restore gets at most %d", where, label, s.Timeout, cacheRestoreMinutes))
			}
			if need := s.downloadBudget() + compositeDownloads[s.Uses]; need > 0 && s.Timeout*60 <= need {
				violations = append(violations, fmt.Sprintf("%s: %s has %d minutes for downloads that may take %d seconds", where, label, s.Timeout, need))
			}
			if m := goTestTimeout.FindStringSubmatch(s.Run); m != nil {
				minutes, _ := strconv.Atoi(m[1])
				if s.Timeout <= minutes {
					violations = append(violations, fmt.Sprintf("%s: %s has %d minutes for go test -timeout %dm", where, label, s.Timeout, minutes))
				}
				if setup := budgetSum(job.Steps[:i]); job.Timeout <= setup+minutes {
					violations = append(violations, fmt.Sprintf("%s: job timeout %d does not exceed setup %d plus go test -timeout %dm", where, job.Timeout, setup, minutes))
				}
			}
		}
		if sum := budgetSum(job.Steps); job.Timeout > 0 && job.Timeout <= sum {
			violations = append(violations, fmt.Sprintf("%s: job timeout %d is not above the step budgets' sum %d", where, job.Timeout, sum))
		}
		if i := checkoutFailureStep(job.Steps); i >= 0 {
			if sum := checkoutFailureSum(job.Steps, i); job.Timeout > 0 && job.Timeout <= sum {
				violations = append(violations, fmt.Sprintf("%s: job timeout %d is not above the checkout failure path's %d", where, job.Timeout, sum))
			}
		}
	}
	return violations, nil
}

const cacheRestoreMinutes = 5

var simpleComparison = regexp.MustCompile(`^(.+?)\s*(==|!=)\s*(.+)$`)

// budgetSum is the longest a run of steps may take when it succeeds. A
// checkout failure step never runs then; checkoutFailureSum bounds the path
// where it does.
func budgetSum(steps []budgetStep) int {
	if i := checkoutFailureStep(steps); i >= 0 {
		steps = slices.Concat(steps[:i], steps[i+1:])
	}
	return exclusiveSum(steps)
}

// checkoutFailureStep is the index of the step that runs only because a
// checkout failed, or -1. Only a condition of exactly failure() with nothing
// but checkouts before it proves that.
func checkoutFailureStep(steps []budgetStep) int {
	i := slices.IndexFunc(steps, func(s budgetStep) bool {
		return !strings.HasPrefix(strings.ToLower(s.Uses), "actions/checkout@")
	})
	if i > 0 && strings.TrimSpace(steps[i].If) == "failure()" {
		return i
	}
	return -1
}

var runsAfterFailure = regexp.MustCompile(`\b(always|failure|cancelled)\(\)`)

// checkoutFailureSum is the longest a job may take when a checkout fails: the
// checkouts, the checkout failure step at i and every later step whose
// condition may let it run after a failure.
func checkoutFailureSum(steps []budgetStep, i int) int {
	path := slices.Clone(steps[:i+1])
	for _, s := range steps[i+1:] {
		if runsAfterFailure.MatchString(s.If) {
			path = append(path, s)
		}
	}
	return exclusiveSum(path)
}

// exclusiveSum adds the budgets of steps that may all run. Steps guarded by
// the two sides of one comparison, such as x == 'a' and x != 'a', never both
// run, so only the larger side counts.
func exclusiveSum(steps []budgetStep) int {
	type sides struct{ equal, unequal int }
	pairs := map[string]*sides{}
	var sum int
	for _, s := range steps {
		sum += s.Timeout
		condition := strings.TrimSpace(s.If)
		condition = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(condition, "${{"), "}}"))
		m := simpleComparison.FindStringSubmatch(condition)
		if m == nil || strings.ContainsAny(m[1]+m[3], "&|!=") {
			continue
		}
		key := strings.TrimSpace(m[1]) + "\x00" + strings.TrimSpace(m[3])
		if pairs[key] == nil {
			pairs[key] = &sides{}
		}
		if m[2] == "==" {
			pairs[key].equal += s.Timeout
		} else {
			pairs[key].unequal += s.Timeout
		}
	}
	for _, p := range pairs {
		sum -= min(p.equal, p.unequal)
	}
	return sum
}

var hostedDownloadCall = regexp.MustCompile(`hosted-download"? (?:--id \S+ )?(artifacts?|release) (\S+) (\S+)`)

// hostedDownload reports what a step asks hosted-download for, with the
// step's environment substituted, so handoff tests can follow an artifact
// from its upload to its consumers.
func hostedDownload(step workflowStep) (kind, subject, dest string, ok bool) {
	m := hostedDownloadCall.FindStringSubmatch(step.Run)
	if m == nil {
		return "", "", "", false
	}
	resolve := func(word string) string {
		word = strings.Trim(word, `"`)
		name := strings.Trim(strings.TrimPrefix(word, "$"), "{}")
		if value, found := step.Env[name]; found && strings.HasPrefix(word, "$") {
			return value
		}
		return word
	}
	return m[1], resolve(m[2]), resolve(m[3]), true
}

// downloadWorstCase is the longest one hosted-download call may run with a
// step's settings: its attempts and backoff share one budget, plus a final
// SIGTERM grace period.
func downloadWorstCase(env map[string]string) int {
	setting := func(name string, fallback int) int {
		if v, err := strconv.Atoi(env[name]); err == nil {
			return v
		}
		return fallback
	}
	return setting("KATL_DOWNLOAD_BUDGET_SECONDS", 1170) + setting("KATL_DOWNLOAD_KILL_AFTER_SECONDS", 5)
}

// queueJobMinutes bounds every job that a pull request or merge group runs,
// with headroom under the merge queue's 120-minute group timeout, so a job's
// own budget names a stall before the queue cancels the whole group.
const queueJobMinutes = 100

// queueTimeoutViolations reports jobs over queueJobMinutes in the workflows
// that pull_request or merge_group start, and in the reusable workflows they
// call. files maps a workflow's file name to its contents.
func queueTimeoutViolations(files map[string][]byte) ([]string, error) {
	type workflow struct {
		On   yaml.Node `yaml:"on"`
		Jobs map[string]struct {
			Uses    string `yaml:"uses"`
			Timeout int    `yaml:"timeout-minutes"`
		} `yaml:"jobs"`
	}
	parsed := map[string]workflow{}
	var pending []string
	for name, data := range files {
		var w workflow
		if err := yaml.Unmarshal(data, &w); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed[name] = w
		var events []string
		switch w.On.Kind {
		case yaml.ScalarNode:
			events = []string{w.On.Value}
		case yaml.SequenceNode:
			for _, n := range w.On.Content {
				events = append(events, n.Value)
			}
		case yaml.MappingNode:
			for i := 0; i < len(w.On.Content); i += 2 {
				events = append(events, w.On.Content[i].Value)
			}
		}
		if slices.Contains(events, "pull_request") || slices.Contains(events, "merge_group") {
			pending = append(pending, name)
		}
	}

	var violations []string
	reached := map[string]bool{}
	for len(pending) > 0 {
		name := pending[0]
		pending = pending[1:]
		if reached[name] {
			continue
		}
		reached[name] = true
		for jobName, job := range parsed[name].Jobs {
			if callee, ok := strings.CutPrefix(job.Uses, "./.github/workflows/"); ok {
				pending = append(pending, callee)
				continue
			}
			if job.Timeout > queueJobMinutes {
				violations = append(violations, fmt.Sprintf("%s job %s: timeout %d exceeds the %d minutes a queued job may take", name, jobName, job.Timeout, queueJobMinutes))
			}
		}
	}
	return violations, nil
}

// TestWorkflowBudgets holds every workflow and composite action to the
// budget policy, so one stalled step cannot consume its job's timeout and
// go test reports a hung scenario before the job is cancelled.
func TestWorkflowBudgets(t *testing.T) {
	t.Parallel()
	t.Run("repository", func(t *testing.T) {
		root := repoRoot(t)
		paths, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
		if err != nil {
			t.Fatal(err)
		}
		actions, err := filepath.Glob(filepath.Join(root, ".github", "actions", "*", "action.yml"))
		if err != nil {
			t.Fatal(err)
		}
		queued := map[string][]byte{}
		for _, path := range paths {
			queued[filepath.Base(path)] = mustReadFile(t, path)
		}
		violations, err := queueTimeoutViolations(queued)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range violations {
			t.Error(v)
		}
		compositeDownloads := map[string]int{}
		for _, path := range actions {
			var action budgetFile
			if err := yaml.Unmarshal(mustReadFile(t, path), &action); err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			rel, _ := filepath.Rel(root, filepath.Dir(path))
			for _, step := range action.Runs.Steps {
				compositeDownloads["./"+rel] += step.downloadBudget()
			}
		}
		paths = append(paths, actions...)
		if len(paths) < 10 {
			t.Fatalf("found only %d workflows and actions", len(paths))
		}
		for _, path := range paths {
			violations, err := budgetViolations(mustReadFile(t, path), compositeDownloads)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			rel, _ := filepath.Rel(root, path)
			for _, v := range violations {
				t.Errorf("%s %s", rel, v)
			}
		}
	})

	budgeted := `jobs:
  build:
    timeout-minutes: 30
    steps:
      - uses: actions/checkout@v7
        timeout-minutes: 5
      - name: Download inputs
        timeout-minutes: 20
        run: .github/scripts/hosted-download artifact inputs _build/import
`
	for _, tc := range []struct {
		name     string
		workflow string
		want     string
	}{
		{"direct download", budgeted + `      - uses: actions/download-artifact@v8
        timeout-minutes: 2
`, "use .github/scripts/hosted-download"},
		{"direct download in a composite action", `runs:
  using: composite
  steps:
    - uses: actions/download-artifact@v8
`, "use .github/scripts/hosted-download"},
		{"direct release download", budgeted + `      - timeout-minutes: 2
        run: |
          if test -d dist; then
            gh release download v1 --pattern SHA256SUMS
          fi
`, "downloads with gh release download; use .github/scripts/hosted-download"},
		{"step without a timeout", budgeted + `      - run: make
`, "step 2 has no timeout-minutes"},
		{"job without a timeout", strings.Replace(budgeted, "    timeout-minutes: 30\n", "", 1), "job build: no timeout-minutes"},
		{"budgets reaching the job timeout", budgeted + `      - run: make
        timeout-minutes: 5
`, "job timeout 30 is not above the step budgets' sum 30"},
		{"go test timeout firing last", strings.Replace(budgeted, "30", "60", 1) + `      - run: go test -timeout 30m ./...
        timeout-minutes: 30
`, "has 30 minutes for go test -timeout 30m"},
		{"go test timeout beyond the job's", strings.Replace(budgeted, "30", "60", 1) + `      - run: go test -timeout 36m ./...
        timeout-minutes: 37
`, "job timeout 60 does not exceed setup 25 plus go test -timeout 36m"},
		{"download step shorter than its budget", strings.Replace(budgeted, "timeout-minutes: 20", "timeout-minutes: 15", 1), "has 15 minutes for downloads that may take 1175 seconds"},
		{"ID download step shorter than its budget", strings.NewReplacer("timeout-minutes: 20", "timeout-minutes: 15", "artifact inputs _build/import", "--id 9 artifact inputs _build/import 7").Replace(budgeted), "has 15 minutes for downloads that may take 1175 seconds"},
		{"inventory download step shorter than its bundles", strings.Replace(budgeted, "run: .github/scripts/hosted-download artifact inputs _build/import", `run: |
          jq -er '.bundles[].name' <<< "$EXTENSION_BUNDLES" |
          while IFS= read -r name; do
            .github/scripts/hosted-download artifact "$name" "artifacts/$name"
          done`, 1), fmt.Sprintf("has 20 minutes for downloads that may take %d seconds", 1175*len(flavour.Supported()))},
		{"cache restore failing the job", budgeted + `      - uses: actions/cache/restore@v6
        timeout-minutes: 5
`, "must continue on error"},
		{"budgets of steps with unrelated conditions", budgeted + `      - run: make
        if: inputs.ref != ''
        timeout-minutes: 3
      - run: make
        if: inputs.mode == 'fast'
        timeout-minutes: 3
`, "job timeout 30 is not above the step budgets' sum 31"},
		{"failure step after a non-checkout step", budgeted + `      - uses: ./a
        if: failure()
        timeout-minutes: 5
`, "job timeout 30 is not above the step budgets' sum 30"},
		{"conditional failure step after a checkout", strings.Replace(budgeted, "      - name: Download inputs", `      - uses: ./a
        if: failure() && inputs.trace
        timeout-minutes: 5
      - name: Download inputs`, 1), "job timeout 30 is not above the step budgets' sum 30"},
		{"always step after a checkout", strings.Replace(budgeted, "      - name: Download inputs", `      - uses: ./a
        if: always()
        timeout-minutes: 5
      - name: Download inputs`, 1), "job timeout 30 is not above the step budgets' sum 30"},
		{"checkout failure path reaching the job timeout", strings.NewReplacer("timeout-minutes: 30", "timeout-minutes: 40", "      - name: Download inputs", `      - uses: ./a
        if: failure()
        timeout-minutes: 30
      - name: Download inputs`).Replace(budgeted) + `      - uses: ./b
        if: always() && inputs.report
        timeout-minutes: 5
`, "job timeout 40 is not above the checkout failure path's 40"},
		{"cache restore over its budget", strings.Replace(budgeted, "30", "60", 1) + `      - uses: actions/cache/restore@v6
        timeout-minutes: 10
        continue-on-error: true
`, "has 10 minutes; a restore gets at most 5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := budgetViolations([]byte(tc.workflow), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(violations, func(v string) bool { return strings.Contains(v, tc.want) }) {
				t.Errorf("violations %q; want one containing %q", violations, tc.want)
			}
		})
	}

	t.Run("composite download exceeds its caller's budget", func(t *testing.T) {
		workflow := `jobs:
  build:
    timeout-minutes: 30
    steps:
      - uses: ./.github/actions/combine
        timeout-minutes: 11
`
		violations, err := budgetViolations([]byte(workflow), map[string]int{"./.github/actions/combine": 1185})
		if err != nil {
			t.Fatal(err)
		}
		want := "job build: ./.github/actions/combine has 11 minutes for downloads that may take 1185 seconds"
		if !slices.Equal(violations, []string{want}) {
			t.Errorf("violations %q, want %q", violations, want)
		}
	})

	t.Run("queued jobs", func(t *testing.T) {
		long := `
jobs:
  build:
    timeout-minutes: 110
    steps: []
`
		violations, err := queueTimeoutViolations(map[string][]byte{
			"ci.yml":      []byte("on: [merge_group]\njobs:\n  call:\n    uses: ./.github/workflows/lanes.yml\n"),
			"lanes.yml":   []byte("on: workflow_call" + long),
			"nightly.yml": []byte("on:\n  schedule:\n    - cron: '0 3 * * *'" + long),
			"pr.yml":      []byte("on:\n  pull_request:" + long),
		})
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(violations)
		want := []string{
			"lanes.yml job build: timeout 110 exceeds the 100 minutes a queued job may take",
			"pr.yml job build: timeout 110 exceeds the 100 minutes a queued job may take",
		}
		if !slices.Equal(violations, want) {
			t.Errorf("violations %q; want the called lane and the pull request job, not the nightly one", violations)
		}
	})

	t.Run("complementary steps count once", func(t *testing.T) {
		workflow := budgeted + `      - uses: ./a
        if: inputs.ref != ''
        timeout-minutes: 4
      - uses: ./b
        if: ${{ inputs.ref == '' }}
        timeout-minutes: 3
`
		violations, err := budgetViolations([]byte(workflow), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(violations) != 0 {
			t.Errorf("violations %q; want none, since only one of the 4- and 3-minute steps runs", violations)
		}
	})

	t.Run("checkout failure step stays off the success path", func(t *testing.T) {
		workflow := strings.Replace(budgeted, "      - name: Download inputs", `      - uses: actions/checkout@v7
        timeout-minutes: 2
      - uses: ./a
        if: failure()
        timeout-minutes: 10
      - name: Download inputs`, 1)
		violations, err := budgetViolations([]byte(workflow), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(violations) != 0 {
			t.Errorf("violations %q; want none, since the 10-minute step runs only after a failed checkout", violations)
		}
	})

	t.Run("compliant", func(t *testing.T) {
		workflow := strings.Replace(budgeted, "30", "40", 1) + `      - uses: actions/cache/restore@v6
        timeout-minutes: 5
        continue-on-error: true
      - name: Download a small input
        timeout-minutes: 5
        env:
          KATL_DOWNLOAD_BUDGET_SECONDS: 270
        run: .github/scripts/hosted-download artifact lock _build/lock
  call:
    uses: ./.github/workflows/other.yml
`
		violations, err := budgetViolations([]byte(workflow), nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(violations) != 0 {
			t.Errorf("violations %q; want none", violations)
		}
	})
}

// fakeArtifact is one artifact of the fake run that downloadWorld serves.
type fakeArtifact struct {
	ID      int
	Name    string
	Created string
	Expired bool
	Files   map[string]string
	// Digest replaces the archive's digest in the listing.
	Digest string
}

// downloadWorld is a directory holding a fake gh and what it serves:
// listing.json lists the run's artifacts in the given order, meta-<id>.json
// and zip-<id>.zip describe each one, and publish adds a release. The fake
// honors a Range header as GitHub does. Every transfer, of an archive or a
// release asset, behaves as the next line of its plan says; plan-<id>, when
// present, plans the transfers of one ID, so concurrent transfers stay
// deterministic. From the requested offset, "ok" sends the rest, "partial"
// sends a fragment and fails, "truncated" sends a fragment and succeeds,
// "dropped" sends the rest and then fails, "corrupt" sends the rest with its
// first byte changed, "corrupt-partial" sends a changed fragment and fails,
// "slow N" drips half of the file over N seconds by the clock and then sends
// the rest, "trickle N" drips single bytes for as long, "stall" hangs, and
// "stalled-partial" hangs after writing a fragment. "deaf" also ignores
// SIGTERM, so only SIGKILL ends it. "whole" ignores the range. "error" answers
// HTTP 500 with a body, and "gone" answers HTTP 410.
//
// The fake gh is one that reads a text-like body to its end before writing it,
// so without --allow-escape-sequences a ranged request delivers nothing. The
// file old-gh makes it one that predates the flag, and no-ranges makes every
// ranged request deliver nothing whatever its flags.
type downloadWorld struct {
	dir string
}

// digestOf is the digest GitHub reports for content, unless the fake
// overrides it with another value or "none" for no digest at all.
func digestOf(content []byte, override string) any {
	switch override {
	case "":
		return fmt.Sprintf("sha256:%x", sha256.Sum256(content))
	case "none":
		return nil
	}
	return override
}

func newDownloadWorld(t *testing.T, run int, artifacts ...fakeArtifact) downloadWorld {
	t.Helper()
	dir := t.TempDir()
	bin := mkdirAll(t, filepath.Join(dir, "bin"))
	var listing []map[string]any
	for _, a := range artifacts {
		created := a.Created
		if created == "" {
			created = "2026-11-28T00:00:00Z"
		}
		archive := filepath.Join(dir, fmt.Sprintf("zip-%d.zip", a.ID))
		writeZip(t, archive, a.Files)
		data := mustReadFile(t, archive)
		entry := map[string]any{"id": a.ID, "name": a.Name, "size_in_bytes": len(data), "digest": digestOf(data, a.Digest), "created_at": created, "expired": a.Expired, "workflow_run": map[string]any{"id": run}}
		listing = append(listing, entry)
		metadata, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		writeArtifact(t, dir, fmt.Sprintf("meta-%d.json", a.ID), string(metadata))
	}
	data, err := json.Marshal(map[string]any{"total_count": len(listing), "artifacts": listing})
	if err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, dir, "listing.json", string(data))
	writeFakeExecutable(t, bin, "gh", `state=`+dir+`
if [[ "$*" == "api --help" ]]; then
    [[ -e "$state/old-gh" ]] || echo '      --allow-escape-sequences   Allow printing terminal escape sequences'
    exit 0
fi
printf '%s\n' "$*" >> "$state/calls"
verbatim=
if [[ " $* " == *" --allow-escape-sequences "* ]]; then
    if [[ -e "$state/old-gh" ]]; then
        echo 'unknown flag: --allow-escape-sequences' >&2
        exit 1
    fi
    verbatim=1
fi
offset=0
for arg in "$@"; do
    if [[ "$arg" == "Range: bytes="* ]]; then
        offset=${arg#Range: bytes=}
        offset=${offset%-}
    fi
done
endpoint=${!#}
# transfer sends one file as the plan says.
transfer() {
    local id=$1 file=$2 plan n op
    if [[ -e "$state/plan-$id" ]]; then
        plan=$state/plan-$id
        n=$(grep -cE "(/$id/zip|/releases/assets/$id)\$" "$state/calls")
    else
        plan=$state/plan
        n=$(grep -cE '/zip$|/releases/assets/[0-9]+$' "$state/calls")
    fi
    op=$(sed -n "${n}p" "$plan")
    if ((offset >= $(stat -c %s "$file"))); then
        echo '<Error>InvalidRange</Error>'
        echo 'gh: HTTP 416' >&2
        exit 1
    fi
    if ((offset > 0)) && [[ -e "$state/no-ranges" || (! -e "$state/old-gh" && -z "$verbatim") ]]; then
        exec sleep 60
    fi
    rest() { tail -c +"$((offset + 1))" "$file"; }
    fragment() { rest | head -c 20; }
    changed() { printf '\001'; tail -c +"$((offset + 2))" "$file"; }
    case "$op" in
        ok) rest ;;
        slow\ * | trickle\ *)
            # The clock, not a count of sleeps, ends the drip, so a loaded
            # host sends fewer bytes in the same time rather than taking
            # longer than the budgets the plan was written for.
            local now=${EPOCHREALTIME//[!0-9]/} sent=0
            local seconds=${op#* } drip=1
            local end=$((now + seconds * 1000000))
            if [[ "$op" == slow* ]]; then
                drip=$(($(stat -c %s "$file") / (4 * seconds)))
                ((drip > 0)) || drip=1
            fi
            while ((now < end)); do
                dd if="$file" bs=1 skip="$((offset + sent))" count="$drip" status=none
                sent=$((sent + drip))
                sleep 0.5
                now=${EPOCHREALTIME//[!0-9]/}
            done
            tail -c +"$((offset + sent + 1))" "$file" ;;
        stalled-partial) fragment; exec sleep 60 ;;
        partial) fragment; echo 'unexpected EOF' >&2; exit 1 ;;
        truncated) fragment ;;
        dropped) rest; echo 'unexpected EOF' >&2; exit 1 ;;
        corrupt) changed ;;
        corrupt-partial) changed | head -c 20; echo 'unexpected EOF' >&2; exit 1 ;;
        whole) cat "$file" ;;
        stall) exec sleep 60 ;;
        deaf) trap '' TERM; fragment; sleep 60 ;;
        error) echo '<Error>InternalError</Error>'; echo 'gh: Server Error (HTTP 500)' >&2; exit 1 ;;
        gone) echo 'gh: Gone (HTTP 410)' >&2; exit 1 ;;
        *) echo "fake gh: no plan for transfer $n of $id" >&2; exit 3 ;;
    esac
}
case "$endpoint" in
    */runs/*/artifacts*) cat "$state/listing.json" ;;
    */zip)
        id=${endpoint%/zip}
        id=${id##*/}
        transfer "$id" "$state/zip-$id.zip" ;;
    */releases/tags/*)
        if [[ ! -e "$state/release-${endpoint##*/}.json" ]]; then
            echo 'gh: Not Found (HTTP 404)' >&2
            exit 1
        fi
        cat "$state/release-${endpoint##*/}.json" ;;
    */releases/5/assets\?*)
        # Without --paginate, gh returns the first page alone.
        if [[ " $* " == *" --paginate "* ]]; then
            cat "$state/assets.json"
        else
            head -n 1 "$state/assets.json"
        fi ;;
    */releases/assets/*) transfer "${endpoint##*/}" "$state/asset-${endpoint##*/}" ;;
    *)
        id=${endpoint##*/}
        if [[ ! -e "$state/meta-$id.json" ]]; then
            echo 'gh: Not Found (HTTP 404)' >&2
            exit 1
        fi
        cat "$state/meta-$id.json" ;;
esac
`)
	return downloadWorld{dir: dir}
}

// fakeAsset is one asset of the release that downloadWorld publishes.
type fakeAsset struct {
	ID      int
	Name    string
	Content string
	Digest  string
}

// publish adds release tag with the assets, listed one per page as a
// paginated listing arrives.
func (w downloadWorld) publish(t *testing.T, tag string, assets ...fakeAsset) {
	t.Helper()
	writeArtifact(t, w.dir, "release-"+tag+".json", `{"id": 5}`)
	var pages strings.Builder
	for _, a := range assets {
		writeArtifact(t, w.dir, fmt.Sprintf("asset-%d", a.ID), a.Content)
		page, err := json.Marshal([]map[string]any{{"id": a.ID, "name": a.Name, "size": len(a.Content), "digest": digestOf([]byte(a.Content), a.Digest)}})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&pages, "%s\n", page)
	}
	writeArtifact(t, w.dir, "assets.json", pages.String())
}

// run executes hosted-download with two attempts and a two-second stall
// window.
func (w downloadWorld) run(t *testing.T, plan []string, args ...string) (string, error) {
	t.Helper()
	return w.runWith(t, nil, plan, args...)
}

// runWith is run with settings that override the world's.
func (w downloadWorld) runWith(t *testing.T, env, plan []string, args ...string) (string, error) {
	t.Helper()
	writeArtifact(t, w.dir, "plan", strings.Join(plan, "\n")+"\n")
	cmd := exec.Command(filepath.Join(repoRoot(t), ".github", "scripts", "hosted-download"), args...)
	cmd.Dir = w.dir
	cmd.Env = w.env(env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stderr.String(), err
}

// env is the environment of a job in run 42 that downloads from the world.
func (w downloadWorld) env(extra ...string) []string {
	return append(append(os.Environ(),
		"PATH="+filepath.Join(w.dir, "bin")+":"+os.Getenv("PATH"),
		"GITHUB_ACTIONS=true",
		"GITHUB_REPOSITORY=katl-dev/katl",
		"GITHUB_RUN_ID=42",
		"KATL_DOWNLOAD_ATTEMPTS=2",
		"KATL_DOWNLOAD_STALL_SECONDS=2",
		"KATL_DOWNLOAD_BUDGET_SECONDS=12",
		"KATL_DOWNLOAD_KILL_AFTER_SECONDS=1",
		"KATL_DOWNLOAD_BACKOFF_SECONDS=0",
	), extra...)
}

func (w downloadWorld) calls(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(w.dir, "calls"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// transfers returns the gh calls that asked for the bytes of one archive or
// asset, with the offset each one resumed from.
func (w downloadWorld) transfers(t *testing.T, id int) []int {
	t.Helper()
	var offsets []int
	for _, call := range strings.Split(w.calls(t), "\n") {
		if !strings.HasSuffix(call, fmt.Sprintf("/%d/zip", id)) && !strings.HasSuffix(call, fmt.Sprintf("/releases/assets/%d", id)) {
			continue
		}
		offset := 0
		if _, after, found := strings.Cut(call, "Range: bytes="); found {
			if _, err := fmt.Sscanf(after, "%d-", &offset); err != nil {
				t.Fatalf("range in %q: %v", call, err)
			}
		}
		offsets = append(offsets, offset)
	}
	return offsets
}

// fetches counts the archive downloads gh was asked for.
func (w downloadWorld) fetches(t *testing.T) int {
	t.Helper()
	return strings.Count(w.calls(t), "/zip\n")
}

// delivered checks the files under DEST and that no staging is left.
func (w downloadWorld) delivered(t *testing.T, dest string, want map[string]string) {
	t.Helper()
	for path, content := range want {
		if got := string(mustReadFile(t, filepath.Join(w.dir, dest, path))); got != content {
			t.Errorf("%s/%s = %q, want %q", dest, path, got, content)
		}
	}
	if siblings, _ := filepath.Glob(filepath.Join(w.dir, dest+".*")); len(siblings) != 0 {
		t.Errorf("staging directories left behind: %v", siblings)
	}
}

// undelivered checks that a failed download left neither DEST nor staging.
func (w downloadWorld) undelivered(t *testing.T, dest string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(w.dir, dest)); !os.IsNotExist(err) {
		t.Errorf("failed download left a destination: %v", err)
	}
	if siblings, _ := filepath.Glob(filepath.Join(w.dir, dest+".*")); len(siblings) != 0 {
		t.Errorf("staging directories left behind: %v", siblings)
	}
}

var completeFiles = map[string]string{"payload": "complete", "sub/new": "new"}

func TestHostedDownloadProgress(t *testing.T) {
	inputs := fakeArtifact{ID: 99, Name: "inputs-abc", Files: completeFiles}

	t.Run("keeps a progressing transfer beyond the old attempt limit", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		// The transfer lasts twice the stall window, with a budget it fits in
		// even on a loaded host.
		log, err := w.runWith(t, []string{"KATL_DOWNLOAD_BUDGET_SECONDS=60"}, []string{"slow 4", "slow 4"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, log)
		}
		w.delivered(t, "out", completeFiles)
		if n := w.fetches(t); n != 1 {
			t.Errorf("fetched the progressing archive %d times, want one", n)
		}
	})

	t.Run("aborts stalled progress and resumes within the overall budget", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		log, err := w.run(t, []string{"stalled-partial", "ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, log)
		}
		w.delivered(t, "out", completeFiles)
		if !strings.Contains(log, "received 20 bytes in 2s, too slow") || !strings.Contains(log, "20 bytes transferred") {
			t.Errorf("missing stalled-transfer diagnostics:\n%s", log)
		}
		if got := w.transfers(t, 99); !slices.Equal(got, []int{0, 20}) {
			t.Errorf("transfers started at %v; want the second to resume at byte 20", got)
		}
	})

	// Bytes keep arriving, but far too slowly to finish within the budget, so
	// waiting for them would leave no time to try another connection.
	t.Run("resumes a trickling transfer on a new connection", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		log, err := w.run(t, []string{"trickle 30", "ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, log)
		}
		w.delivered(t, "out", completeFiles)
		if got := w.transfers(t, 99); len(got) != 2 || got[0] != 0 || got[1] == 0 {
			t.Errorf("transfers started at %v; want a second that keeps the first one's bytes", got)
		}
	})

	// A steady rate well above idle that still cannot deliver the file in the
	// budget: waiting for it spends the whole budget on one connection.
	t.Run("resumes a steady slow transfer on a new connection", func(t *testing.T) {
		content := strings.Repeat("0123456789", 600)
		w := newDownloadWorld(t, 42)
		w.publish(t, "v1.0.0", fakeAsset{ID: 70, Name: "image.raw", Content: content})
		// Half the file takes 15 seconds, against a budget of 12 for all of it.
		log, err := w.run(t, []string{"slow 15", "ok"}, "release", "v1.0.0", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, log)
		}
		w.delivered(t, "out", map[string]string{"image.raw": content})
		if got := w.transfers(t, 70); len(got) != 2 || got[0] != 0 || got[1] == 0 {
			t.Errorf("transfers started at %v; want a second that keeps the first one's bytes", got)
		}
		if !strings.Contains(log, "too slow for the ") {
			t.Errorf("the abandoned attempt is not reported as too slow:\n%s", log)
		}
	})

	t.Run("retries only the failed archive", func(t *testing.T) {
		lts := fakeArtifact{ID: 100, Name: "inputs-lts", Files: completeFiles}
		w := newDownloadWorld(t, 42, inputs, lts)
		log, err := w.run(t, []string{"ok", "partial", "ok", "ok"}, "artifacts", "inputs-*", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, log)
		}
		w.delivered(t, "out", map[string]string{"inputs-abc/payload": "complete", "inputs-lts/payload": "complete"})
		calls := w.calls(t)
		if first, second := strings.Count(calls, "/99/zip\n"), strings.Count(calls, "/100/zip\n"); first != 1 || second != 2 {
			t.Errorf("fetched the first archive %d times and second %d times, want one and two", first, second)
		}
	})

	t.Run("bounds a progressing batch with one overall budget", func(t *testing.T) {
		lts := fakeArtifact{ID: 100, Name: "inputs-lts", Files: completeFiles}
		w := newDownloadWorld(t, 42, inputs, lts)
		// The budget ends in its last whole second, and an attempt's limit
		// rounds up to the next one, so it ends 11 to 13 seconds in. The first
		// archive leaves a loaded host more than five seconds to finish. The
		// second would fit a fresh budget of its own but never what is left,
		// since a loaded host only delays its end beyond 14 seconds.
		writeArtifact(t, w.dir, "plan", "slow 5\nslow 9\n")
		log, err := runStepIn(w, `"$DOWNLOAD" artifacts "inputs-*" out`,
			"DOWNLOAD="+filepath.Join(repoRoot(t), ".github", "scripts", "hosted-download"),
			"KATL_DOWNLOAD_BUDGET_SECONDS=12",
			// Only the budget may end a transfer here.
			"KATL_DOWNLOAD_STALL_SECONDS=20")
		if err == nil || !strings.Contains(string(log), "overall time budget exhausted") {
			t.Fatalf("expected the overall budget to abort the batch: %v\n%s", err, log)
		}
		w.undelivered(t, "out")
		if n := w.fetches(t); n != 2 {
			t.Errorf("fetched %d archives, want one attempt per archive before the budget ran out", n)
		}
	})
}

// oneFileDownload is a download of a single file, of either kind.
type oneFileDownload struct {
	kind  string
	id    int
	args  []string
	files map[string]string
	world func(t *testing.T, digest string) downloadWorld
}

func oneFileDownloads() []oneFileDownload {
	const asset = "an image that stays incomplete after three fragments of twenty bytes each"
	return []oneFileDownload{
		{
			kind: "artifact", id: 99, args: []string{"artifact", "inputs-abc", "out"}, files: completeFiles,
			world: func(t *testing.T, digest string) downloadWorld {
				return newDownloadWorld(t, 42, fakeArtifact{ID: 99, Name: "inputs-abc", Files: completeFiles, Digest: digest})
			},
		},
		{
			kind: "release", id: 70, args: []string{"release", "v1.0.0", "out"}, files: map[string]string{"image.raw": asset},
			world: func(t *testing.T, digest string) downloadWorld {
				w := newDownloadWorld(t, 42)
				w.publish(t, "v1.0.0", fakeAsset{ID: 70, Name: "image.raw", Content: asset, Digest: digest})
				return w
			},
		},
	}
}

// TestHostedDownloadResume holds both kinds of download to the digest GitHub
// reports: a broken transfer resumes where it stopped, and bytes that do not
// verify are discarded and fetched again rather than delivered.
func TestHostedDownloadResume(t *testing.T) {
	workstationtest.Tool(t, "unzip")
	for _, download := range oneFileDownloads() {
		t.Run(download.kind, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				plan    []string
				offsets []int
				failure string
			}{
				{name: "resumes a broken transfer", plan: []string{"partial", "ok"}, offsets: []int{0, 20}},
				{name: "keeps what a stalled resume added", plan: []string{"partial", "stalled-partial", "ok"}, offsets: []int{0, 20, 40}},
				{name: "keeps every byte of a transfer that broke at its end", plan: []string{"dropped"}, offsets: []int{0}},
				{name: "fetches corrupt bytes again", plan: []string{"corrupt", "ok"}, offsets: []int{0, 0}},
				{name: "discards a corrupt fragment once it is complete", plan: []string{"corrupt-partial", "ok", "ok"}, offsets: []int{0, 20, 0}},
				{name: "keeps an error response out of the file", plan: []string{"partial", "error", "ok"}, offsets: []int{0, 20, 20}},
				{name: "starts over after an ignored range", plan: []string{"partial", "whole", "ok"}, offsets: []int{0, 20, 0}},
				{name: "never delivers corrupt bytes", plan: []string{"corrupt", "corrupt", "corrupt"}, offsets: []int{0, 0, 0}, failure: "digest mismatch"},
				{name: "never delivers a short file", plan: []string{"truncated", "truncated", "truncated"}, offsets: []int{0, 20, 40}, failure: "received "},
			} {
				t.Run(tc.name, func(t *testing.T) {
					w := download.world(t, "")
					stderr, err := w.runWith(t, []string{"KATL_DOWNLOAD_ATTEMPTS=3"}, tc.plan, download.args...)
					if got := w.transfers(t, download.id); !slices.Equal(got, tc.offsets) {
						t.Errorf("transfers started at %v, want %v\n%s", got, tc.offsets, stderr)
					}
					if tc.failure == "" {
						if err != nil {
							t.Fatalf("download failed: %v\n%s", err, stderr)
						}
						w.delivered(t, "out", download.files)
						return
					}
					if err == nil || !strings.Contains(stderr, tc.failure) {
						t.Fatalf("want a failure reporting %q: %v\n%s", tc.failure, err, stderr)
					}
					w.undelivered(t, "out")
				})
			}

			t.Run("refuses a file it cannot verify", func(t *testing.T) {
				for _, digest := range []string{"none", "md5:0123456789abcdef0123456789abcdef"} {
					w := download.world(t, digest)
					stderr, err := w.run(t, []string{"ok", "ok"}, download.args...)
					if err == nil || !strings.Contains(stderr, "::error") || !strings.Contains(stderr, "reports no sha256 digest") {
						t.Fatalf("digest %s: want an error annotation about the digest: %v\n%s", digest, err, stderr)
					}
					if got := w.transfers(t, download.id); len(got) != 0 {
						t.Errorf("digest %s: transferred a file it cannot verify: %v", digest, got)
					}
					w.undelivered(t, "out")
				}
			})
		})
	}
}

// TestHostedDownloadRelease covers a release's several assets, which transfer
// concurrently.
func TestHostedDownloadRelease(t *testing.T) {
	// assets returns n assets with IDs from 70, each long enough to drip.
	assets := func(n int) []fakeAsset {
		var list []fakeAsset
		for i := range n {
			list = append(list, fakeAsset{ID: 70 + i, Name: fmt.Sprintf("asset-%d.raw", i), Content: fmt.Sprintf("content of asset %d", i)})
		}
		return list
	}
	args := []string{"release", "v1.0.0", "out"}

	t.Run("delivers every asset of every listing page", func(t *testing.T) {
		w := newDownloadWorld(t, 42)
		published := assets(7)
		w.publish(t, "v1.0.0", published...)
		stderr, err := w.run(t, slices.Repeat([]string{"ok"}, len(published)), args...)
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		want := map[string]string{}
		for _, a := range published {
			want[a.Name] = a.Content
		}
		w.delivered(t, "out", want)
		if entries, err := os.ReadDir(filepath.Join(w.dir, "out")); err != nil || len(entries) != len(want) {
			t.Errorf("delivered %v (%v), want the %d assets alone", entries, err, len(want))
		}
	})

	t.Run("fetches only the assets that match", func(t *testing.T) {
		w := newDownloadWorld(t, 42)
		w.publish(t, "v1.0.0",
			fakeAsset{ID: 70, Name: "a.sha256", Content: "sum a"},
			fakeAsset{ID: 71, Name: "b.json", Content: "{}"},
			fakeAsset{ID: 72, Name: "c.sha256", Content: "sum c"})
		stderr, err := w.run(t, []string{"ok", "ok", "ok"}, append(args, "*.sha256")...)
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", map[string]string{"a.sha256": "sum a", "c.sha256": "sum c"})
		if _, err := os.Stat(filepath.Join(w.dir, "out", "b.json")); !os.IsNotExist(err) {
			t.Errorf("delivered an asset the pattern does not match: %v", err)
		}
		if got := w.transfers(t, 71); len(got) != 0 {
			t.Errorf("fetched an asset the pattern does not match: %v", got)
		}
	})

	t.Run("fails without the release or a matching asset", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"release", "v1.0.0", "out", "SHA256SUMS"}, "release v1.0.0 has no asset matching SHA256SUMS"},
			{[]string{"release", "v9.9.9", "out"}, "HTTP 404"},
		} {
			w := newDownloadWorld(t, 42)
			w.publish(t, "v1.0.0", assets(1)...)
			stderr, err := w.run(t, []string{"ok"}, tc.args...)
			if err == nil || !strings.Contains(stderr, tc.want) {
				t.Fatalf("%v: want a failure reporting %q: %v\n%s", tc.args, tc.want, err, stderr)
			}
			w.undelivered(t, "out")
		}
	})

	t.Run("refuses a name that leaves the destination", func(t *testing.T) {
		for _, name := range []string{"../escape", "..", "sub/asset"} {
			w := newDownloadWorld(t, 42)
			w.publish(t, "v1.0.0", fakeAsset{ID: 70, Name: name, Content: "outside"})
			stderr, err := w.run(t, []string{"ok"}, args...)
			if err == nil || !strings.Contains(stderr, "invalid asset name") {
				t.Fatalf("%s: want the name refused: %v\n%s", name, err, stderr)
			}
			if got := w.transfers(t, 70); len(got) != 0 {
				t.Errorf("%s: fetched the asset: %v", name, got)
			}
			if _, err := os.Stat(filepath.Join(w.dir, "escape")); !os.IsNotExist(err) {
				t.Errorf("%s: wrote outside the destination: %v", name, err)
			}
			w.undelivered(t, "out")
		}
	})

	t.Run("delivers nothing when one asset fails", func(t *testing.T) {
		w := newDownloadWorld(t, 42)
		w.publish(t, "v1.0.0", assets(3)...)
		writeArtifact(t, w.dir, "plan-70", "ok\n")
		writeArtifact(t, w.dir, "plan-71", "corrupt\ncorrupt\n")
		writeArtifact(t, w.dir, "plan-72", "ok\n")
		stderr, err := w.run(t, nil, args...)
		if err == nil || !strings.Contains(stderr, "digest mismatch") {
			t.Fatalf("want the corrupt asset to fail the download: %v\n%s", err, stderr)
		}
		w.undelivered(t, "out")
	})

	t.Run("starts no further transfer after a failure", func(t *testing.T) {
		w := newDownloadWorld(t, 42)
		w.publish(t, "v1.0.0", assets(7)...)
		writeArtifact(t, w.dir, "plan-70", "gone\n")
		for id := 71; id < 77; id++ {
			writeArtifact(t, w.dir, fmt.Sprintf("plan-%d", id), "slow 4\n")
		}
		// A stall window the plans cannot reach, so a loaded host does not
		// abandon one of them as too slow.
		stderr, err := w.runWith(t, []string{"KATL_DOWNLOAD_STALL_SECONDS=20"}, nil, args...)
		if err == nil || !strings.Contains(stderr, "asset 70 is missing or has expired") {
			t.Fatalf("want the missing asset to fail the download: %v\n%s", err, stderr)
		}
		for _, id := range []int{75, 76} {
			if got := w.transfers(t, id); len(got) != 0 {
				t.Errorf("started asset %d after the failure: %v", id, got)
			}
		}
		w.undelivered(t, "out")
	})

	t.Run("bounds every asset with one overall budget", func(t *testing.T) {
		w := newDownloadWorld(t, 42)
		w.publish(t, "v1.0.0", assets(6)...)
		stderr, err := w.runWith(t, []string{"KATL_DOWNLOAD_BUDGET_SECONDS=4", "KATL_DOWNLOAD_STALL_SECONDS=20"}, slices.Repeat([]string{"slow 4"}, 6), args...)
		if err == nil || !strings.Contains(stderr, "overall time budget exhausted") {
			t.Fatalf("expected the overall budget to abort the release: %v\n%s", err, stderr)
		}
		w.undelivered(t, "out")
	})
}

func TestHostedDownload(t *testing.T) {
	inputs := fakeArtifact{ID: 99, Name: "inputs-abc", Files: completeFiles}

	t.Run("starts over when a resume receives nothing", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		writeArtifact(t, w.dir, "no-ranges", "")
		stderr, err := w.runWith(t, []string{"KATL_DOWNLOAD_ATTEMPTS=3"}, []string{"partial", "ok", "ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", completeFiles)
		if got := w.transfers(t, 99); !slices.Equal(got, []int{0, 20, 0}) {
			t.Errorf("transfers started at %v, want a resume and then the whole file\n%s", got, stderr)
		}
		if !strings.Contains(stderr, "at byte 20 received nothing; starting over") {
			t.Errorf("starting over is not explained:\n%s", stderr)
		}
	})

	t.Run("resumes with a gh that predates the escape flag", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		writeArtifact(t, w.dir, "old-gh", "")
		stderr, err := w.run(t, []string{"partial", "ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", completeFiles)
		if got := w.transfers(t, 99); !slices.Equal(got, []int{0, 20}) {
			t.Errorf("transfers started at %v, want the second to resume at byte 20\n%s", got, stderr)
		}
	})

	t.Run("resumes after a killed attempt", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		stderr, err := w.run(t, []string{"deaf", "ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", completeFiles)
	})

	t.Run("gives up within its attempt budget", func(t *testing.T) {
		w := newDownloadWorld(t, 7, inputs)
		started := time.Now()
		stderr, err := w.run(t, []string{"stall", "stall", "ok"}, "artifact", "inputs-abc", "out", "7")
		if err == nil {
			t.Fatalf("download succeeded after exhausting its attempts:\n%s", stderr)
		}
		if elapsed := time.Since(started); elapsed > 20*time.Second {
			t.Errorf("two stalled attempts took %s", elapsed)
		}
		if !strings.Contains(stderr, "::error title=Download::hosted-download: artifact inputs-abc (ID 99, size ") ||
			!strings.Contains(stderr, "bytes) from run 7: attempt 2/2 stalled for 2s; giving up") {
			t.Errorf("failure does not name the artifact and the reason in an error annotation:\n%s", stderr)
		}
		w.undelivered(t, "out")
		if n := w.fetches(t); n != 2 {
			t.Errorf("fetched the archive %d times; want KATL_DOWNLOAD_ATTEMPTS=2", n)
		}
	})

	t.Run("rejects a truncated archive", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		stderr, err := w.run(t, []string{"truncated", "truncated"}, "artifact", "inputs-abc", "out")
		if err == nil {
			t.Fatalf("download accepted a truncated archive:\n%s", stderr)
		}
		w.undelivered(t, "out")
		if n := w.fetches(t); n != 2 {
			t.Errorf("fetched the archive %d times; a truncated archive is retried", n)
		}
	})

	t.Run("merges into an existing destination", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		writeArtifact(t, mkdirAll(t, filepath.Join(w.dir, "out", "sub")), "old", "kept")
		writeArtifact(t, filepath.Join(w.dir, "out"), "earlier", "kept")
		stderr, err := w.run(t, []string{"ok"}, "artifact", "inputs-abc", "out")
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", map[string]string{"earlier": "kept", "sub/old": "kept", "payload": "complete", "sub/new": "new"})
	})

	t.Run("refuses to replace an existing file", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		writeArtifact(t, mkdirAll(t, filepath.Join(w.dir, "out")), "payload", "earlier")
		stderr, err := w.run(t, []string{"ok"}, "artifact", "inputs-abc", "out")
		if err == nil {
			t.Fatalf("download replaced an existing file:\n%s", stderr)
		}
		if !strings.Contains(stderr, "::error") || !strings.Contains(stderr, "out/payload") {
			t.Errorf("failure does not name the colliding path in an error annotation:\n%s", stderr)
		}
		if got := string(mustReadFile(t, filepath.Join(w.dir, "out", "payload"))); got != "earlier" {
			t.Errorf("payload = %q, want the earlier file", got)
		}
		if _, err := os.Stat(filepath.Join(w.dir, "out", "sub")); !os.IsNotExist(err) {
			t.Errorf("a refused download merged part of its files: %v", err)
		}
	})

	t.Run("asks gh for the named subject", func(t *testing.T) {
		for _, tc := range []struct {
			args []string
			want []string
		}{
			{[]string{"artifact", "inputs-abc", "out"}, []string{"api --paginate repos/katl-dev/katl/actions/runs/42/artifacts?per_page=100", "api --allow-escape-sequences repos/katl-dev/katl/actions/artifacts/99/zip"}},
			{[]string{"artifact", "inputs-abc", "out", "7"}, []string{"api --paginate repos/katl-dev/katl/actions/runs/7/artifacts?per_page=100", "api --allow-escape-sequences repos/katl-dev/katl/actions/artifacts/99/zip"}},
			{[]string{"release", "v1.0.0", "out"}, []string{
				"api repos/katl-dev/katl/releases/tags/v1.0.0\n",
				"api --paginate repos/katl-dev/katl/releases/5/assets?per_page=100\n",
				"api --allow-escape-sequences -H Accept: application/octet-stream repos/katl-dev/katl/releases/assets/70\n",
			}},
		} {
			w := newDownloadWorld(t, 42, inputs)
			w.publish(t, "v1.0.0", fakeAsset{ID: 70, Name: "SHA256SUMS", Content: "sums"})
			stderr, err := w.run(t, []string{"ok"}, tc.args...)
			if err != nil {
				t.Fatalf("%v: %v\n%s", tc.args, err, stderr)
			}
			for _, want := range tc.want {
				if calls := w.calls(t); !strings.Contains(calls, want) {
					t.Errorf("%v: gh %q; want a call %q", tc.args, calls, want)
				}
			}
		}
	})

	t.Run("fails when no artifact matches", func(t *testing.T) {
		w := newDownloadWorld(t, 42, fakeArtifact{ID: 5, Name: "other", Files: completeFiles})
		stderr, err := w.run(t, []string{"ok", "ok"}, "artifact", "inputs-abc", "out")
		if err == nil {
			t.Fatalf("download succeeded without the artifact:\n%s", stderr)
		}
		if !strings.Contains(stderr, "no unexpired artifact matching inputs-abc") {
			t.Errorf("failure does not say the artifact is missing:\n%s", stderr)
		}
		w.undelivered(t, "out")
	})

	t.Run("reports a listing it cannot select from", func(t *testing.T) {
		w := newDownloadWorld(t, 42, inputs)
		writeArtifact(t, w.dir, "listing.json", `{"artifacts": [`)
		stderr, err := w.run(t, []string{"ok", "ok"}, "artifact", "inputs-abc", "out")
		if err == nil {
			t.Fatalf("download succeeded from a malformed listing:\n%s", stderr)
		}
		if !strings.Contains(stderr, "could not select artifacts from the listing of run 42") {
			t.Errorf("failure does not report the selection error:\n%s", stderr)
		}
		if strings.Contains(stderr, "no unexpired artifact") {
			t.Errorf("selection error reported as a missing artifact:\n%s", stderr)
		}
		w.undelivered(t, "out")
	})
}

// TestHostedDownloadSelection holds name and pattern downloads to
// actions/download-artifact's rule: each name selects its newest unexpired
// artifact in the run, whatever order the run lists them in, so a re-run
// attempt gets its own artifact rather than an earlier attempt's.
func TestHostedDownloadSelection(t *testing.T) {
	earlier := fakeArtifact{ID: 10, Name: "inputs-abc", Created: "2026-11-28T01:00:00Z", Files: map[string]string{"payload": "earlier attempt"}}
	newest := fakeArtifact{ID: 11, Name: "inputs-abc", Created: "2026-11-28T02:00:00Z", Files: map[string]string{"payload": "newest attempt"}}

	t.Run("by name", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			artifacts []fakeArtifact
			want      string
		}{
			{"earlier listed first", []fakeArtifact{earlier, newest}, "newest attempt"},
			{"newest listed first", []fakeArtifact{newest, earlier}, "newest attempt"},
			{"same time, higher ID wins", []fakeArtifact{
				{ID: 21, Name: "inputs-abc", Created: "2026-11-28T03:00:00Z", Files: map[string]string{"payload": "higher ID"}},
				{ID: 20, Name: "inputs-abc", Created: "2026-11-28T03:00:00Z", Files: map[string]string{"payload": "lower ID"}},
			}, "higher ID"},
			{"newest expired", []fakeArtifact{earlier, newest, {ID: 12, Name: "inputs-abc", Created: "2026-11-28T04:00:00Z", Expired: true, Files: map[string]string{"payload": "expired"}}}, "newest attempt"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newDownloadWorld(t, 42, tc.artifacts...)
				stderr, err := w.run(t, []string{"ok"}, "artifact", "inputs-abc", "out")
				if err != nil {
					t.Fatalf("download failed: %v\n%s", err, stderr)
				}
				w.delivered(t, "out", map[string]string{"payload": tc.want})
			})
		}
	})

	t.Run("by pattern", func(t *testing.T) {
		lts := fakeArtifact{ID: 30, Name: "inputs-lts", Created: "2026-11-28T01:30:00Z", Files: map[string]string{"payload": "lts"}}
		unmatched := fakeArtifact{ID: 40, Name: "other", Files: map[string]string{"payload": "other"}}
		for _, order := range [][]fakeArtifact{{earlier, lts, newest, unmatched}, {newest, unmatched, lts, earlier}} {
			w := newDownloadWorld(t, 42, order...)
			stderr, err := w.run(t, []string{"ok", "ok"}, "artifacts", "inputs-*", "out")
			if err != nil {
				t.Fatalf("download failed: %v\n%s", err, stderr)
			}
			w.delivered(t, "out", map[string]string{"inputs-abc/payload": "newest attempt", "inputs-lts/payload": "lts"})
			if _, err := os.Stat(filepath.Join(w.dir, "out", "other")); !os.IsNotExist(err) {
				t.Errorf("delivered an artifact the pattern does not match: %v", err)
			}
			if n := w.fetches(t); n != 2 {
				t.Errorf("fetched %d archives; want one per matching name", n)
			}
		}
	})
}

// TestReleaseExtensionDownloads runs the release workflow's this-run
// extension downloads against the real hosted-download, with the inventory
// katl-release prints, so each bundle it names must be selectable from a
// run's artifact listing and no other artifact is fetched.
func TestReleaseExtensionDownloads(t *testing.T) {
	t.Parallel()
	workstationtest.Tool(t, "unzip")
	workstationtest.Tool(t, "jq")
	const commit = "0123456789abcdef0123456789abcdef01234567"
	inventory, err := exec.Command(buildCommand(t, t.TempDir(), "katl-release"), "extension-bundles", commit).Output()
	if err != nil {
		t.Fatalf("extension-bundles: %v", err)
	}
	var parsed struct{ Bundles []struct{ Name string } }
	if err := json.Unmarshal(inventory, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Bundles) < 2 {
		t.Fatalf("inventory %s names fewer than two bundles; the test needs several", inventory)
	}
	var bundles []fakeArtifact
	for i, bundle := range parsed.Bundles {
		bundles = append(bundles, fakeArtifact{ID: 10 + i, Name: bundle.Name, Files: map[string]string{"payload": bundle.Name}})
	}
	// Another commit's bundle of the same flavour.
	other := fakeArtifact{ID: 90, Name: strings.Replace(bundles[0].Name, commit, strings.Repeat("f", 40), 1), Files: map[string]string{"payload": "other"}}

	workflow, _ := readReleaseWorkflow(t)
	steps := map[string]string{}
	for job, name := range map[string]string{
		"publish-candidate": "Download candidate extension publication inputs",
		"publish":           "Download final extension publication inputs",
	} {
		for _, step := range workflow.Jobs[job].Steps {
			if step.Name == name {
				steps[job] = strings.ReplaceAll(step.Run, ".github/scripts/hosted-download", filepath.Join(repoRoot(t), ".github", "scripts", "hosted-download"))
			}
		}
		if steps[job] == "" {
			t.Fatalf("%s has no step %q", job, name)
		}
	}

	for job, script := range steps {
		t.Run(job, func(t *testing.T) {
			t.Run("delivers every bundle", func(t *testing.T) {
				w := newDownloadWorld(t, 42, append([]fakeArtifact{other}, bundles...)...)
				writeArtifact(t, w.dir, "plan", strings.Repeat("ok\n", len(bundles)))
				out, err := runStepIn(w, script, "EXTENSION_BUNDLES="+string(inventory), "RECORDED=", "BUILD_RUN=42")
				if err != nil {
					t.Fatalf("download failed: %v\n%s", err, out)
				}
				want := map[string]string{}
				for _, bundle := range bundles {
					want[bundle.Name+"/payload"] = bundle.Name
				}
				w.delivered(t, "artifacts", want)
				if n := w.fetches(t); n != len(bundles) {
					t.Errorf("fetched %d archives; want one per inventory bundle", n)
				}
			})

			t.Run("fails when a bundle is missing", func(t *testing.T) {
				w := newDownloadWorld(t, 42, other, bundles[0])
				writeArtifact(t, w.dir, "plan", strings.Repeat("ok\n", len(bundles)))
				out, err := runStepIn(w, script, "EXTENSION_BUNDLES="+string(inventory), "RECORDED=", "BUILD_RUN=42")
				if err == nil {
					t.Fatalf("download succeeded without %s:\n%s", bundles[1].Name, out)
				}
				if _, err := os.Stat(filepath.Join(w.dir, "artifacts", bundles[1].Name)); !os.IsNotExist(err) {
					t.Errorf("missing bundle left a destination: %v", err)
				}
			})
		})
	}
}

// runStepIn runs a workflow step's script in the world as a job's default
// bash shell does.
func runStepIn(w downloadWorld, script string, env ...string) ([]byte, error) {
	cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
	cmd.Dir = w.dir
	cmd.Env = w.env(env...)
	return cmd.CombinedOutput()
}

// TestHostedDownloadByID covers --id, which binds a download to one artifact
// of one run and checks that the artifact is the one the caller named.
func TestHostedDownloadByID(t *testing.T) {
	workstationtest.Tool(t, "unzip")
	inputs := fakeArtifact{ID: 99, Name: "inputs-abc", Files: completeFiles}
	args := []string{"--id", "99", "artifact", "inputs-abc", "out", "7"}

	t.Run("delivers the artifact with that ID", func(t *testing.T) {
		w := newDownloadWorld(t, 7, inputs)
		stderr, err := w.run(t, []string{"ok"}, args...)
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", completeFiles)
		if got := w.calls(t); !strings.Contains(got, "api --allow-escape-sequences repos/katl-dev/katl/actions/artifacts/99/zip\n") {
			t.Errorf("gh calls %q do not fetch artifact 99", got)
		}
	})

	t.Run("retries a failed attempt", func(t *testing.T) {
		w := newDownloadWorld(t, 7, inputs)
		stderr, err := w.run(t, []string{"partial", "ok"}, args...)
		if err != nil {
			t.Fatalf("download failed: %v\n%s", err, stderr)
		}
		w.delivered(t, "out", completeFiles)
		if !strings.Contains(stderr, "attempt 1/2 exited") {
			t.Errorf("failed attempt not reported:\n%s", stderr)
		}
	})

	t.Run("delivers nothing from killed attempts", func(t *testing.T) {
		w := newDownloadWorld(t, 7, inputs)
		started := time.Now()
		stderr, err := w.run(t, []string{"deaf", "deaf"}, args...)
		if err == nil {
			t.Fatalf("download succeeded after its attempts were killed:\n%s", stderr)
		}
		if elapsed := time.Since(started); elapsed > 20*time.Second {
			t.Errorf("two killed attempts took %s", elapsed)
		}
		if !strings.Contains(stderr, "hosted-download: artifact inputs-abc (ID 99, size ") ||
			!strings.Contains(stderr, "bytes) from run 7: attempt 2/2 stalled for 2s") {
			t.Errorf("failure does not name the artifact and the stall:\n%s", stderr)
		}
		w.undelivered(t, "out")
	})

	t.Run("fails once on an artifact it cannot have", func(t *testing.T) {
		for _, tc := range []struct {
			name, id, want string
			run            int
			artifact       fakeArtifact
			plan           []string
			fetches        int
		}{
			{"other name", "99", "the ID names inputs-def from run 7", 7, fakeArtifact{ID: 99, Name: "inputs-def", Files: completeFiles}, []string{"ok", "ok"}, 0},
			{"other run", "99", "the ID names inputs-abc from run 8", 8, inputs, []string{"ok", "ok"}, 0},
			{"expired", "99", "artifact 99 has expired", 7, fakeArtifact{ID: 99, Name: "inputs-abc", Expired: true, Files: completeFiles}, []string{"ok", "ok"}, 0},
			{"missing", "98", "artifact 98 does not exist", 7, inputs, []string{"ok", "ok"}, 0},
			{"archive gone", "99", "artifact 99 is missing or has expired", 7, inputs, []string{"gone", "ok"}, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := newDownloadWorld(t, tc.run, tc.artifact)
				stderr, err := w.run(t, tc.plan, "--id", tc.id, "artifact", "inputs-abc", "out", "7")
				if err == nil {
					t.Fatalf("download succeeded:\n%s", stderr)
				}
				if !strings.Contains(stderr, "::error") || !strings.Contains(stderr, tc.want) {
					t.Errorf("failure does not report %q in an error annotation:\n%s", tc.want, stderr)
				}
				if strings.Contains(stderr, "attempt 2/2") {
					t.Errorf("a permanent failure was retried:\n%s", stderr)
				}
				if n := w.fetches(t); n != tc.fetches {
					t.Errorf("fetched the archive %d times; want %d", n, tc.fetches)
				}
				w.undelivered(t, "out")
			})
		}
	})

	t.Run("rejects an ID with another selector", func(t *testing.T) {
		for _, tc := range [][]string{
			{"--id", "99", "artifacts", "inputs-*", "out", "7"},
			{"--id", "99", "release", "v1.0.0", "out"},
			{"--id", "99", "artifact", "inputs-abc", "out"},
			{"--id", "inputs-abc", "artifact", "inputs-abc", "out", "7"},
			{"--id", "99", "artifact", "inputs-abc", "out", "7", "extra"},
		} {
			w := newDownloadWorld(t, 7, inputs)
			stderr, err := w.run(t, []string{"ok"}, tc...)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 2 {
				t.Errorf("%v: err %v; want usage error (exit 2)\n%s", tc, err, stderr)
			}
			if got := w.calls(t); got != "" {
				t.Errorf("%v: called gh %q", tc, got)
			}
		}
	})
}

func writeZip(t *testing.T, path string, files map[string]string) {
	t.Helper()
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	for name, content := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, archive.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mkdirAll(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}
